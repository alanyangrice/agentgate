package learn

import (
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Today is how long a quiet conversation counts in the autoscaler as it
// is: ten minutes, for everyone.
const Today = 10 * time.Minute

// Recorder counts conversations as the autoscaler does today, and writes
// down every prompt it is told of. A run with it gives the log a model is
// trained from.
type Recorder struct {
	Events  []Event
	tracker autoscale.Tracker
}

func (r *Recorder) Saw(id autoscale.ConversationID, size autoscale.Tokens, at time.Time) {
	r.Events = append(r.Events, Event{id, size, at})
	r.tracker.Saw(id, size, at)
}

func (r *Recorder) Agents(now time.Time) []autoscale.Agent { return r.tracker.Agents(now, Today) }

// Guess counts a quiet conversation for as long as the model gives it a
// good enough chance of coming back soon.
//
// Three fixed rules sit around the model, so that what a wrong model can
// cost has a limit. A conversation always counts for Floor after a
// request, and never after Longest. And with no model, everything is
// counted as it is today.
type Guess struct {
	Model *Model
	// Bar is the chance at which a conversation counts. A low bar keeps
	// servers for unlikely returns, and a high one lets them go early.
	// It is the one dial: an agent that is wrongly dropped is slowed
	// down and one wrongly kept costs money, and the bar says how many
	// of the second are worth one of the first.
	Bar float64
	// Zero is midnight of the first day, for a model that reads the
	// time of day.
	Zero time.Time

	tracker autoscale.Tracker
	watch   watch
}

// Floor is how long every conversation counts after a request, whatever
// the model says. Its reply may still be running.
const Floor = time.Minute

func (g *Guess) Saw(id autoscale.ConversationID, size autoscale.Tokens, at time.Time) {
	g.tracker.Saw(id, size, at)
	if g.usable() {
		g.watch.clock, g.watch.zero = g.Model.Clock, g.Zero
		g.watch.saw(id, size, at)
	}
}

// With no model, or one with a part missing, everything is counted as it
// is today. A model is only ever a file someone trained, and the file can
// be absent or cut short.
func (g *Guess) usable() bool {
	return g.Model != nil && g.Model.Back != nil && g.Model.New != nil
}

func (g *Guess) Agents(now time.Time) []autoscale.Agent {
	if !g.usable() {
		return g.tracker.Agents(now, Today)
	}
	g.watch.clock, g.watch.zero = g.Model.Clock, g.Zero
	g.watch.forget(now)
	all := g.tracker.Agents(now, Longest)
	out := all[:0]
	// nobody is the chance that no conversation sends anything soon,
	// taking each one's return as independent of the others'.
	nobody := 1.0
	for _, a := range all {
		k := g.watch.convs[a.ID]
		if k == nil || now.Sub(a.Last) <= Floor {
			out = append(out, a)
			continue
		}
		if p := g.Model.Back.Chance(g.watch.conv(k, now)); p >= g.Bar {
			out = append(out, a)
		} else {
			nobody *= 1 - p
		}
	}
	if len(out) > 0 {
		return out
	}
	// Nobody counts by themselves. A server is still worth keeping, or
	// starting, when it is likely enough that somebody sends something:
	// one of many unlikely returns, or a conversation not begun yet. One
	// stand-in conversation asks the rule for one server.
	nobody *= 1 - g.Model.New.Chance(g.watch.all(now))
	if 1-nobody >= g.Bar {
		out = append(out, autoscale.Agent{ID: "somebody, soon", Last: now, Context: 1})
	}
	return out
}

// OwnPause is the best rule found that learns nothing: a conversation
// counts for a multiple of its own longest pause so far. An agent that
// has waited eight minutes for a tool before is given longer than one
// whose pauses were all seconds. It is here so that the model is compared
// with a hand-written rule that also treats agents differently, and not
// only with a clock that treats them all the same.
type OwnPause struct {
	// Times is the multiple. The result is kept between Floor and
	// Longest. A conversation with one request has no pause yet and
	// counts as it does today.
	Times float64

	tracker autoscale.Tracker
	watch   watch
}

func (o *OwnPause) Saw(id autoscale.ConversationID, size autoscale.Tokens, at time.Time) {
	o.tracker.Saw(id, size, at)
	o.watch.saw(id, size, at)
}

func (o *OwnPause) Agents(now time.Time) []autoscale.Agent {
	o.watch.forget(now)
	all := o.tracker.Agents(now, Longest)
	out := all[:0]
	for _, a := range all {
		limit := Today
		if k := o.watch.convs[a.ID]; k != nil && k.turns > 1 {
			limit = min(max(time.Duration(o.Times*float64(k.longestGap)), Floor), Longest)
		}
		if now.Sub(a.Last) <= limit {
			out = append(out, a)
		}
	}
	return out
}
