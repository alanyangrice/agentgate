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
// far. When the total passes the limit, vLLM does not fail anything and
// does not cut a reply short. It pauses the newest request, frees what it
// held, and computes it again from the start once there is room. That is a
// preemption. Replies still arrive whole, only later, which is why the
// gateway admits by tokens: a few preemptions are harmless and many are a
// slow cluster that reports no errors.
//
// The prefix cache. A prompt that starts the same way as one the server
// has already read costs time only for the part that is new. The next turn
// of a conversation repeats everything before it, so it is quick on the
// server that served the last turn and slow on any other.
//
// Every field is guarded by Server.mu.
type memory struct {
	limit       int    // tokens the running requests may hold; 0 means no limit
	held        int    // tokens the running requests hold now
	running     []*job // in order of arrival, oldest first
	preemptions int

	prompts [][]byte // prompts read lately, oldest first
}

// rememberedPrompts is how many prompts the prefix cache keeps. Real
// servers keep as much as fits in spare memory. A fixed count is enough to
// tell "this server has seen the conversation" from "it has not".
const rememberedPrompts = 64

// job is one running request's share of memory.
type job struct {
	tokens int  // prompt plus reply so far
	paused bool // preempted: holds nothing until there is room again
}

func (s *Server) join() *job {
	j := &job{}
	s.mu.Lock()
	s.memory.running = append(s.memory.running, j)
	s.mu.Unlock()
	return j
}

func (s *Server) leave(j *job) {
	s.mu.Lock()
	m := &s.memory
	if !j.paused {
		m.held -= j.tokens
	}
	m.running = slices.DeleteFunc(m.running, func(o *job) bool { return o == j })
	s.mu.Unlock()
}

// hold adds tokens to j. If memory is full and j is the newest request
// still running, j is preempted: it frees everything, waits until all of
// it fits again, and reports how many tokens it then has to recompute.
// An older request keeps going, so memory can sit a little over the limit
// until the newest one reaches its next token.
//
// pause waits and reports false if the caller went away. hold reports
// false in that case too.
func (s *Server) hold(j *job, tokens int, pause func(time.Duration) bool) (recompute int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.memory
	j.tokens += tokens
	m.held += tokens
	if m.limit == 0 || m.held <= m.limit || !m.newestRunning(j) {
		return 0, true
	}

	m.preemptions++
	j.paused = true
	m.held -= j.tokens
	// A request that is alone gets the memory however large it is.
	// Otherwise it could wait forever for room that will never exist.
	for m.held > 0 && m.held+j.tokens > m.limit {
		s.mu.Unlock()
		gone := !pause(5 * time.Millisecond)
		s.mu.Lock()
		if gone {
			return 0, false
		}
	}
	j.paused = false
	m.held += j.tokens
	return j.tokens, true
}

// newestRunning reports whether j arrived after every other request that
// is not paused.
func (m *memory) newestRunning(j *job) bool {
	for _, o := range slices.Backward(m.running) {
		if !o.paused {
			return o == j
		}
	}
	return false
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
	if len(m.prompts) > rememberedPrompts {
		m.prompts = m.prompts[1:]
	}
}
