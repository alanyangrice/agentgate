package autoscale

import (
	"cmp"
	"slices"
	"time"
)

// Tracker works out who the active agents are and how fast their
// conversations grow, from nothing more than the size of each prompt as it
// arrives. That is the early signal: a conversation that has grown by
// 5,000 tokens a minute for ten minutes will very likely do so for the
// next three, and three minutes is how long a server takes to start.
type Tracker struct {
	seen map[ConversationID]*history
}

// history is the last few prompts of one conversation.
type history struct {
	points []point // oldest first, at most historyLen
}

type point struct {
	at   time.Time
	size Tokens
}

// historyLen is how many prompts the growth is measured over. Fewer makes
// the rate jump with every long tool call, and more makes it slow to
// notice an agent that has stopped growing.
const historyLen = 8

// Saw records that a prompt of this size arrived for the conversation.
func (t *Tracker) Saw(id ConversationID, size Tokens, at time.Time) {
	if t.seen == nil {
		t.seen = map[ConversationID]*history{}
	}
	h := t.seen[id]
	if h == nil {
		h = &history{}
		t.seen[id] = h
	}
	if n := len(h.points); n > 0 && size < h.points[n-1].size {
		// The conversation got shorter: the agent summarised it and
		// started again. The old growth says nothing about the new one.
		h.points = h.points[:0]
	}
	h.points = append(h.points, point{at, size})
	if len(h.points) > historyLen {
		h.points = h.points[1:]
	}
}

// Agents returns every conversation heard from in the last activeFor, and
// forgets the rest. An agent that is quiet for less than that is still
// active: it is running a tool, and it will be back.
//
// A conversation seen only once has no rate of its own yet, so it is given
// the average of the others. Twenty agents that have just started are
// small now and will not stay small.
func (t *Tracker) Agents(now time.Time, activeFor time.Duration) []Agent {
	ids := make([]ConversationID, 0, len(t.seen))
	for id, h := range t.seen {
		if now.Sub(h.points[len(h.points)-1].at) > activeFor {
			delete(t.seen, id)
			continue
		}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b ConversationID) int { return cmp.Compare(a, b) })

	out := make([]Agent, 0, len(ids))
	var unknown []int
	sum, known := 0.0, 0
	for _, id := range ids {
		p := t.seen[id].points
		first, last := p[0], p[len(p)-1]
		a := Agent{ID: id, Last: last.at, Context: last.size}
		if span := last.at.Sub(first.at).Seconds(); span > 0 {
			a.Growth = float64(last.size-first.size) / span
			sum += a.Growth
			known++
		} else {
			unknown = append(unknown, len(out))
		}
		out = append(out, a)
	}
	if known > 0 {
		for _, i := range unknown {
			out[i].Growth = sum / float64(known)
		}
	}
	return out
}
