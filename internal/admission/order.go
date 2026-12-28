package admission

import (
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// This file is the whole ordering rule: who is served next. Which server
// a request is put on is the routing rule, in route.go. Both are written
// once, in Go, and every kind of Line uses them, so they are the same
// whether or not Redis can be reached.
//
// Alan's decision is a priority line with small requests fast-tracked, in
// the style of the Slurm job scheduler. The details here are the plan's
// proposed defaults, and placeholders until Alan settles them
// (docs/open-questions.md, question 6). In order:
//
//  1. Level. Requests from interactive sources go before background ones.
//     A background request that has waited PromoteAfter is treated as
//     interactive from then on, so background work is never starved.
//  2. Turns. Among sources at the same level, the one that got a slot
//     least recently goes first. A swarm of 20 agents is one source, so it
//     gets one turn, not 20.
//  3. Arrival. Within a source, oldest first, where a small request counts
//     as having arrived SmallHeadStart earlier than it did.
//
// The request this picks is the head of the line. If it has no room yet,
// nobody behind it is served, so a large request cannot be overtaken
// forever by small ones. There are three exceptions. Interactive requests
// go around a background request that is stuck at the head, which is the
// reason the line has priorities at all. A request that could start now
// but chooses to wait for the server that holds its conversation lets
// those behind it go ahead. And a request that no listed server can hold
// is not waiting for room at all, so it holds nobody back.

// next picks the request to serve now and the server to put it on. It
// returns nil when nobody can be served. The caller holds m.mu.
//
// It walks the line in order and asks the routing rule (route.go) about
// each request in turn. Most of the time it stops at the head: either the
// head is placed, or it has no room and everybody waits behind it. It goes
// further in three cases. A request that could start now and chooses to
// wait for a busy server is passed over, because nobody is holding it
// back. When a background request is stuck at the head, only interactive
// requests are looked at behind it. And a request that no listed server
// can hold is passed over: the only server large enough has left the list,
// and no reply ending would make room for it (judge decides how long it
// may wait for that server to come back).
func (m *Line) next(servers []core.Server, now time.Time) (*waiter, core.Server) {
	if len(servers) == 0 {
		return nil, core.Server{}
	}
	use := m.usage()
	line := slices.Clone(m.waiters)
	slices.SortFunc(line, func(a, b *waiter) int {
		switch {
		case m.before(a, b, now):
			return -1
		case m.before(b, a, now):
			return 1
		}
		return 0
	})
	queued := make(map[core.ServerID]int)
	interactiveOnly := false
	for _, w := range line {
		if interactiveOnly && w.req.Source.Priority != core.Interactive {
			continue
		}
		if !m.fits(servers, w.need) {
			continue
		}
		switch s, v := m.place(servers, use, queued, w, now); v {
		case placed:
			return w, s
		case waits:
			if w.declined.IsZero() {
				w.declined = now
			}
			queued[s.ID]++
		case stuck:
			if w.req.Source.Priority == core.Interactive {
				return nil, core.Server{}
			}
			// A background request is stuck at the head. A person
			// does not wait behind it.
			interactiveOnly = true
		}
	}
	return nil, core.Server{}
}

// forget drops what the line believed about the cache of every server that
// is not listed. A server that has left the list comes back, if it does, as
// a fresh process with an empty cache.
func (m *Line) forget(listed []core.Server) {
	for id := range m.caches {
		if !slices.ContainsFunc(listed, func(s core.Server) bool { return s.ID == id }) {
			delete(m.caches, id)
		}
	}
}

// before reports whether a is served before b. It is the three steps of
// the rule, in order.
func (m *Line) before(a, b *waiter, now time.Time) bool {
	if la, lb := m.level(a, now), m.level(b, now); la != lb {
		return la < lb
	}
	if ta, tb := m.turns[a.req.Source.Name], m.turns[b.req.Source.Name]; ta != tb {
		return ta < tb
	}
	if ea, eb := m.arrived(a), m.arrived(b); !ea.Equal(eb) {
		return ea.Before(eb)
	}
	return a.arrival < b.arrival
}

// level is the priority a waiter is ordered by: its source's own, or
// interactive once it has waited long enough.
func (m *Line) level(w *waiter, now time.Time) core.Priority {
	if m.policy.PromoteAfter > 0 && now.Sub(w.req.Enqueued) >= m.policy.PromoteAfter {
		return core.Interactive
	}
	return w.req.Source.Priority
}

// arrived is the time a waiter is ordered by within its source.
//
// The plan judges "small" by the part of the prompt that is not already in
// a server's cache. The gateway does not know yet what is cached, so for
// now it is the whole prompt.
func (m *Line) arrived(w *waiter) time.Time {
	if m.policy.SmallTokens > 0 && w.req.PromptTokens <= m.policy.SmallTokens {
		return w.req.Enqueued.Add(-m.policy.SmallHeadStart)
	}
	return w.req.Enqueued
}
