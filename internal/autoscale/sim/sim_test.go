package sim_test

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
	"github.com/alanyangrice/agentgate/internal/core"
)

var scaling = []autoscale.Rule{
	autoscale.React{},
	autoscale.React{Dial: true},
	autoscale.Forecast{},
	autoscale.Forecast{Spare: true},
	autoscale.WhatIf{},
}

// load returns the load whose name starts with that number.
func load(t *testing.T, number string) sim.Load {
	t.Helper()
	for _, l := range sim.Loads(1) {
		if len(l.Name) > len(number) && l.Name[:len(number)+1] == number+" " {
			return l
		}
	}
	t.Fatalf("there is no load %s", number)
	return sim.Load{}
}

func run(rule autoscale.Rule, l sim.Load) sim.Result {
	m := sim.Default()
	return sim.Run(m, m.Config(autoscale.Balanced), rule, l)
}

// replay walks a run's events and reports the most servers billed at once
// and the state each server ended in. It fails on a move a server's life
// does not allow.
func replay(t *testing.T, events []sim.Event) (most int, end map[core.ServerID]autoscale.State) {
	t.Helper()
	end = map[core.ServerID]autoscale.State{}
	for _, e := range events {
		if !end[e.Server].CanBecome(e.State) {
			t.Fatalf("at %v %s went from %v to %v", e.At, e.Server, end[e.Server], e.State)
		}
		end[e.Server] = e.State
		billed := 0
		for _, s := range end {
			if s.Billed() {
				billed++
			}
		}
		most = max(most, billed)
	}
	return most, end
}

// The promises that hold for every rule on every load: all the work is
// done, no reply is cut by a server being removed, never more than three
// servers are paid for, and no server is left on when the work is over.
func TestEveryRuleOnEveryLoad(t *testing.T) {
	for _, l := range sim.Loads(1) {
		for _, rule := range scaling {
			t.Run(l.Name+"/"+rule.Name(), func(t *testing.T) {
				t.Parallel()
				res := run(rule, l)
				if res.Unfinished != 0 {
					t.Errorf("%d requests were not finished", res.Unfinished)
				}
				if res.Cut != 0 {
					t.Errorf("%d replies were cut by a server being stopped", res.Cut)
				}
				most, end := replay(t, res.Events)
				if most > autoscale.HardMax {
					t.Errorf("%d servers were billed at once, and the limit is %d", most, autoscale.HardMax)
				}
				for id, state := range end {
					if state != autoscale.Stopped {
						t.Errorf("%s was left %v after the work was over", id, state)
					}
				}
				if res.Starts != res.Stops {
					t.Errorf("%d starts and %d stops", res.Starts, res.Stops)
				}
			})
		}
	}
}

func TestTheSameSeedGivesTheSameRun(t *testing.T) {
	l := load(t, "4")
	a, b := run(autoscale.Forecast{}, l), run(autoscale.Forecast{}, l)
	if !reflect.DeepEqual(a, b) {
		t.Error("two runs of the same load and rule differ")
	}
	other := sim.Loads(2)[3]
	if c := run(autoscale.Forecast{}, other); reflect.DeepEqual(a.Swarm, c.Swarm) {
		t.Error("another seed gave exactly the same waits, so the seed is not used")
	}
}

func TestAFixedFleetNeverChangesAndIsPaidForThroughout(t *testing.T) {
	l := load(t, "1")
	res := run(autoscale.Fixed(1), l)
	if res.Starts != 0 || res.Stops != 0 || len(res.Events) != 0 {
		t.Errorf("starts = %d, stops = %d, events = %d; want none", res.Starts, res.Stops, len(res.Events))
	}
	if want := l.Length.Hours() * 3.36; res.Dollars < want-0.01 || res.Dollars > want+0.01 {
		t.Errorf("cost $%.2f, want $%.2f for one server for %v", res.Dollars, want, l.Length)
	}
}

func TestNothingIsPaidForBeforeTheFirstRequestOrAfterTheLast(t *testing.T) {
	l := load(t, "3") // the first request comes after five minutes
	res := run(autoscale.Forecast{}, l)
	if first := res.Events[0]; first.At < 5*time.Minute || first.State != autoscale.Starting {
		t.Errorf("the first event is %v at %v, want a start at 5 minutes or later", first.State, first.At)
	}
	last := res.Events[len(res.Events)-1]
	if last.State != autoscale.Stopped || last.At >= l.Length {
		t.Errorf("the last event is %v at %v, want a stop before the end at %v", last.State, last.At, l.Length)
	}
	if fixed := run(autoscale.Fixed(1), l); res.Dollars >= fixed.Dollars*1.5 {
		t.Errorf("cost $%.2f, and one server left on all the time cost $%.2f", res.Dollars, fixed.Dollars)
	}
}

func TestAFirstRequestWaitsOneStartupAndNoLonger(t *testing.T) {
	res := run(autoscale.Forecast{}, load(t, "3"))
	startup := sim.Default().Startup.Seconds()
	if res.Swarm.WaitMax < startup-10 || res.Swarm.WaitMax > startup+10 {
		t.Errorf("the longest wait was %.0f s, want about one startup of %.0f s", res.Swarm.WaitMax, startup)
	}
}

func TestASteadyLoadDoesNotStartAndStopServersInTurns(t *testing.T) {
	// Twenty agents need two servers. Anything more is a server that was
	// stopped and started again, or one that was never needed.
	res := run(autoscale.Forecast{}, load(t, "1"))
	if res.Starts != 2 {
		t.Errorf("%d starts, want 2", res.Starts)
	}
}

func TestTheForecastStartsAServerBeforeAnyoneWaits(t *testing.T) {
	// The ramp: the load grows slowly past what one server holds.
	l := load(t, "2")
	forecast, one := run(autoscale.Forecast{}, l), run(autoscale.Fixed(1), l)
	if forecast.Starts != 2 {
		t.Fatalf("the forecast started %d servers, want 2", forecast.Starts)
	}
	if forecast.Swarm.WaitP95 > 1 {
		t.Errorf("with the forecast, 1 request in 20 waited %.0f s or more, want under 1 s", forecast.Swarm.WaitP95)
	}
	if forecast.Reread*5 > one.Reread {
		t.Errorf("the forecast reread %d tokens and one server reread %d, want under a fifth", forecast.Reread, one.Reread)
	}
}

func TestAgentsThatAreAllRunningToolsKeepTheirServers(t *testing.T) {
	// Fifteen agents go quiet for 13 minutes, twice, and come back.
	l := load(t, "6")
	counted := run(autoscale.Forecast{}, l)
	if counted.Starts != 2 {
		t.Errorf("%d servers were started, want 2: none should go in a pause", counted.Starts)
	}

	// The same rule, when an agent stops counting after a minute of
	// quiet: the servers go in each pause and have to be started again.
	m := sim.Default()
	m.ActiveFor = time.Minute
	forgotten := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, l)
	if forgotten.Starts <= counted.Starts {
		t.Errorf("%d servers were started when quiet agents stop counting, want more than %d", forgotten.Starts, counted.Starts)
	}
	if forgotten.Swarm.Total <= counted.Swarm.Total {
		t.Errorf("a request took %.1f s when quiet agents stop counting and %.1f s when they count, want longer", forgotten.Swarm.Total, counted.Swarm.Total)
	}
}

// The comparison of rules hangs on this part of the model. A server whose
// memory is full lets go of the conversation used longest ago, and that
// agent's next request is read again from the start. Without it one server
// would be as fast as three and no rule would be better than another.
func TestConversationsThatDoNotFitOnOneServerAreReadAgain(t *testing.T) {
	// Twenty conversations of up to 150,000 tokens are 3,000,000, and a
	// server holds 2,000,000. Two servers hold them all.
	crowded := load(t, "1")
	one, two := run(autoscale.Fixed(1), crowded), run(autoscale.Fixed(2), crowded)
	if one.Reread < 100_000_000 || one.Reread < 20*two.Reread {
		t.Errorf("one server reread %d tokens and two reread %d, want over 100,000,000 and over twenty times as many", one.Reread, two.Reread)
	}
	if one.Swarm.Total < 1.3*two.Swarm.Total {
		t.Errorf("a request took %.1f s on one server and %.1f s on two, want at least 30%% longer", one.Swarm.Total, two.Swarm.Total)
	}

	// Four conversations fit, and then nothing is read twice.
	if few := run(autoscale.Fixed(1), load(t, "7")); few.Reread != 0 {
		t.Errorf("four conversations on one server reread %d tokens, want none", few.Reread)
	}
}

func TestAServerThatWasStoppedHasForgottenItsConversations(t *testing.T) {
	// Four agents work, are away for half an hour, and carry on. That is
	// long enough for their server to be stopped.
	l := sim.Load{Name: "away and back", Length: 2 * time.Hour}
	for i := range 4 {
		l.Agents = append(l.Agents, sim.Agent{
			Name: fmt.Sprintf("agent-%d", i), Turns: 30, Seed: int64(i), Off: [][2]time.Duration{{10 * time.Minute, 40 * time.Minute}},
			First: 20_000, Limit: 150_000, Add: [2]autoscale.Tokens{2_000, 6_000},
			Reply: [2]autoscale.Tokens{300, 1_500}, Pause: [2]time.Duration{5 * time.Second, 40 * time.Second},
		})
	}
	kept, stopped := run(autoscale.Fixed(1), l), run(autoscale.Forecast{}, l)
	if kept.Reread != 0 {
		t.Fatalf("a server that stayed on reread %d tokens, want none", kept.Reread)
	}
	if stopped.Starts != 2 {
		t.Fatalf("%d starts, want 2: the server should be stopped while the agents are away", stopped.Starts)
	}
	// Each of the four comes back with a conversation of at least its
	// first prompt, and the new server has none of it.
	if stopped.Reread < 4*20_000 {
		t.Errorf("after a stop and a start %d tokens were read again, want at least 80,000", stopped.Reread)
	}
}

func TestRequestsWaitForMemoryThoughSlotsAreFree(t *testing.T) {
	// Twelve requests at once on one server of sixteen slots. Each
	// reserves its prompt and 1,024 for the reply, and 1,800,000 may be
	// reserved in all.
	at := func(prompt autoscale.Tokens) sim.Result {
		l := sim.Load{Name: "at once", Length: 10 * time.Minute}
		for i := range 12 {
			l.Agents = append(l.Agents, sim.Agent{
				Name: fmt.Sprintf("agent-%02d", i), Turns: 1, Seed: int64(i),
				First: prompt, Reply: [2]autoscale.Tokens{500, 500},
			})
		}
		return run(autoscale.Fixed(1), l)
	}
	if fit := at(100_000); fit.Swarm.WaitMax != 0 || fit.Swarm.N != 12 {
		t.Errorf("twelve prompts of 100,000: %d answered, the longest wait %.0f s; want all twelve and no wait", fit.Swarm.N, fit.Swarm.WaitMax)
	}
	if tight := at(150_000); tight.Swarm.WaitMax == 0 || tight.Swarm.N != 12 {
		t.Errorf("twelve prompts of 150,000: %d answered, the longest wait %.0f s; want all twelve and the twelfth to wait", tight.Swarm.N, tight.Swarm.WaitMax)
	}
}

func TestAPersonGoesAheadOfTheSwarm(t *testing.T) {
	// Forty agents with short conversations on one server: its sixteen
	// slots are always taken and there is always a line. Ten people ask
	// one question each.
	l := sim.Load{Name: "full slots", Length: 30 * time.Minute}
	for i := range 40 {
		l.Agents = append(l.Agents, sim.Agent{
			Name: fmt.Sprintf("agent-%02d", i), Turns: 30, Seed: int64(i),
			First: 20_000, Limit: 30_000, Add: [2]autoscale.Tokens{500, 500},
			Reply: [2]autoscale.Tokens{500, 1_000}, Pause: [2]time.Duration{time.Second, 5 * time.Second},
		})
	}
	for i := range 10 {
		l.Agents = append(l.Agents, sim.Agent{
			Name: fmt.Sprintf("question-%02d", i), Person: true, Turns: 1, Seed: int64(100 + i),
			Start: time.Duration(i+1) * time.Minute, First: 5_000, Reply: [2]autoscale.Tokens{100, 100},
		})
	}
	res := run(autoscale.Fixed(1), l)
	if res.Person.N != 10 || res.Swarm.WaitP95 < 5 {
		t.Fatalf("%d questions were answered and 1 swarm request in 20 waited %.0f s: this load does not test the order", res.Person.N, res.Swarm.WaitP95)
	}
	if res.Person.WaitMax > 1 {
		t.Errorf("a person waited %.0f s behind the swarm, want 1 s at most", res.Person.WaitMax)
	}
}

func TestTheSpendingCapHoldsAndRunningRepliesFinish(t *testing.T) {
	m := sim.Default()
	cfg := m.Config(autoscale.Balanced)
	cfg.SpendingCap = 2
	res := sim.Run(m, cfg, autoscale.Forecast{}, load(t, "1"))

	// Replies that are running finish, so the bill goes over the cap by
	// what the servers cost while they drain: at the very most, every
	// server for the whole drain deadline.
	over := float64(autoscale.HardMax) * cfg.DrainDeadline.Hours() * float64(m.PricePerHour)
	if res.Dollars < 2 || res.Dollars > 2+over {
		t.Errorf("cost $%.3f, want $2 and at most $%.2f over", res.Dollars, over)
	}
	if _, end := replay(t, res.Events); len(end) == 0 {
		t.Error("no server ever ran")
	} else {
		for id, state := range end {
			if state != autoscale.Stopped {
				t.Errorf("%s was left %v after the cap", id, state)
			}
		}
	}
	if res.Cut != 0 {
		t.Errorf("%d replies were cut, want every reply that was running to finish", res.Cut)
	}
	if res.Unfinished == 0 {
		t.Error("every request finished, so the cap did not bite")
	}
}

func TestAReplyThatNeverEndsIsCutAtTheDrainDeadline(t *testing.T) {
	m := sim.Default()
	cfg := m.Config(autoscale.Balanced)
	cfg.SpendingCap = 0.5
	// One agent whose reply takes over an hour to write.
	l := sim.Load{Name: "endless", Length: 2 * time.Hour, Agents: []sim.Agent{{
		Name: "writer", Turns: 1, First: 10_000, Reply: [2]autoscale.Tokens{200_000, 200_000},
	}}}
	res := sim.Run(m, cfg, autoscale.Forecast{}, l)
	if res.Cut != 1 {
		t.Fatalf("%d replies were cut, want 1", res.Cut)
	}
	var drained, stopped time.Duration
	for _, e := range res.Events {
		switch e.State {
		case autoscale.Draining:
			drained = e.At
		case autoscale.Stopped:
			stopped = e.At
		case autoscale.Starting, autoscale.Ready:
		}
	}
	if got := stopped - drained; got != cfg.DrainDeadline {
		t.Errorf("the server was stopped %v after it began to drain, want the deadline of %v", got, cfg.DrainDeadline)
	}
}

func TestKeepingOneServerOnSparesTheFirstRequestItsWait(t *testing.T) {
	m := sim.Default()
	cfg := m.Config(autoscale.Balanced)
	limits, err := autoscale.NewLimits(1, autoscale.HardMax)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Limits = limits
	l := load(t, "8") // one question every half hour
	kept, zero := sim.Run(m, cfg, autoscale.Forecast{}, l), run(autoscale.Forecast{}, l)
	if kept.Person.WaitMax > 2 {
		t.Errorf("with one server kept on, a question waited %.0f s", kept.Person.WaitMax)
	}
	if zero.Person.WaitMax < m.Startup.Seconds()-10 {
		t.Errorf("from zero, the longest wait was %.0f s, want about a startup", zero.Person.WaitMax)
	}
	if kept.Dollars <= zero.Dollars {
		t.Errorf("keeping one on cost $%.2f and scaling to zero $%.2f, want more", kept.Dollars, zero.Dollars)
	}
}

// ---- two clouds ----

// twoClouds is the default model with three servers in aws at $3 an hour
// and three in azure at $6. full is when aws has no machine to give.
func twoClouds(full ...[2]time.Duration) sim.Model {
	m := sim.Default()
	m.Retry = time.Minute
	m.Clouds = []sim.Place{
		{Name: "aws", Servers: 3, PricePerHour: 3, Startup: 3 * time.Minute, Full: full},
		{Name: "azure", Servers: 3, PricePerHour: 6, Startup: 3 * time.Minute},
	}
	return m
}

func runIn(m sim.Model, l sim.Load) sim.Result {
	return sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, l)
}

// With machines to be had in both clouds, nothing is ever paid for in the
// dear one, and the result is the one a single cloud gives.
func TestWithMachinesInBothCloudsOnlyTheCheapOneIsUsed(t *testing.T) {
	l := load(t, "2")
	both := runIn(twoClouds(), l)
	if both.HoursIn["azure"] != 0 || both.HoursIn["aws"] == 0 {
		t.Fatalf("the hours paid for are %v, want all of them in aws", both.HoursIn)
	}
	alone := sim.Default()
	alone.PricePerHour = 3
	if one := runIn(alone, l); one.Dollars != both.Dollars || one.Swarm != both.Swarm {
		t.Errorf("two clouds cost $%.2f with swarm times %+v, one cloud $%.2f with %+v; want the same", both.Dollars, both.Swarm, one.Dollars, one.Swarm)
	}
}

// AWS has no machine for the first half hour. With Azure to fall back on
// the load is served about as fast as if nothing had happened. Without it
// the requests wait for the half hour.
func TestWhenTheCheapCloudHasNoMachineTheOtherServesTheLoad(t *testing.T) {
	l := load(t, "2")
	out := [2]time.Duration{0, 30 * time.Minute}
	fine := runIn(twoClouds(), l)
	with := runIn(twoClouds(out), l)
	alone := twoClouds(out)
	alone.Clouds = alone.Clouds[:1]
	without := runIn(alone, l)

	if with.HoursIn["azure"] == 0 || with.Refused == 0 {
		t.Fatalf("with aws out, %v hours were paid for and %d starts refused; want hours in azure and refused starts", with.HoursIn, with.Refused)
	}
	if with.Swarm.WaitMean > fine.Swarm.WaitMean+5 {
		t.Errorf("with azure to fall back on the swarm waits %.1f s on average, and %.1f s when aws has machines; want about the same", with.Swarm.WaitMean, fine.Swarm.WaitMean)
	}
	if without.Swarm.WaitMean < with.Swarm.WaitMean+10 {
		t.Errorf("without azure the swarm waits %.1f s on average, with it %.1f s; want it far longer without", without.Swarm.WaitMean, with.Swarm.WaitMean)
	}
	// Each hour is charged at the price of the cloud it was in.
	if want := with.HoursIn["aws"]*3 + with.HoursIn["azure"]*6; with.Dollars < want-0.001 || with.Dollars > want+0.001 {
		t.Errorf("the bill is $%.3f for %v hours, want $%.3f", with.Dollars, with.HoursIn, want)
	}
	// A cloud that refused is left alone for longer each time. Asked at
	// every look it would refuse 360 times in the half hour.
	if with.Refused > 8 {
		t.Errorf("aws was asked and refused %d times in half an hour, want a handful", with.Refused)
	}
	// With one cloud there is nowhere else to go, so it is not left
	// alone: it is asked at every look, and a server starts as soon as
	// it has a machine. Left alone for a wait that doubles, it was still
	// being left alone long after the half hour was over.
	if without.Refused < 300 {
		t.Errorf("aws alone was asked and refused %d times in half an hour, want it asked at every look, about 360 times", without.Refused)
	}
}

// Once AWS has machines again the servers move back there, one at a time
// and with the new one ready before the old one goes. A quarter of an hour
// after the outage nothing is paid for in Azure any more, and no reply was
// cut by the move.
func TestServersMoveBackOnceTheCheapCloudHasMachinesAgain(t *testing.T) {
	const outage = 30 * time.Minute
	res := runIn(twoClouds([2]time.Duration{0, outage}), load(t, "1"))
	if res.HoursIn["azure"] == 0 {
		t.Fatal("no hour was paid for in azure, so this test showed nothing")
	}
	var early []sim.Event
	for _, e := range res.Events {
		if e.At <= outage+15*time.Minute {
			early = append(early, e)
		}
	}
	_, then := replay(t, early)
	on := 0
	for id, state := range then {
		if !state.Billed() {
			continue
		}
		on++
		if id[:3] != "aws" {
			t.Errorf("%s is still %v a quarter of an hour after aws had machines again; want every server back in aws", id, state)
		}
	}
	if on == 0 {
		t.Fatal("no server was on a quarter of an hour after the outage, so this test showed nothing")
	}
	// The load needs two servers throughout. From the moment two are
	// ready, two stay ready all through the move: the new one is up
	// before the old one is told to drain.
	state, two := map[core.ServerID]autoscale.State{}, false
	for _, e := range early {
		state[e.Server] = e.State
		ready := 0
		for _, s := range state {
			if s == autoscale.Ready {
				ready++
			}
		}
		two = two || ready == 2
		if two && ready < 2 {
			t.Errorf("at %v only %d server is ready, after %s went %v; want two ready all through the move", e.At, ready, e.Server, e.State)
		}
	}
	// Two servers ran in azure for the half hour and the few minutes of
	// the move. Left there, they would have run for the hour after it too.
	if res.HoursIn["azure"] > 1.5 {
		t.Errorf("%.1f hours were paid for in azure, want about 1.3: the half hour of the outage for two servers, and the move", res.HoursIn["azure"])
	}
	if res.Cut != 0 {
		t.Errorf("%d replies were cut by the move, want none", res.Cut)
	}
}

// Both clouds are out, the dear one for five minutes and the cheap one for
// half an hour. With nowhere else to go, both are asked at every look, and
// a server starts in the dear cloud within seconds of its having a machine.
// Left alone for their doubling waits, the first server would have come
// minutes later.
func TestWhenEveryCloudIsOutTheFirstWithAMachineIsUsedAtOnce(t *testing.T) {
	m := twoClouds([2]time.Duration{0, 30 * time.Minute})
	m.Clouds[1].Full = [][2]time.Duration{{0, 5 * time.Minute}}
	res := runIn(m, load(t, "2"))
	if len(res.Events) == 0 {
		t.Fatal("no server was ever started")
	}
	first := res.Events[0]
	if first.Server[:5] != "azure" || first.At < 5*time.Minute || first.At > 5*time.Minute+15*time.Second {
		t.Errorf("the first server is %s, started at %v; want one in azure within seconds of the five minutes it was out for", first.Server, first.At)
	}
}

// The cheap cloud is out for the first two minutes only, so the one server
// the load needs starts in the dear cloud, and the cheap one has machines
// again before the autoscaler has watched a whole quiet period. It does
// not move the server back yet: until then it would not take a spare
// server away, and the two would both stay on. The move starts when the
// quiet period is over, and one replacement is all that is started.
func TestTheMoveBackWaitsUntilASpareServerWouldBeTakenAway(t *testing.T) {
	m := twoClouds([2]time.Duration{0, 2 * time.Minute})
	quiet := m.Config(autoscale.Balanced).Quiet
	res := runIn(m, load(t, "2"))
	state, moved := map[core.ServerID]autoscale.State{}, false
	for _, e := range res.Events {
		if e.At > 3*quiet {
			break
		}
		state[e.Server] = e.State
		on := 0
		for _, s := range state {
			if s.Billed() {
				on++
			}
		}
		if on > 2 {
			t.Errorf("at %v, %d servers are on for a load that needs one; want the one and its replacement at most", e.At, on)
		}
		if e.Server[:3] == "aws" && e.State == autoscale.Starting {
			moved = true
			if e.At < quiet {
				t.Errorf("%s was started at %v, before a whole quiet period of %v had been watched", e.Server, e.At, quiet)
			}
		}
	}
	if !moved {
		t.Fatalf("no server was started in aws in the first %v, so this test showed nothing", 3*quiet)
	}
}

// A server takes as long to start as its own cloud says.
func TestAServerTakesItsOwnCloudsTimeToStart(t *testing.T) {
	m := twoClouds([2]time.Duration{0, time.Hour})
	m.Clouds[1].Startup = 7 * time.Minute
	res := runIn(m, load(t, "2"))
	begun := map[core.ServerID]time.Duration{}
	seen := false
	for _, e := range res.Events {
		switch {
		case e.State == autoscale.Starting:
			begun[e.Server] = e.At
		case e.State == autoscale.Ready && e.Server[:5] == "azure":
			seen = true
			if took := e.At - begun[e.Server]; took != 7*time.Minute {
				t.Errorf("%s took %v to start, want the 7 min of azure", e.Server, took)
			}
		}
	}
	if !seen {
		t.Fatal("no server became ready in azure, so this test showed nothing")
	}
}
