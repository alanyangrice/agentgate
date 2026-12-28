package admission

import (
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// This file is the whole ordering rule: who is served next, and on which
// server. It is written once, in Go, and every kind of Line uses it, so the
// order is the same whether or not Redis can be reached.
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
// forever by small ones. There is one exception, for the reason the line
// has priorities at all: interactive requests go around a background
// request that is stuck at the head.

// next picks the request to serve now and the server to put it on. It
// returns nil when nobody can be served. The caller holds m.mu.
func (m *Line) next(servers []core.Server, now time.Time) (*waiter, core.Server) {
	if len(servers) == 0 {
		return nil, core.Server{}
	}
	use := m.usage()
	head := m.first(now, func(*waiter) bool { return true })
	if head == nil {
		return nil, core.Server{}
	}
	if s, ok := m.place(servers, use, head); ok {
		return head, s
	}
	if head.req.Source.Priority == core.Interactive {
		return nil, core.Server{}
	}
	// A background request is stuck at the head. A person does not wait
	// behind it.
	head = m.first(now, func(w *waiter) bool { return w.req.Source.Priority == core.Interactive })
	if head == nil {
		return nil, core.Server{}
	}
	if s, ok := m.place(servers, use, head); ok {
		return head, s
	}
	return nil, core.Server{}
}

// first returns the waiter that goes before all others among those that
// only accepts, or nil if there is none.
func (m *Line) first(now time.Time, only func(*waiter) bool) *waiter {
	var best *waiter
	for _, w := range m.waiters {
		if only(w) && (best == nil || m.before(w, best, now)) {
			best = w
		}
	}
	return best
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

// place picks the server with the most free tokens among those that have a
// free slot and room for the request. Servers in the request's Avoid list
// are skipped unless every server is on it.
//
// A background request is placed nowhere if that would use one of the
// slots kept free for interactive sources.
func (m *Line) place(servers []core.Server, use map[string]Usage, w *waiter) (core.Server, bool) {
	if w.req.Source.Priority != core.Interactive {
		total, free := 0, 0
		for _, s := range servers {
			total += s.Slots
			free += max(0, s.Slots-use[s.ID].Slots)
		}
		// Never keep back every slot, or background work could not
		// run at all on a small cluster.
		if keep := min(m.policy.InteractiveSlots, total-1); free-1 < keep {
			return core.Server{}, false
		}
	}

	avoid := func(s core.Server) bool { return slices.Contains(w.req.Avoid, s.ID) }
	allAvoided := !slices.ContainsFunc(servers, func(s core.Server) bool { return !avoid(s) })

	var best core.Server
	bestFree, found := 0, false
	for _, s := range servers {
		if avoid(s) && !allAvoided {
			continue
		}
		u := use[s.ID]
		free := m.budget(s) - u.Tokens
		if u.Slots >= s.Slots || free < w.need {
			continue
		}
		if !found || free > bestFree || (free == bestFree && s.ID < best.ID) {
			best, bestFree, found = s, free, true
		}
	}
	return best, found
}
