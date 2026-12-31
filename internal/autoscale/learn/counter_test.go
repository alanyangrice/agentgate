package learn

import (
	"math"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// always is trees that give the same chance whatever they are shown.
func always(chance float64) *Trees {
	return &Trees{Start: math.Log(chance / (1 - chance))}
}

func ids(agents []autoscale.Agent) []autoscale.ConversationID {
	var out []autoscale.ConversationID
	for _, a := range agents {
		out = append(out, a.ID)
	}
	return out
}

// countedFor is how long after its one request a conversation still
// counts, to the nearest ten seconds.
func countedFor(g *Guess) time.Duration {
	g.Saw("a", 1000, t0)
	last := time.Duration(-1)
	for d := time.Duration(0); d <= time.Hour; d += 10 * time.Second {
		for _, a := range g.Agents(t0.Add(d)) {
			if a.ID == "a" {
				last = d
			}
		}
	}
	return last
}

func TestWithNoModelAConversationCountsAsItDoesToday(t *testing.T) {
	if got := countedFor(&Guess{Bar: 0.5}); got != Today {
		t.Errorf("with no model a conversation counted for %v, want today's %v", got, Today)
	}
}

func TestAModelWithAPartMissingCountsAsToday(t *testing.T) {
	if got := countedFor(&Guess{Model: &Model{Back: always(0.999)}, Bar: 0.5}); got != Today {
		t.Errorf("a model with no trees for new conversations counted for %v, want today's %v", got, Today)
	}
}

func TestAModelThatSaysNeverCannotDropAConversationInItsFirstMinute(t *testing.T) {
	m := &Model{Back: always(0.001), New: always(0.001)}
	if got := countedFor(&Guess{Model: m, Bar: 0.5}); got != Floor {
		t.Errorf("a model sure nobody comes back counted the conversation for %v, want the floor of %v", got, Floor)
	}
}

func TestAModelThatSaysAlwaysCannotKeepAConversationPastTheLongest(t *testing.T) {
	m := &Model{Back: always(0.999), New: always(0.001)}
	if got := countedFor(&Guess{Model: m, Bar: 0.5}); got != Longest {
		t.Errorf("a model sure everybody comes back counted the conversation for %v, want the limit of %v", got, Longest)
	}
}

func TestTheBarIsWhereAConversationStartsToCount(t *testing.T) {
	m := &Model{Back: always(0.3), New: always(0.001)}
	if got := countedFor(&Guess{Model: m, Bar: 0.25}); got != Longest {
		t.Errorf("a chance of 0.3 over a bar of 0.25 counted for %v, want %v", got, Longest)
	}
	if got := countedFor(&Guess{Model: m, Bar: 0.35}); got != Floor {
		t.Errorf("a chance of 0.3 under a bar of 0.35 counted for %v, want %v", got, Floor)
	}
}

// Ten conversations with one chance in ten each are, together, more
// likely than not to send something. No one of them counts, and a server
// is still worth keeping.
func TestManyUnlikelyReturnsTogetherKeepOneServer(t *testing.T) {
	m := &Model{Back: always(0.1), New: always(0.001)}
	for n, want := range map[int]int{10: 1, 2: 0} {
		g := &Guess{Model: m, Bar: 0.5}
		for i := range n {
			g.Saw(autoscale.ConversationID(rune('a'+i)), 5000, t0)
		}
		got := g.Agents(t0.Add(5 * time.Minute))
		if len(got) != want {
			t.Errorf("%d conversations with one chance in ten each: %d counted (%v), want %d", n, len(got), ids(got), want)
		}
		if want == 1 && len(got) == 1 && got[0].Context > 100 {
			t.Errorf("the stand-in asks for %d tokens of memory, and it is there to ask for one server only", got[0].Context)
		}
	}
}

func TestANewConversationExpectedSoonKeepsOneServerBeforeAnyoneAsks(t *testing.T) {
	g := &Guess{Model: &Model{Back: always(0.001), New: always(0.9)}, Bar: 0.5}
	// Nothing has been seen for an hour. The model reads the moment and
	// says someone is about to begin.
	g.Saw("yesterday", 1000, t0)
	if got := g.Agents(t0.Add(time.Hour)); len(got) != 1 {
		t.Errorf("a new conversation is nine in ten likely and %d count, want one stand-in", len(got))
	}
	g = &Guess{Model: &Model{Back: always(0.001), New: always(0.2)}, Bar: 0.5}
	g.Saw("yesterday", 1000, t0)
	if got := g.Agents(t0.Add(time.Hour)); len(got) != 0 {
		t.Errorf("a new conversation is one in five likely and %v count, want none", ids(got))
	}
}

func TestTheModelIsGivenTheTimeOfDayOnlyWhenItWasTrainedWithIt(t *testing.T) {
	// A model whose one question is "is it before noon".
	morning := &Trees{Trees: [][]Node{{{Feature: len(allFeatures) - 2, Cut: 12, Below: 1}, {Feature: -1, Add: 5}, {Feature: -1, Add: -5}}}}
	for _, c := range []struct {
		clock bool
		hour  int
		want  int
	}{{true, 9, 1}, {true, 15, 0}, {false, 15, 1}} {
		g := &Guess{Model: &Model{Clock: c.clock, Back: always(0.001), New: morning}, Bar: 0.5, Zero: t0}
		g.Saw("early", 1000, t0)
		if got := g.Agents(t0.Add(time.Duration(c.hour) * time.Hour)); len(got) != c.want {
			t.Errorf("at %d h with the clock %v: %d count, want %d", c.hour, c.clock, len(got), c.want)
		}
	}
}

func TestOwnPauseGivesEachConversationAMultipleOfItsLongestPause(t *testing.T) {
	counted := func(pause time.Duration, requests int) time.Duration {
		o := &OwnPause{Times: 3}
		var last time.Time
		for i := range requests {
			last = t0.Add(time.Duration(i) * pause)
			o.Saw("a", 1000, last)
		}
		still := time.Duration(-1)
		for d := time.Duration(0); d <= time.Hour; d += 10 * time.Second {
			if len(o.Agents(last.Add(d))) == 1 {
				still = d
			}
		}
		return still
	}
	for _, c := range []struct {
		name     string
		pause    time.Duration
		requests int
		want     time.Duration
	}{
		{"pauses of two minutes", 2 * time.Minute, 4, 6 * time.Minute},
		{"pauses of five seconds: never under the floor", 5 * time.Second, 4, Floor},
		{"pauses of twenty minutes: never over the limit", 20 * time.Minute, 3, Longest},
		{"one request and no pause yet: as today", time.Minute, 1, Today},
	} {
		if got := counted(c.pause, c.requests); got != c.want {
			t.Errorf("%s: counted for %v, want %v", c.name, got, c.want)
		}
	}
}

// An agent that once paused two minutes may do so again, though its last
// pause was thirty seconds.
func TestOwnPauseGoesByTheLongestPauseAndNotTheLast(t *testing.T) {
	o := &OwnPause{Times: 3}
	o.Saw("a", 1000, t0)
	o.Saw("a", 1000, t0.Add(2*time.Minute))
	last := t0.Add(2*time.Minute + 30*time.Second)
	o.Saw("a", 1000, last)
	if got := o.Agents(last.Add(5 * time.Minute)); len(got) != 1 {
		t.Errorf("five minutes on, %v count: want a, for three times its longest pause of two minutes", ids(got))
	}
	if got := o.Agents(last.Add(7 * time.Minute)); len(got) != 0 {
		t.Errorf("seven minutes on, %v still count, want nobody", ids(got))
	}
}

func TestRecorderCountsAsTodayAndKeepsEveryPrompt(t *testing.T) {
	r := &Recorder{}
	r.Saw("a", 1000, t0)
	r.Saw("b", 2000, t0.Add(time.Minute))
	if len(r.Events) != 2 || r.Events[1] != (Event{"b", 2000, t0.Add(time.Minute)}) {
		t.Errorf("recorded %+v, want both prompts as they came", r.Events)
	}
	if got := r.Agents(t0.Add(10*time.Minute + 30*time.Second)); len(got) != 1 || got[0].ID != "b" {
		t.Errorf("ten and a half minutes on, %v count, want only b", ids(got))
	}
}
