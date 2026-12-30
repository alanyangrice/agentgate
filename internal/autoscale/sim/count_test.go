package sim_test

import (
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// twice is one agent that sends two requests with a long pause between.
func twice(pause time.Duration) sim.Load {
	return sim.Load{Name: "twice", Length: pause + time.Hour, Agents: []sim.Agent{{
		Name: "a", Recorded: []sim.Turn{{Prompt: 10_000, Reply: 100, Pause: pause}, {Prompt: 10_200, Reply: 100}},
	}}}
}

// nobody is a Counter for which no conversation ever counts.
type nobody struct{ saw int }

func (n *nobody) Saw(autoscale.ConversationID, autoscale.Tokens, time.Time) { n.saw++ }
func (n *nobody) Agents(time.Time) []autoscale.Agent                        { return nil }

func TestACounterDecidesWhoCountsInPlaceOfTheClock(t *testing.T) {
	// Eight minutes between the two requests. By the clock the agent
	// counts for ten, so its server is still there for the second.
	m := sim.Default()
	if res := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, twice(8*time.Minute)); res.Starts != 1 {
		t.Fatalf("by the clock the server was started %d times, want once", res.Starts)
	}
	// A counter for which nobody counts lets the server go after the
	// quiet period of five minutes, and the second request starts it again.
	n := &nobody{}
	m.Counter = func() sim.Counter { return n }
	res := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, twice(8*time.Minute))
	if res.Starts != 2 {
		t.Errorf("with a counter that counts nobody the server was started %d times, want twice", res.Starts)
	}
	if n.saw != 2 || res.Requests != 2 {
		t.Errorf("the counter was told of %d prompts and %d requests were answered, want 2 and 2", n.saw, res.Requests)
	}
}

func TestForesightCountsAnAgentWhoseNextRequestIsThatClose(t *testing.T) {
	// Twenty minutes between the two requests: too long for the clock.
	for _, c := range []struct {
		foresight time.Duration
		starts    int
	}{
		{0, 2},                // the clock gives up after ten minutes
		{25 * time.Minute, 1}, // the truth, far enough ahead, keeps the server throughout
		{2 * time.Minute, 2},  // the truth, two minutes ahead, lets it go and is late
	} {
		m := sim.Default()
		m.Foresight = c.foresight
		res := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, twice(20*time.Minute))
		if res.Starts != c.starts {
			t.Errorf("foresight of %v: %d starts, want %d", c.foresight, res.Starts, c.starts)
		}
	}
}

func TestForesightWithArrivalsStartsAServerBeforeAnyoneAsks(t *testing.T) {
	// One question, an hour into an empty day.
	l := sim.Load{Name: "one question", Length: 2 * time.Hour, Agents: []sim.Agent{{
		Name: "q", Person: true, Start: time.Hour, Recorded: []sim.Turn{{Prompt: 5_000, Reply: 100}},
	}}}
	m := sim.Default()
	m.Foresight = 5 * time.Minute
	late := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, l)
	if late.Person.WaitMax < m.Startup.Seconds() {
		t.Errorf("knowing only who comes back, the question waited %.0f s, want a whole startup: nobody was known yet", late.Person.WaitMax)
	}
	m.Arrivals = true
	early := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, l)
	if early.Person.WaitMax > 1 {
		t.Errorf("with new work seen five minutes ahead the question waited %.0f s, want none", early.Person.WaitMax)
	}
	if early.Starts != 1 || early.ServerHours > 0.5 {
		t.Errorf("%d starts and %.2f server hours for one question, want one start a few minutes ahead", early.Starts, early.ServerHours)
	}
}

func TestForesightSeesPastAStretchInWhichAnAgentSendsNothing(t *testing.T) {
	// The first reply ends three minutes in, once a server has started,
	// and the agent is due again ten seconds later. But it sends nothing
	// from minute 1 to minute 21. The truth is eighteen minutes away, not
	// ten seconds.
	l := sim.Load{Name: "off", Length: 90 * time.Minute, Agents: []sim.Agent{{
		Name: "a", Turns: 2, First: 10_000, Add: [2]autoscale.Tokens{100, 100}, Reply: [2]autoscale.Tokens{50, 50},
		Pause: [2]time.Duration{10 * time.Second, 10 * time.Second},
		Off:   [][2]time.Duration{{time.Minute, 21 * time.Minute}},
	}}}
	m := sim.Default()
	m.Foresight = 2 * time.Minute
	res := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, l)
	if res.Starts != 2 {
		t.Errorf("%d starts, want 2: the server should go while the agent is off and come back for its second request", res.Starts)
	}
}
