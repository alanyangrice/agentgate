package autoscale_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

// These tests state where servers are started and stopped when they run in
// two clouds. The names are chosen so that the dearer cloud's servers come
// first by name: a rule that only followed the names would fail.

// twoClouds is a config in which a server in "east" costs $6 an hour and
// one in "west" $3.
func twoClouds(t *testing.T) Config {
	t.Helper()
	cfg := testConfig(t, 0, 3)
	cfg.Clouds = map[core.CloudName]Cloud{
		"east": {PricePerHour: 6, Startup: 3 * time.Minute},
		"west": {PricePerHour: 3, Startup: 3 * time.Minute},
	}
	return cfg
}

// in is one server in a cloud. Its name starts with the cloud's.
func in(cloud core.CloudName, n int, state State) Server {
	return Server{ID: core.ServerID(fmt.Sprintf("%s-%d", cloud, n)), Cloud: cloud, State: state, Since: t0}
}

func steps(actions []Action) []string {
	var out []string
	for _, a := range actions {
		out = append(out, a.Step.String()+" "+string(a.Server))
	}
	return out
}

func TestAServerIsStartedInTheCheapestCloud(t *testing.T) {
	cfg := twoClouds(t)
	servers := []Server{in("east", 1, Stopped), in("east", 2, Stopped), in("west", 1, Stopped), in("west", 2, Stopped)}
	for want, expect := range map[int][]string{
		1: {"start west-1"},
		2: {"start west-1", "start west-2"},
		// The cheap cloud has two servers, so the third is a dear one.
		3: {"start west-1", "start west-2", "start east-1"},
	} {
		if got := steps(Reconcile(cfg, servers, cfg.Limits.Count(want), t0)); !slices.Equal(got, expect) {
			t.Errorf("for %d servers the steps are %v, want %v", want, got, expect)
		}
	}
}

func TestACloudThatIsClosedIsPassedOver(t *testing.T) {
	cfg := twoClouds(t)
	closed := func(s Server) Server { s.Closed = true; return s }
	servers := []Server{in("east", 1, Stopped), closed(in("west", 1, Stopped)), closed(in("west", 2, Stopped))}
	if got, want := steps(Reconcile(cfg, servers, cfg.Limits.Count(1), t0)), []string{"start east-1"}; !slices.Equal(got, want) {
		t.Errorf("with the cheap cloud closed the steps are %v, want %v", got, want)
	}
	// With every cloud closed there is nowhere to start one. Nothing is
	// asked for, and the next look tries again.
	servers[0].Closed = true
	if got := Reconcile(cfg, servers, cfg.Limits.Count(2), t0); len(got) != 0 {
		t.Errorf("with every cloud closed the steps are %v, want none", steps(got))
	}
	// A server that runs in a closed cloud is not touched by that.
	servers = []Server{closed(in("west", 1, Ready)), in("east", 1, Stopped)}
	if got := Reconcile(cfg, servers, cfg.Limits.Count(1), t0); len(got) != 0 {
		t.Errorf("a ready server whose cloud is closed got the steps %v, want none", steps(got))
	}
}

func TestBetweenCloudsOfOnePriceTheOneThatStartsSoonerIsUsed(t *testing.T) {
	cfg := twoClouds(t)
	cfg.Clouds["west"] = Cloud{PricePerHour: 6, Startup: time.Minute}
	servers := []Server{in("east", 1, Stopped), in("west", 1, Stopped)}
	if got, want := steps(Reconcile(cfg, servers, cfg.Limits.Count(1), t0)), []string{"start west-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v: both cost $6 and west starts in a minute, east in three", got, want)
	}
}

func TestTheDearestServerIsTheFirstToGo(t *testing.T) {
	cfg := twoClouds(t)
	dear, cheap, other := in("east", 1, Ready), in("west", 1, Ready), in("west", 2, Ready)
	dear.Cached, cheap.Cached, other.Cached = 900_000, 100, 500_000 // the dear one holds the most
	if got, want := steps(Reconcile(cfg, []Server{dear, cheap, other}, cfg.Limits.Count(2), t0)), []string{"drain east-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v", got, want)
	}
	// A server still starting holds nothing and goes before any ready
	// one, whatever each costs.
	if got, want := steps(Reconcile(cfg, []Server{dear, in("west", 1, Starting)}, cfg.Limits.Count(1), t0)), []string{"stop west-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v", got, want)
	}
}

func TestNextIsTheServerAStartWouldGoTo(t *testing.T) {
	cfg := twoClouds(t)
	servers := []Server{in("east", 1, Stopped), in("west", 1, Ready), in("west", 2, Stopped)}
	if next, ok := Next(cfg, servers); !ok || next.ID != "west-2" {
		t.Errorf("next is %q (%v), want west-2", next.ID, ok)
	}
	servers[2].Closed = true
	if next, ok := Next(cfg, servers); !ok || next.ID != "east-1" {
		t.Errorf("with west closed, next is %q (%v), want east-1", next.ID, ok)
	}
	servers[0].State = Ready
	if next, ok := Next(cfg, servers); ok {
		t.Errorf("with no stopped server in an open cloud, next is %q, want none", next.ID)
	}
}

func TestAServerWithNoCloudCostsThePlainPrice(t *testing.T) {
	cfg := twoClouds(t)
	for cloud, want := range map[core.CloudName]Dollars{"east": 6, "west": 3, "": 3.36, "elsewhere": 3.36} {
		if got := cfg.Price(cloud); got != want {
			t.Errorf("a server in %q costs $%v an hour, want $%v", cloud, got, want)
		}
	}
	cfg.Clouds["free"] = Cloud{}
	if err := cfg.Check(); err == nil {
		t.Error("a cloud with a price of zero passed the check")
	}
}

// A cloud that fails is closed for the first wait, then for twice as long
// after each further failure, up to 32 times the first. One server that
// becomes ready opens it and starts the count again.
func TestACloudThatFailsIsClosedForLongerEachTime(t *testing.T) {
	var c Closures
	if c.Closed("west", t0) {
		t.Fatal("a cloud that never failed is closed")
	}
	now := t0
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 32} {
		want *= time.Minute
		c.Failed("west", now, time.Minute)
		if !c.Closed("west", now) || !c.Closed("west", now.Add(want-time.Second)) {
			t.Fatalf("after failure %d the cloud is not closed for the whole %v", i+1, want)
		}
		if c.Closed("west", now.Add(want)) {
			t.Fatalf("after failure %d the cloud is still closed after %v", i+1, want)
		}
		if got := c.Until("west"); !got.Equal(now.Add(want)) {
			t.Fatalf("after failure %d it may be tried again at %v, want %v", i+1, got, now.Add(want))
		}
		now = now.Add(want)
	}
	if c.Closed("east", t0) {
		t.Error("one cloud's failures closed another")
	}

	c.Worked("west")
	if c.Closed("west", now) || !c.Until("west").IsZero() {
		t.Error("a cloud that gave a ready server is still closed")
	}
	c.Failed("west", now, time.Minute)
	if c.Closed("west", now.Add(time.Minute)) {
		t.Error("after a server became ready, the next failure closed the cloud for more than the first wait")
	}

	c.Failed("east", now, time.Minute)
	c.Forget()
	if c.Closed("west", now) || c.Closed("east", now) {
		t.Error("clouds are still closed after everything was forgotten")
	}
}
