package autoscale_test

import (
	"reflect"
	"testing"
	"time"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

func TestMoreServersAreAskedForAtOnce(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	d, _ := Decide(cfg, Fixed(3), Observation{At: t0, Servers: fleet(Ready)}, Memory{})
	if d.Want.Int() != 3 || d.Reason != Grow {
		t.Errorf("want = %d (%v), want 3 (grow) at the first look", d.Want.Int(), d.Reason)
	}
}

func TestNoRuleGetsMoreThanTheMostAllowed(t *testing.T) {
	cfg := testConfig(t, 0, 2)
	d, _ := Decide(cfg, Fixed(3), Observation{At: t0, Servers: fleet(Ready)}, Memory{})
	if d.Want.Int() != 2 {
		t.Errorf("want = %d, and the most allowed is 2", d.Want.Int())
	}
	if d.Need != 3 {
		t.Errorf("need = %d, want the 3 the rule asked for, so the operator can see the limit bit", d.Need)
	}
}

func TestNoRuleGetsFewerThanTheFewestAllowed(t *testing.T) {
	cfg := testConfig(t, 1, 3)
	decisions, _ := watch(cfg, fleet(Ready), Memory{}, t0, time.Hour, always(0))
	for i, d := range decisions {
		if d.Want.Int() != 1 {
			t.Fatalf("look %d: want = %d (%v), and the fewest allowed is 1", i, d.Want.Int(), d.Reason)
		}
	}
}

func TestAServerIsRemovedOnlyAfterAWholeQuietPeriod(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	decisions, _ := watch(cfg, fleet(Ready, Ready), Memory{}, t0, cfg.Quiet, always(1))
	last := len(decisions) - 1
	for i, d := range decisions[:last] {
		if d.Want.Int() != 2 || d.Reason != Steady {
			t.Fatalf("after %v: want = %d (%v), want 2 (steady) until %v has passed", time.Duration(i)*5*time.Second, d.Want.Int(), d.Reason, cfg.Quiet)
		}
	}
	if d := decisions[last]; d.Want.Int() != 1 || d.Reason != Shrink {
		t.Errorf("after %v: want = %d (%v), want 1 (shrink)", cfg.Quiet, d.Want.Int(), d.Reason)
	}
}

func TestOneBusyMomentStartsTheQuietPeriodAgain(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	spike := 4 * time.Minute
	decisions, _ := watch(cfg, fleet(Ready, Ready), Memory{}, t0, spike+cfg.Quiet, func(at time.Duration) int {
		if at == spike {
			return 2
		}
		return 1
	})
	last := len(decisions) - 1
	for i, d := range decisions[:last] {
		if d.Want.Int() != 2 {
			t.Fatalf("after %v: want = %d (%v), want 2 until %v after the busy moment", time.Duration(i)*5*time.Second, d.Want.Int(), d.Reason, cfg.Quiet)
		}
	}
	if d := decisions[last]; d.Want.Int() != 1 {
		t.Errorf("%v after the busy moment: want = %d (%v), want 1", cfg.Quiet, d.Want.Int(), d.Reason)
	}
}

func TestServersAreRemovedOneAtATime(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	decisions, mem := watch(cfg, fleet(Ready, Ready, Ready), Memory{}, t0, cfg.Quiet, always(0))
	if d := decisions[len(decisions)-1]; d.Want.Int() != 2 || d.Reason != Shrink {
		t.Fatalf("with three servers and nothing to do: want = %d (%v), want 2 (shrink)", d.Want.Int(), d.Reason)
	}

	// While that server drains, no second one goes.
	draining := fleet(Ready, Ready, Draining)
	decisions, mem = watch(cfg, draining, mem, t0.Add(cfg.Quiet), time.Minute, always(0))
	for _, d := range decisions {
		if d.Want.Int() != 2 || d.Reason != DrainUnderWay {
			t.Fatalf("while one drains: want = %d (%v), want 2 (drain_under_way)", d.Want.Int(), d.Reason)
		}
	}

	// Once it has stopped, the next one may go.
	d, _ := Decide(cfg, Fixed(0), Observation{At: t0.Add(cfg.Quiet + 2*time.Minute), Servers: fleet(Ready, Ready)}, mem)
	if d.Want.Int() != 1 || d.Reason != Shrink {
		t.Errorf("after the drain: want = %d (%v), want 1 (shrink)", d.Want.Int(), d.Reason)
	}
}

func TestMissingCountsNeverRemoveAServer(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	servers := fleet(Ready, Ready)
	var mem Memory
	for at := time.Duration(0); at <= time.Hour; at += 5 * time.Second {
		var d Decision
		d, mem = Decide(cfg, Fixed(0), Observation{At: t0.Add(at), Stale: true, Servers: servers}, mem)
		if d.Want.Int() != 2 || d.Reason != StaleCounts {
			t.Fatalf("after %v without counts: want = %d (%v), want 2 (stale_counts)", at, d.Want.Int(), d.Reason)
		}
	}

	// The counts come back and say nothing is needed. That has to be
	// seen for a whole quiet period before it is believed.
	back := t0.Add(time.Hour + 5*time.Second)
	decisions, _ := watch(cfg, servers, mem, back, cfg.Quiet, always(0))
	last := len(decisions) - 1
	for i, d := range decisions[:last] {
		if d.Want.Int() != 2 {
			t.Fatalf("%v after the counts came back: want = %d (%v), want 2", time.Duration(i)*5*time.Second, d.Want.Int(), d.Reason)
		}
	}
	if d := decisions[last]; d.Want.Int() != 1 {
		t.Errorf("%v after the counts came back: want = %d (%v), want 1", cfg.Quiet, d.Want.Int(), d.Reason)
	}
}

func TestMissingCountsInTheMiddleStartTheQuietPeriodAgain(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	servers := fleet(Ready, Ready)
	_, mem := watch(cfg, servers, Memory{}, t0, 4*time.Minute, always(1))
	_, mem = Decide(cfg, Fixed(1), Observation{At: t0.Add(4*time.Minute + 5*time.Second), Stale: true, Servers: servers}, mem)
	decisions, _ := watch(cfg, servers, mem, t0.Add(4*time.Minute+10*time.Second), cfg.Quiet-5*time.Second, always(1))
	for i, d := range decisions {
		if d.Want.Int() != 2 {
			t.Fatalf("%v after the gap: want = %d (%v), want 2", time.Duration(i)*5*time.Second, d.Want.Int(), d.Reason)
		}
	}
}

func TestTheSpendingCapStopsEverything(t *testing.T) {
	cfg := testConfig(t, 1, 3) // the cap beats the fewest allowed, too
	cfg.SpendingCap = 10
	obs := Observation{At: t0, Servers: fleet(Ready, Ready), Spent: 9.99}

	if d, _ := Decide(cfg, Fixed(3), obs, Memory{}); d.Want.Int() != 3 {
		t.Errorf("one cent under the cap: want = %d (%v), want 3", d.Want.Int(), d.Reason)
	}
	obs.Spent = 10
	if d, _ := Decide(cfg, Fixed(3), obs, Memory{}); d.Want.Int() != 0 || d.Reason != CapReached {
		t.Errorf("at the cap: want = %d (%v), want 0 (cap_reached)", d.Want.Int(), d.Reason)
	}
}

// The autoscaler knows what it has spent without the gateway, so a gateway
// that cannot be reached must not switch the money limit off.
func TestTheSpendingCapHoldsWhenCountsAreMissing(t *testing.T) {
	cfg := testConfig(t, 1, 3)
	cfg.SpendingCap = 10
	obs := Observation{At: t0, Stale: true, Servers: fleet(Ready, Ready), Spent: 10}
	if d, _ := Decide(cfg, Fixed(2), obs, Memory{}); d.Want.Int() != 0 || d.Reason != CapReached {
		t.Errorf("counts missing and the cap reached: want = %d (%v), want 0 (cap_reached)", d.Want.Int(), d.Reason)
	}
	obs.Spent = 9.99
	if d, _ := Decide(cfg, Fixed(0), obs, Memory{}); d.Want.Int() != 2 || d.Reason != StaleCounts {
		t.Errorf("counts missing under the cap: want = %d (%v), want 2 (stale_counts)", d.Want.Int(), d.Reason)
	}
}

func TestNoCapMeansNoCap(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	d, _ := Decide(cfg, Fixed(2), Observation{At: t0, Servers: fleet(Ready), Spent: 1e9}, Memory{})
	if d.Want.Int() != 2 {
		t.Errorf("want = %d (%v), want 2", d.Want.Int(), d.Reason)
	}
}

func TestTheSameInputsGiveTheSameDecision(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	obs := Observation{At: t0, Servers: fleet(Ready), Waiting: 9, LongestWait: time.Minute, Agents: agents(30, 100_000, 50), Startup: 3 * time.Minute}
	for _, rule := range []Rule{Fixed(2), React{}, React{Dial: true}, Forecast{}, Forecast{Spare: true}, WhatIf{}} {
		a, memA := Decide(cfg, rule, obs, Memory{})
		b, memB := Decide(cfg, rule, obs, Memory{})
		if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(memA, memB) {
			t.Errorf("%s: two calls with the same inputs gave %+v and %+v", rule.Name(), a, b)
		}
	}
}

func TestEveryReasonHasAName(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range []Reason{Steady, Grow, Shrink, DrainUnderWay, StaleCounts, CapReached} {
		if seen[r.String()] {
			t.Errorf("two reasons are both called %q", r.String())
		}
		seen[r.String()] = true
	}
}
