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
		if got := steps(Reconcile(cfg, servers, spare(cfg, want), t0)); !slices.Equal(got, expect) {
			t.Errorf("for %d servers the steps are %v, want %v", want, got, expect)
		}
	}
}

func TestACloudThatIsClosedIsPassedOver(t *testing.T) {
	cfg := twoClouds(t)
	closed := func(s Server) Server { s.Closed = true; return s }
	servers := []Server{in("east", 1, Stopped), closed(in("west", 1, Stopped)), closed(in("west", 2, Stopped))}
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 1), t0)), []string{"start east-1"}; !slices.Equal(got, want) {
		t.Errorf("with the cheap cloud closed the steps are %v, want %v", got, want)
	}
	// The open cloud has one server to give, and two are wanted. The
	// second waits for the closed cloud: the agents are served by the
	// first meanwhile.
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 2), t0)), []string{"start east-1"}; !slices.Equal(got, want) {
		t.Errorf("with the cheap cloud closed and two servers wanted the steps are %v, want %v", got, want)
	}
}

// When every cloud is closed and no server is on, one is started all the
// same, because leaving every cloud alone would serve nobody. It goes to
// the cloud that failed longest ago, so that clouds that keep failing are
// tried in turn. The case this is for: the cheap cloud has had no machine
// for hours, and the one server in the dear cloud hangs. The dear cloud
// could give another at once.
func TestWithEveryCloudClosedAndNoServerOnOneIsStartedAllTheSame(t *testing.T) {
	cfg := twoClouds(t)
	closed := func(s Server, tried time.Duration) Server {
		s.Closed, s.Tried = true, t0.Add(-tried)
		return s
	}
	servers := []Server{
		closed(in("east", 1, Stopped), time.Minute), closed(in("east", 2, Stopped), time.Minute),
		closed(in("west", 1, Stopped), time.Second), closed(in("west", 2, Stopped), time.Second),
	}
	// One server, however many are wanted: one is enough for somebody to
	// be served, and the rest wait for a cloud to open.
	for _, want := range []int{1, 3} {
		if got, expect := steps(Reconcile(cfg, servers, spare(cfg, want), t0)), []string{"start east-1"}; !slices.Equal(got, expect) {
			t.Errorf("for %d servers with every cloud closed the steps are %v, want %v", want, got, expect)
		}
	}
	if next, ok := Next(cfg, servers); !ok || next.ID != "east-1" {
		t.Errorf("the next start would go to %q (%v), want east-1", next.ID, ok)
	}
	// Both failed at the same moment: the cheaper cloud comes first.
	for i := range servers {
		servers[i].Tried = t0
	}
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 1), t0)), []string{"start west-1"}; !slices.Equal(got, want) {
		t.Errorf("with both clouds closed at the same moment the steps are %v, want %v", got, want)
	}
	// While a server is on, starting or draining and resumed, the agents
	// are served, and a second server waits for a cloud to open. A cloud
	// that is cut off would otherwise be given a server again and again.
	for _, state := range []State{Ready, Starting, Draining} {
		servers[0].State = state
		got := steps(Reconcile(cfg, servers, spare(cfg, 2), t0))
		if want := map[State][]string{Draining: {"resume east-1"}}[state]; !slices.Equal(got, want) {
			t.Errorf("with every cloud closed and one server %v, the steps for two servers are %v, want %v", state, got, want)
		}
	}
	// A dear server that runs is not replaced in a closed cloud either.
	servers = []Server{in("east", 1, Ready), closed(in("east", 2, Stopped), time.Minute), closed(in("west", 1, Stopped), time.Minute)}
	if got := Reconcile(cfg, servers, spare(cfg, 1), t0); len(got) != 0 {
		t.Errorf("with the cheap cloud closed and enough servers on, the steps are %v, want none", steps(got))
	}
}

func TestAServerThatRunsInAClosedCloudIsLeftAlone(t *testing.T) {
	cfg := twoClouds(t)
	closed := func(s Server) Server { s.Closed = true; return s }
	servers := []Server{closed(in("west", 1, Ready)), in("east", 1, Stopped)}
	if got := Reconcile(cfg, servers, spare(cfg, 1), t0); len(got) != 0 {
		t.Errorf("a ready server whose cloud is closed got the steps %v, want none", steps(got))
	}
}

func TestBetweenCloudsOfOnePriceTheOneThatStartsSoonerIsUsed(t *testing.T) {
	cfg := twoClouds(t)
	cfg.Clouds["west"] = Cloud{PricePerHour: 6, Startup: time.Minute}
	servers := []Server{in("east", 1, Stopped), in("west", 1, Stopped)}
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 1), t0)), []string{"start west-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v: both cost $6 and west starts in a minute, east in three", got, want)
	}
}

func TestTheDearestServerIsTheFirstToGo(t *testing.T) {
	cfg := twoClouds(t)
	dear, cheap, other := in("east", 1, Ready), in("west", 1, Ready), in("west", 2, Ready)
	dear.Cached, cheap.Cached, other.Cached = 900_000, 100, 500_000 // the dear one holds the most
	if got, want := steps(Reconcile(cfg, []Server{dear, cheap, other}, spare(cfg, 2), t0)), []string{"drain east-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v", got, want)
	}
	// A server still starting holds nothing and goes before a ready one
	// that costs less or the same.
	for _, starting := range []Server{in("east", 1, Starting), in("west", 2, Starting)} {
		if got, want := steps(Reconcile(cfg, []Server{cheap, starting}, spare(cfg, 1), t0)), []string{"stop " + string(starting.ID)}; !slices.Equal(got, want) {
			t.Errorf("the steps are %v, want %v", got, want)
		}
	}
}

// ---- moving back to the cheaper cloud ----

// A server runs in the dear cloud, because the cheap one had no machine
// when it was started. Now the cheap one can be tried again. A server is
// started there to replace the dear one, though the number of servers is
// already right.
func TestAServerInTheDearCloudIsReplacedByOneInTheCheapCloud(t *testing.T) {
	cfg := twoClouds(t)
	servers := []Server{in("east", 1, Ready), in("east", 2, Stopped), in("west", 1, Stopped), in("west", 2, Stopped)}
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 1), t0)), []string{"start west-1"}; !slices.Equal(got, want) {
		t.Errorf("the steps are %v, want %v", got, want)
	}
}

// While the replacement starts, the dear server is kept and so is the
// replacement, though that is one server more than wanted. Once the
// replacement is ready, the dear one is drained.
func TestTheDearServerIsKeptUntilItsReplacementIsReady(t *testing.T) {
	cfg := twoClouds(t)
	dear := in("east", 1, Ready)
	dear.Cached = 900_000
	if got := steps(Reconcile(cfg, []Server{dear, in("west", 1, Starting), in("west", 2, Stopped)}, spare(cfg, 1), t0)); len(got) != 0 {
		t.Errorf("while the replacement starts the steps are %v, want none", got)
	}
	if got, want := steps(Reconcile(cfg, []Server{dear, in("west", 1, Ready), in("west", 2, Stopped)}, spare(cfg, 1), t0)), []string{"drain east-1"}; !slices.Equal(got, want) {
		t.Errorf("once the replacement is ready the steps are %v, want %v", got, want)
	}
}

// No replacement is started when it could not help or is not safe.
func TestNoReplacementIsStarted(t *testing.T) {
	cfg := twoClouds(t)
	closed := func(s Server) Server { s.Closed = true; return s }
	same := twoClouds(t)
	same.Clouds["east"] = same.Clouds["west"]
	two := testConfig(t, 0, 2)
	two.Clouds = cfg.Clouds
	for name, c := range map[string]struct {
		cfg     Config
		servers []Server
		want    int
		expect  []string
	}{
		"the cheap cloud is closed": {
			cfg, []Server{in("east", 1, Ready), closed(in("west", 1, Stopped))}, 1, nil},
		"the server runs in the cheap cloud already": {
			cfg, []Server{in("west", 1, Ready), in("east", 1, Stopped), in("west", 2, Stopped)}, 1, nil},
		"both clouds cost the same": {
			same, []Server{in("east", 1, Ready), in("west", 1, Stopped)}, 1, nil},
		"every server allowed is running": {
			two, []Server{in("east", 1, Ready), in("east", 2, Ready), in("west", 1, Stopped)}, 2, nil},
		"a server is draining": {
			cfg, []Server{in("east", 1, Ready), in("east", 2, Draining), in("west", 1, Stopped)}, 1, []string{"stop east-2"}},
		"a server is already starting": {
			cfg, []Server{in("east", 1, Ready), in("east", 2, Starting), in("west", 1, Stopped)}, 2, nil},
		"more servers are wanted, so the start is an ordinary one": {
			cfg, []Server{in("east", 1, Ready), in("west", 1, Stopped), in("west", 2, Stopped)}, 2, []string{"start west-1"}},
		"fewer servers are wanted": {
			cfg, []Server{in("east", 1, Ready), in("west", 1, Ready), in("west", 2, Stopped)}, 1, []string{"drain east-1"}},
	} {
		if got := steps(Reconcile(c.cfg, c.servers, spare(c.cfg, c.want), t0)); !slices.Equal(got, c.expect) {
			t.Errorf("%s: the steps are %v, want %v", name, got, c.expect)
		}
	}
}

// Nobody needs a server any more while a replacement is on its way. The
// dear server is drained, and the replacement, which now replaces nothing,
// is stopped at the next look.
func TestAReplacementNobodyNeedsIsStopped(t *testing.T) {
	cfg := twoClouds(t)
	servers := []Server{in("east", 1, Ready), in("west", 1, Starting)}
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 0), t0)), []string{"drain east-1"}; !slices.Equal(got, want) {
		t.Fatalf("the steps are %v, want %v", got, want)
	}
	servers[0].State = Draining
	if got, want := steps(Reconcile(cfg, servers, spare(cfg, 0), t0)), []string{"stop east-1", "stop west-1"}; !slices.Equal(got, want) {
		t.Errorf("at the next look the steps are %v, want %v", got, want)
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
	// With no stopped server in an open cloud, the next start goes to the
	// closed one.
	servers[0].State = Ready
	if next, ok := Next(cfg, servers); !ok || next.ID != "west-2" {
		t.Errorf("with no stopped server in an open cloud, next is %q (%v), want west-2", next.ID, ok)
	}
	servers[2].State = Ready
	if next, ok := Next(cfg, servers); ok {
		t.Errorf("with no server stopped, next is %q, want none", next.ID)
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

// A cloud that fails while it is still closed was tried only for want of
// another, which can be at every look. Such a failure does not close it for
// longer, or ten seconds of them would leave the cloud alone for half an
// hour after it has machines again. It is still noted as the latest try, so
// that closed clouds are tried in turn.
func TestAFailureWhileClosedDoesNotCloseTheCloudForLonger(t *testing.T) {
	var c Closures
	c.Failed("west", t0, time.Minute)
	for i := 1; i <= 10; i++ {
		c.Failed("west", t0.Add(time.Duration(i)*time.Second), time.Minute)
	}
	if got, want := c.Until("west"), t0.Add(time.Minute); !got.Equal(want) {
		t.Errorf("after ten more failures while closed it may be tried again at %v, want %v as after the first", got, want)
	}
	if got, want := c.Tried("west"), t0.Add(10*time.Second); !got.Equal(want) {
		t.Errorf("it was last tried at %v, want %v", got, want)
	}
	// Once the wait is over the next failure counts, and doubles it.
	c.Failed("west", t0.Add(time.Minute), time.Minute)
	if got, want := c.Until("west"), t0.Add(3*time.Minute); !got.Equal(want) {
		t.Errorf("after a failure at the end of the wait it may be tried again at %v, want %v", got, want)
	}
	if !c.Tried("east").IsZero() {
		t.Error("a cloud that never failed has a time it was last tried")
	}
}

// spare is a decision for that many servers, made by an autoscaler that has
// watched for long enough to take a server too many away again at once.
func spare(cfg Config, want int) Decision {
	return Decision{Want: cfg.Limits.Count(want), Spare: true}
}

// A replacement is one server more than the load needs, and it is Decide
// that takes the dear server away once the replacement is ready. Decide
// removes nothing until it has watched a whole quiet period. So until the
// decision says that a server more would be taken away again, no
// replacement is started.
func TestNoReplacementIsStartedUntilOneServerMoreWouldBeTakenAwayAgain(t *testing.T) {
	cfg := twoClouds(t)
	servers := []Server{in("east", 1, Ready), in("west", 1, Stopped), in("west", 2, Stopped)}
	if got := steps(Reconcile(cfg, servers, Decision{Want: cfg.Limits.Count(1)}, t0)); len(got) != 0 {
		t.Errorf("the steps are %v, want none: the decision does not say that a server more is one too many", got)
	}
}

// The decision says that one server more would be one too many only once
// a whole quiet period has been watched in which the rule never asked for
// more servers than are on.
func TestTheDecisionSaysWhenOneServerMoreWouldBeOneTooMany(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	servers := fleet(Ready)
	last := func(ds []Decision) Decision { return ds[len(ds)-1] }

	ds, mem := watch(cfg, servers, Memory{}, t0, cfg.Quiet-5*time.Second, always(1))
	if last(ds).Spare {
		t.Error("five seconds short of a quiet period the decision says a server more is one too many")
	}
	ds, mem = watch(cfg, servers, mem, t0.Add(cfg.Quiet), 0, always(1))
	if !last(ds).Spare {
		t.Error("after a whole quiet period with one server on and one needed the decision does not say a server more is one too many")
	}

	// The rule asks for two, once. For a quiet period after that a second
	// server would be kept, not taken away.
	asked := t0.Add(cfg.Quiet + 5*time.Second)
	_, mem = watch(cfg, servers, mem, asked, 0, always(2))
	ds, mem = watch(cfg, servers, mem, asked.Add(5*time.Second), cfg.Quiet-10*time.Second, always(1))
	if last(ds).Spare {
		t.Error("the rule asked for two servers less than a quiet period ago, and the decision says a second would be one too many")
	}
	ds, mem = watch(cfg, servers, mem, asked.Add(cfg.Quiet), 0, always(1))
	if !last(ds).Spare {
		t.Error("a whole quiet period after the rule last asked for two, the decision does not say a second server is one too many")
	}

	// A look that could not see forgets what was watched.
	blind := asked.Add(cfg.Quiet + 5*time.Second)
	_, mem = Decide(cfg, Fixed(1), Observation{At: blind, Servers: servers, Stale: true}, mem)
	if ds, _ = watch(cfg, servers, mem, blind.Add(5*time.Second), time.Minute, always(1)); last(ds).Spare {
		t.Error("a minute after a look that could not see, the decision says a server more is one too many")
	}
}

// Decide and Reconcile together, as the autoscaler runs them, with a load
// that needs one server from start to end. That server is in the dear
// cloud and the cheap one has machines again. One server is started in the
// cheap cloud, the dear one goes when it is ready, and at no time are more
// than two on. This holds for an autoscaler that has been watching for a
// while and for one that has just started: the second used to start a
// replacement for the replacement, and then another.
func TestMovingBackStartsOneServerAndNoMore(t *testing.T) {
	for name, watched := range map[string]time.Duration{"it has watched for ten minutes": 10 * time.Minute, "it has just started": 0} {
		t.Run(name, func(t *testing.T) {
			cfg := twoClouds(t)
			servers := []Server{in("east", 1, Ready), in("east", 2, Stopped), in("west", 1, Stopped), in("west", 2, Stopped)}
			_, mem := watch(cfg, servers, Memory{}, t0.Add(-watched), watched-5*time.Second, always(1))

			var started []string
			most := 0
			for at := t0; at.Before(t0.Add(15 * time.Minute)); at = at.Add(5 * time.Second) {
				on := 0
				for i, s := range servers {
					if s.State == Starting && at.Sub(s.Since) >= time.Minute { // a start takes a minute
						servers[i].State, servers[i].Since = Ready, at
					}
					if servers[i].State != Stopped {
						on++
					}
				}
				most = max(most, on)
				var d Decision
				d, mem = Decide(cfg, Fixed(1), Observation{At: at, Servers: servers}, mem)
				for _, a := range Reconcile(cfg, servers, d, at) {
					i := slices.IndexFunc(servers, func(s Server) bool { return s.ID == a.Server })
					servers[i].State, servers[i].Since = a.Step.To(), at
					if a.Step == Start {
						started = append(started, string(a.Server))
					}
				}
			}
			if !slices.Equal(started, []string{"west-1"}) {
				t.Errorf("the servers started were %v, want only west-1", started)
			}
			if most > 2 {
				t.Errorf("%d servers were on at once, want two at most: the dear one and its replacement", most)
			}
			for _, s := range servers {
				if want := map[bool]State{true: Ready, false: Stopped}[s.ID == "west-1"]; s.State != want {
					t.Errorf("at the end %s is %v, want %v", s.ID, s.State, want)
				}
			}
		})
	}
}
