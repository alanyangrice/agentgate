package learn

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

var t0 = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func at(seconds float64) time.Time {
	return t0.Add(time.Duration(seconds * float64(time.Second)))
}

// One conversation sends at 0 s and at 100 s and is then quiet, in a log
// of 1,000 s, and the question is whether it is back within 60 s.
func TestAnExampleHoldsOnlyWhatWasKnownAndItsAnswerComesFromLater(t *testing.T) {
	log := Log{End: at(1000), Zero: t0, Events: []Event{{"a", 500, at(0)}, {"a", 900, at(100)}}}
	back, _ := Learn([]Log{log}, time.Minute, false)

	type row struct {
		quiet, requests float64
		yes             bool
	}
	var got []row
	for i, r := range back.Rows {
		got = append(got, row{r[0], r[1], back.Yes[i]})
	}
	find := func(quiet, requests float64) (row, bool) {
		for _, g := range got {
			if g.quiet == quiet && g.requests == requests {
				return g, true
			}
		}
		return row{}, false
	}
	// 5 s after the first request, the next is 95 s away: not within 60.
	if g, ok := find(5, 1); !ok || g.yes {
		t.Errorf("5 s after the first request: got %+v (found %v), want an example that says not back within a minute", g, ok)
	}
	// 54 s after it, the next is 46 s away.
	if g, ok := find(54, 1); !ok || !g.yes {
		t.Errorf("54 s after the first request: got %+v (found %v), want an example that says back within a minute", g, ok)
	}
	for _, g := range got {
		// Asked once the second request has come, a question about the
		// quiet after the first would be reading the future.
		if g.requests == 1 && g.quiet >= 100 {
			t.Errorf("an example asks about the first request's quiet %v s on, when the second had arrived", g.quiet)
		}
		// After the second request it never comes back.
		if g.requests == 2 && g.yes {
			t.Errorf("an example says the conversation came back %v s after its last request", g.quiet)
		}
		// The log ends at 1,000 s. From 840 s on (100 + quiet + 60 over
		// 1,000) nobody can say it did not come back.
		if g.requests == 2 && 100+g.quiet+60 > 1000 {
			t.Errorf("an example answers for %v s after the last request, past where the log can know", g.quiet)
		}
	}
	if _, ok := find(5, 2); !ok {
		t.Error("no example for the quiet after the second request")
	}
}

func TestANewConversationSoonIsAYes(t *testing.T) {
	// "a" begins at 0 s and "b" at 300 s. Asked every 30 s whether a new
	// conversation begins within a minute.
	log := Log{End: at(1000), Zero: t0, Events: []Event{{"a", 500, at(0)}, {"a", 600, at(200)}, {"b", 500, at(300)}}}
	_, fresh := Learn([]Log{log}, time.Minute, false)
	// The questions come in order, one every 30 s from the first request.
	asked := func(second int) bool { return fresh.Yes[second/30] }
	for second, want := range map[int]bool{30: false, 210: false, 240: true, 270: true, 300: false, 540: false} {
		if got := asked(second); got != want {
			t.Errorf("asked at %d s whether a new conversation begins within a minute: %v, want %v", second, got, want)
		}
	}
	// A request of a conversation already known is not a new one: "a" at
	// 200 s must not make 150 s a yes.
	if asked(150) {
		t.Error("a known conversation's next request was counted as a new conversation")
	}
	// The number the model is given at 240 s is how long ago the last new
	// conversation began, which is "a" at 0 s and not "b", still to come.
	if since := fresh.Rows[240/30][1]; since != 240 {
		t.Errorf("at 240 s the last new conversation is said to have begun %v s ago, want 240", since)
	}
}

// builders makes a log of two kinds of caller. A builder sends, waits four
// minutes for a build, and sends again, eight times. A one-shot sends once.
// Three minutes after a request they look the same to a clock.
func builders(seed int) Log {
	var log Log
	for i := range 40 {
		start := float64(i*97 + seed*13)
		for turn := range 8 {
			log.Events = append(log.Events, Event{autoscale.ConversationID(fmt.Sprintf("builder-%d-%d", seed, i)), autoscale.Tokens(20_000 + turn*3_000), at(start + float64(turn)*240)})
		}
		log.Events = append(log.Events, Event{autoscale.ConversationID(fmt.Sprintf("once-%d-%d", seed, i)), 6_000, at(start + 31)})
	}
	sortEvents(log.Events)
	log.End, log.Zero = at(40*97+8*240+3600), t0
	return log
}

func sortEvents(events []Event) {
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && events[j].At.Before(events[j-1].At); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

// The point of the whole experiment in small: at the same quiet time, a
// trained model keeps the agent that has paused this long before and lets
// go of the caller that has not. A clock has to treat them alike.
func TestATrainedModelTellsApartCallersAClockCannot(t *testing.T) {
	model := Train([]Log{builders(1), builders(2)}, 3*time.Minute, false)
	g := &Guess{Model: model, Bar: 0.5, Zero: t0}
	for turn := range 3 {
		g.Saw("builder", autoscale.Tokens(20_000+turn*3_000), at(float64(turn)*240))
	}
	g.Saw("once", 6_000, at(480))
	// Three minutes after both last sent.
	counted := map[autoscale.ConversationID]bool{}
	for _, a := range g.Agents(at(480 + 180)) {
		counted[a.ID] = true
	}
	if !counted["builder"] {
		t.Error("the agent that pauses four minutes every time was dropped after three")
	}
	if counted["once"] {
		t.Error("a caller of the kind that never comes back is still counted after three minutes")
	}
	if s := Judge(model.Back, func() Examples { e, _ := Learn([]Log{builders(3)}, 3*time.Minute, false); return e }()); s.Order < 0.95 {
		t.Errorf("on a log it was not trained on the model orders %.2f of pairs right, want 0.95", s.Order)
	}
}

func TestUsesNamesTheNumbersTheModelLeansOn(t *testing.T) {
	model := Train([]Log{builders(1)}, 3*time.Minute, false)
	back, fresh := model.Uses(3)
	if len(back) != 3 || len(fresh) != 3 {
		t.Fatalf("asked for three each, got %v and %v", back, fresh)
	}
	total := 0.0
	for _, u := range model.Back.Used {
		total += u
	}
	if math.Abs(total-1) > 1e-6 {
		t.Errorf("the shares add up to %v, want 1", total)
	}
	if len(convFeatures) != len(model.Back.Used) || len(allFeatures) != len(model.New.Used) {
		t.Errorf("the names (%d and %d) and the numbers (%d and %d) are out of step", len(convFeatures), len(allFeatures), len(model.Back.Used), len(model.New.Used))
	}
}
