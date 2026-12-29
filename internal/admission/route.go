package admission

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sort"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// This file is the routing rule: which server a request is put on.
//
// A model server keeps the conversations it has read in its cache. The next
// turn of a conversation repeats everything before it, so on the server
// that read the earlier turns only the new part has to be read, and on any
// other server all of it does. For a long conversation that is the
// difference between a reply that starts at once and one that starts after
// many seconds.
//
// So for each server the line estimates how long the request would take to
// start there:
//
//	the wait for a slot and memory  +  the time to read what is not cached
//
// and picks the lowest. Five things keep that simple rule honest.
//
//  1. Choosing and reserving are one step. place runs with the line locked
//     and its slot is counted before the next request is looked at, so
//     twenty agents arriving together do not all see the same idle server.
//
//  2. A request may wait for a busy server when that is the quickest way to
//     its first token. It then lets the requests behind it go ahead, since
//     it is waiting by choice. The time it has waited is added to the
//     estimate, so it gives up on a slot that does not come.
//
//  3. A conversation stays on the server that holds it unless another one
//     is expected to answer sooner by a clear margin. A move costs more
//     than the one read it adds: the read takes server time from the
//     requests in line behind, the copy on the new server pushes other
//     conversations out of its memory, and the copy left behind is wasted.
//     So the gain must be more than MoveMargin times the extra reading.
//     The margin is a multiple of that reading and not a fixed time,
//     because a fixed time makes a short question wait for a busy server
//     to save a few milliseconds of reading. Both were measured: see
//     "Routing" in docs/design.md.
//
//  4. "Holds it" means the server has read the conversation's first user
//     message. Every agent starts with the same long instructions, which
//     every server has read. That shared start counts for what it is worth
//     in reading time, and it never makes a server the home of an agent it
//     has not served.
//
//  5. A server in another cloud is further away, and its heartbeats say by
//     how much (core.Server.Delay). That delay is added to its estimate
//     only for a request that takes less time to read there than the delay
//     itself: a person's short question, say. Adding it for every request
//     was measured and is worse. New agents then all pick the nearer
//     servers, there is not room in those servers' memory for all of their
//     conversations, and reading again what was pushed out costs more than
//     the delay saved. A request that reads faster than the delay cannot
//     do that harm, because what it pushes out is no bigger than itself.
//     Servers within levelDelay of the nearest count as equally near, and
//     with no reading speed set there is nothing to weigh the delay
//     against, so it is left out.
//
// When servers are level, a hash of the conversation picks one (rank). The
// same conversation always gets the same order of servers, and adding or
// removing a server only moves the conversations that preferred it. That
// spreads new agents out, sends an agent back to the same server after the
// gateway has restarted and forgotten what is cached where, and lets a
// second gateway make the same choice without being told.
//
// What the gateway knows about a server's cache is its own bookkeeping, not
// the server's word: see cache below.

// levelDelay is how much further away than the nearest server a server
// must be before its delay counts. Two servers in one building measure
// delays that differ by a fraction of a millisecond from one heartbeat to
// the next. Without this, that noise would pick the server for every short
// request and the hash would no longer spread them.
const levelDelay = 5 * time.Millisecond

// holdWeight is how much the latest reply counts in the running average of
// how long a request holds its slot.
const holdWeight = 0.2

// verdict is what place decided for one request.
type verdict int

const (
	// stuck: no server has room for it now.
	stuck verdict = iota
	// placed: it goes to the returned server now.
	placed
	// waits: a server has room, and the request is better off waiting
	// for the returned server, which has none.
	waits
)

// option is one server a request could go to.
type option struct {
	server core.Server
	room   bool    // a slot and enough memory are free now
	cached int     // prompt tokens the server is believed to hold already
	est    float64 // estimated seconds until the first token
	rank   uint64  // the conversation's preference; higher goes first
}

// beats reports whether o is the better choice on time alone.
func (o *option) beats(b *option) bool {
	switch {
	case o.est != b.est:
		return o.est < b.est
	case o.room != b.room:
		return o.room
	default:
		return o.rank > b.rank
	}
}

// place decides where the waiter goes. queued counts, by server, the
// requests ahead of it in line that are waiting for that server by choice.
//
// A background request is placed nowhere if that would use one of the
// slots kept free for interactive sources. Servers in the request's Avoid
// list are skipped unless every server is on it.
func (m *Line) place(servers []core.Server, use map[core.ServerID]Usage, queued map[core.ServerID]int, w *waiter, now time.Time) (core.Server, verdict) {
	if w.req.Source.Priority != core.Interactive {
		total, free := 0, 0
		for _, s := range servers {
			total += s.Slots
			free += max(0, s.Slots-use[s.ID].Slots)
		}
		// Never keep back every slot, or background work could not
		// run at all on a small cluster.
		if keep := min(m.policy.InteractiveSlots, total-1); free-1 < keep {
			return core.Server{}, stuck
		}
	}
	avoid := func(s core.Server) bool { return slices.Contains(w.req.Avoid, s.ID) }
	allAvoided := !slices.ContainsFunc(servers, func(s core.Server) bool { return !avoid(s) })
	// How long the request has already put off starting. It counts
	// against every server that would make it wait longer still.
	var waited float64
	if !w.declined.IsZero() {
		waited = now.Sub(w.declined).Seconds()
	}

	// nearest is the shortest delay to any server. Only the delay beyond
	// it counts against a server, since every choice pays that much.
	nearest := time.Duration(-1)
	for _, s := range servers {
		if nearest < 0 || s.Delay < nearest {
			nearest = s.Delay
		}
	}

	// best is the server expected to answer soonest. home is the server
	// that holds the most of this conversation, if any holds it at all.
	var best, home *option
	room := false
	for _, s := range servers {
		if (avoid(s) && !allAvoided) || s.Slots <= 0 || m.budget(s) < w.need {
			continue
		}
		u := use[s.ID]
		held := m.caches[s.ID]
		o := &option{
			server: s,
			room:   u.Slots < s.Slots && m.budget(s)-u.Tokens >= w.need,
			cached: held.cached(w.req.Prefixes),
			rank:   rank(w.req.Conversation, s.ID),
		}
		if m.policy.PromptTokensPerSecond > 0 {
			o.est = float64(max(0, w.req.PromptTokens-o.cached)) / m.policy.PromptTokensPerSecond
		}
		// Reading this request here takes less time than the server's
		// extra delay, so the delay is the larger part of the wait and it
		// is counted. See point 5 above for why a longer request is not
		// charged it.
		if extra := s.Delay - nearest; extra >= levelDelay && m.policy.PromptTokensPerSecond > 0 && o.est < extra.Seconds() {
			o.est += extra.Seconds()
		}
		room = room || o.room
		if !o.room {
			if m.hold == 0 {
				// No reply has finished yet, so there is no telling
				// how long a slot takes to come free. Do not gamble.
				continue
			}
			// Replies end at no fixed time, so the busy requests are
			// taken to finish one every hold/busy seconds, and this
			// request is behind those already waiting for the server.
			o.est += waited + float64(queued[s.ID]+1)*m.hold/float64(max(1, u.Slots))
		}
		if best == nil || o.beats(best) {
			best = o
		}
		if held.has(w.req.Conversation) && (home == nil || o.cached > home.cached || (o.cached == home.cached && o.beats(home))) {
			home = o
		}
	}
	if !room {
		return core.Server{}, stuck
	}
	pick := best
	if home != nil {
		// What the move would add to the reading, in seconds.
		var extra float64
		if m.policy.PromptTokensPerSecond > 0 {
			extra = float64(max(0, home.cached-best.cached)) / m.policy.PromptTokensPerSecond
		}
		if home.est <= best.est+m.policy.MoveMargin*extra {
			pick = home
		}
	}
	if pick.room {
		return pick.server, placed
	}
	return pick.server, waits
}

// rank orders the servers for one conversation. Each pair of conversation
// and server gets a number that looks random and never changes, and the
// server with the highest number goes first. This is rendezvous hashing, a
// form of consistent hashing: when a server joins or leaves, the numbers of
// the others do not change, so only the conversations that ranked that
// server first move.
func rank(conversation uint64, server core.ServerID) uint64 {
	sum := sha256.Sum256(binary.LittleEndian.AppendUint64([]byte(server), conversation))
	return binary.LittleEndian.Uint64(sum[:8])
}

// cache is what the gateway believes one server holds in its prompt cache.
//
// The server is not asked. The gateway writes down what it has sent there:
// once a reply starts, the server has read that prompt, so every prefix of
// it is added. A server's memory is limited, and it makes room by letting
// go of what it used longest ago. The gateway cannot see that happen, so it
// keeps the same kind of account: no more tokens than the server's memory
// holds, and the least recently used go first.
//
// It is an estimate. It is wrong when the server's own choice of what to
// let go differs, and it knows nothing of what another gateway sent.
// A wrong entry costs time, never correctness: the request still runs, and
// the server reads what it turned out not to have.
//
// The zero value is not usable: use newCache. A nil *cache is an empty one.
type cache struct {
	tokens int
	// order has one span per message, the most recently used first. A
	// prompt's shortest prefix is always nearer the front than its longer
	// ones, so that what falls off the back is always the end of a
	// conversation and never its start.
	order *list.List
	spans map[uint64]*list.Element // by Prefix.Hash
}

// span is one message of a conversation the server has read.
type span struct {
	hash   uint64
	tokens int // the message's own length
}

func newCache() *cache {
	return &cache{order: list.New(), spans: make(map[uint64]*list.Element)}
}

// add records that the server has read the prompt, and forgets the oldest
// entries beyond limit tokens.
func (c *cache) add(prefixes []Prefix, limit int) {
	// Longest first, so that the shortest ends up at the very front.
	for i := len(prefixes) - 1; i >= 0; i-- {
		p := prefixes[i]
		if at, ok := c.spans[p.Hash]; ok {
			c.order.MoveToFront(at)
			continue
		}
		own := p.Tokens
		if i > 0 {
			own -= prefixes[i-1].Tokens
		}
		c.spans[p.Hash] = c.order.PushFront(span{p.Hash, own})
		c.tokens += own
	}
	for c.tokens > limit && c.order.Len() > 0 {
		last := c.order.Remove(c.order.Back()).(span)
		delete(c.spans, last.hash)
		c.tokens -= last.tokens
	}
}

// cached is how many tokens at the start of a prompt the server holds.
func (c *cache) cached(prefixes []Prefix) int {
	if c == nil {
		return 0
	}
	// A prefix is only ever forgotten after every longer one (see order),
	// so the ones held come first and a binary search finds where they end.
	n := sort.Search(len(prefixes), func(i int) bool { return !c.has(prefixes[i].Hash) })
	if n == 0 {
		return 0
	}
	return prefixes[n-1].Tokens
}

// has reports whether the server holds the prefix with this hash.
func (c *cache) has(hash uint64) bool {
	if c == nil || hash == 0 {
		return false
	}
	_, ok := c.spans[hash]
	return ok
}
