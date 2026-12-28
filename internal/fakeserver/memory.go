package fakeserver

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"
)

// memory models the part of a GPU's memory that holds conversations (the
// "KV cache" in vLLM). Two things about it shape the gateway's design.
//
// Running out. Every running request holds its prompt and the reply so
// far. vLLM never fails a request or cuts a reply short for lack of
// memory. It makes requests wait, in two ways:
//
//   - A request starts only when its whole prompt fits, and requests start
//     in the order they arrived. One that does not fit waits inside the
//     server, and so does everything behind it.
//   - When the replies of running requests grow past the limit, the newest
//     running request is preempted: it gives up everything it held, goes
//     to the front of that line, and is computed again from the start once
//     it fits.
//
// Replies still arrive whole, only later, and the server reports no error.
// That is why the gateway admits by tokens: its own line can be reordered
// and costs nothing, and a line inside the server can not be reordered and
// costs recomputing.
//
// The prefix cache. A prompt that starts the same way as one the server
// has already read costs time only for the part that is new. The next turn
// of a conversation repeats everything before it, so it is quick on the
// server that served the last turn and slow on any other.
//
// The cache lives in the same memory, so it is limited too. When there is
// no room for one more prompt, the server lets go of the one it used
// longest ago. A conversation that has been quiet for a while is read from
// the start again, even on the server that served it.
//
// The rules follow vLLM's scheduler and block pool
// (vllm/v1/core/sched/scheduler.py and block_pool.py, read 28 Dec 2026).
// They have not been checked on a real GPU. Two things are simpler here
// than there. vLLM lets go of the end of a conversation before its start,
// and this lets go of a whole prompt at once. And vLLM's cache shares its
// memory with the running requests, while this counts the two apart.
//
// Every field is guarded by Server.mu.
type memory struct {
	limit       int    // tokens the running requests may hold; 0 means no limit
	held        int    // tokens the running requests hold now
	running     []*job // in the order they started or resumed, oldest first
	waiting     []*job // not yet started, or preempted, in the order they will run
	waited      int
	preemptions int

	prompts [][]byte // prompts read lately, oldest first
}

// rememberedPrompts is how many prompts the prefix cache keeps when the
// server has no memory limit. With a limit, it keeps as many as fit in it.
const rememberedPrompts = 64

// job is one request's share of memory.
type job struct {
	tokens    int  // prompt plus reply so far
	running   bool // holds its tokens in memory; otherwise it is in the line
	preempted bool // lost its place while running and has to recompute
}

// hold adds tokens to j and returns once j is running with all of its
// tokens in memory. The first call, with the prompt, waits for j's turn to
// start. A later call, with one more reply token, may find that memory is
// full: then the newest running request is preempted, and if that is j,
// hold waits for j's turn again and reports how many tokens j has to
// recompute.
//
// pause waits and reports false if the caller went away. hold reports
// false in that case too.
func (s *Server) hold(j *job, tokens int, pause func(time.Duration) bool) (recompute int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.memory
	j.tokens += tokens
	switch {
	case j.running:
		m.held += tokens
		// A request alone on the server keeps its memory however large
		// it grows. There is nobody to give way to.
		for m.limit > 0 && m.held > m.limit && len(m.running) > 1 {
			newest := m.running[len(m.running)-1]
			m.running = m.running[:len(m.running)-1]
			newest.running, newest.preempted = false, true
			m.held -= newest.tokens
			m.waiting = slices.Insert(m.waiting, 0, newest)
			m.preemptions++
		}
	case !j.preempted:
		m.waiting = append(m.waiting, j) // a new request joins the back
	}
	if j.running {
		return 0, true
	}

	fits := func() bool {
		return m.waiting[0] == j && (m.limit == 0 || len(m.running) == 0 || m.held+j.tokens <= m.limit)
	}
	if !fits() && !j.preempted {
		m.waited++
	}
	for !fits() {
		s.mu.Unlock()
		gone := !pause(2 * time.Millisecond)
		s.mu.Lock()
		if gone {
			return 0, false
		}
	}
	m.waiting = m.waiting[1:]
	m.running = append(m.running, j)
	m.held += j.tokens
	j.running = true
	if j.preempted {
		j.preempted = false
		return j.tokens, true
	}
	return 0, true
}

// leave frees everything j holds. It is safe to call more than once.
func (s *Server) leave(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.memory
	if j.running {
		m.held -= j.tokens
		j.running = false
	}
	same := func(o *job) bool { return o == j }
	m.running = slices.DeleteFunc(m.running, same)
	m.waiting = slices.DeleteFunc(m.waiting, same)
}

// cachedPrefix is how many of a prompt's tokens the server already holds,
// because an earlier prompt began with the same messages.
func (s *Server) cachedPrefix(messages json.RawMessage, promptTokens int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	longest := 0
	for _, p := range s.memory.prompts {
		n := 0
		for n < len(p) && n < len(messages) && p[n] == messages[n] {
			n++
		}
		longest = max(longest, n)
	}
	return min(longest/4, promptTokens) // four bytes a token, as tokens.Rough counts
}

// remember adds a prompt to the prefix cache.
func (s *Server) remember(messages json.RawMessage) {
	// A conversation's earlier turn is a prefix of its next one, apart
	// from the bracket that closes the list. Keeping both would let one
	// long conversation push every other one out.
	body := bytes.TrimSuffix(messages, []byte("]"))
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.memory
	m.prompts = slices.DeleteFunc(m.prompts, func(p []byte) bool { return bytes.HasPrefix(body, p) })
	m.prompts = append(m.prompts, slices.Clone(body))
	// The newest prompt always stays: it was read a moment ago.
	for len(m.prompts) > 1 && (len(m.prompts) > rememberedPrompts || (m.limit > 0 && cachedTokens(m.prompts) > m.limit)) {
		m.prompts = m.prompts[1:]
	}
}

// cachedTokens is how many tokens the remembered prompts take up, at four
// bytes a token.
func cachedTokens(prompts [][]byte) int {
	bytes := 0
	for _, p := range prompts {
		bytes += len(p)
	}
	return bytes / 4
}
