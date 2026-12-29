package autoscale_test

import (
	"reflect"
	"testing"
	"time"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/core"
)

func TestReconcile(t *testing.T) {
	// holding sets what each server holds and runs, in order.
	holding := func(servers []Server, cached []Tokens, busy []int) []Server {
		for i := range servers {
			if i < len(cached) {
				servers[i].Cached = cached[i]
			}
			if i < len(busy) {
				servers[i].Busy = busy[i]
			}
		}
		return servers
	}
	late := t0.Add(time.Hour)

	for _, tc := range []struct {
		name    string
		servers []Server
		want    int
		now     time.Time
		steps   []Action
	}{
		{
			name:    "nothing to do when the number is right",
			servers: fleet(Ready, Starting),
			want:    2,
		},
		{
			name:    "a stopped server is started",
			servers: fleet(Ready),
			want:    2,
			steps:   []Action{{Start, "gpu-2"}},
		},
		{
			name:    "two are started at once when two are missing",
			servers: fleet(),
			want:    2,
			steps:   []Action{{Start, "gpu-1"}, {Start, "gpu-2"}},
		},
		{
			name:    "a draining server is resumed before a stopped one is started",
			servers: holding(fleet(Ready, Stopped, Draining), nil, []int{0, 0, 2}),
			want:    2,
			steps:   []Action{{Resume, "gpu-3"}},
		},
		{
			name:    "of two draining servers, the one that holds more is resumed",
			servers: holding(fleet(Ready, Draining, Draining), []Tokens{0, 100, 900}, []int{0, 1, 1}),
			want:    2,
			steps:   []Action{{Resume, "gpu-3"}},
		},
		{
			name:    "a server still starting goes before one that is ready",
			servers: fleet(Ready, Starting),
			want:    1,
			steps:   []Action{{Stop, "gpu-2"}},
		},
		{
			name:    "the ready server that holds the least is drained",
			servers: holding(fleet(Ready, Ready, Ready), []Tokens{900, 100, 500}, nil),
			want:    2,
			steps:   []Action{{Drain, "gpu-2"}},
		},
		{
			name:    "of two that hold the same, the less busy is drained",
			servers: holding(fleet(Ready, Ready), []Tokens{500, 500}, []int{1, 4}),
			want:    1,
			steps:   []Action{{Drain, "gpu-1"}},
		},
		{
			name:    "a ready server with replies running is drained, never stopped",
			servers: holding(fleet(Ready), nil, []int{5}),
			want:    0,
			steps:   []Action{{Drain, "gpu-1"}},
		},
		{
			name:    "a draining server with a reply running is left alone",
			servers: holding(fleet(Ready, Draining), nil, []int{0, 1}),
			want:    1,
			now:     t0.Add(4 * time.Minute),
		},
		{
			name:    "a draining server is stopped once its last reply has ended",
			servers: fleet(Ready, Draining),
			want:    1,
			steps:   []Action{{Stop, "gpu-2"}},
		},
		{
			name:    "a draining server is stopped at the deadline even with a reply running",
			servers: holding(fleet(Ready, Draining), nil, []int{0, 1}),
			want:    1,
			now:     t0.Add(5 * time.Minute),
			steps:   []Action{{Stop, "gpu-2"}},
		},
		{
			name:    "wanting none stops and drains everything",
			servers: holding(fleet(Ready, Starting, Draining), nil, []int{1, 0, 0}),
			want:    0,
			now:     late,
			steps:   []Action{{Stop, "gpu-3"}, {Stop, "gpu-2"}, {Drain, "gpu-1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, 0, 3)
			now := tc.now
			if now.IsZero() {
				now = t0
			}
			got := Reconcile(cfg, tc.servers, Decision{Want: cfg.Limits.Count(tc.want)}, now)
			if !reflect.DeepEqual(got, tc.steps) {
				t.Errorf("steps = %v, want %v", got, tc.steps)
			}
			// Asking again gives the same answer, so a lost step is
			// simply asked for again.
			if again := Reconcile(cfg, tc.servers, Decision{Want: cfg.Limits.Count(tc.want)}, now); !reflect.DeepEqual(again, got) {
				t.Errorf("asked again: steps = %v, want the same %v", again, got)
			}
		})
	}
}

// From every mix of three servers and every number wanted, the steps are
// all moves a server's life allows, and once they are taken and the
// draining servers have emptied, nothing is left to do and the number
// wanted is the number running.
func TestReconcileAlwaysArrives(t *testing.T) {
	cfg := testConfig(t, 0, 3)
	for a := range allStates {
		for b := range allStates {
			for c := range allStates {
				for want := 0; want <= 3; want++ {
					servers := fleet(allStates[a], allStates[b], allStates[c])
					for i := range servers {
						servers[i].Busy = 1
					}
					if servers[0].State == Draining {
						servers[0].Busy = 0 // one that has already emptied
					}
					for round := 0; ; round++ {
						steps := Reconcile(cfg, servers, Decision{Want: cfg.Limits.Count(want)}, t0)
						if len(steps) == 0 && round > 0 {
							break
						}
						if round == 5 {
							t.Fatalf("%v wanting %d: still not settled after 5 rounds", servers, want)
						}
						seen := map[core.ServerID]bool{}
						for _, step := range steps {
							if seen[step.Server] {
								t.Fatalf("%v wanting %d: two steps for %s in one round", servers, want, step.Server)
							}
							seen[step.Server] = true
							for i := range servers {
								if servers[i].ID != step.Server {
									continue
								}
								if !servers[i].State.CanBecome(step.Step.To()) {
									t.Fatalf("%v wanting %d: %v on a %v server", servers, want, step.Step, servers[i].State)
								}
								servers[i].State = step.Step.To()
							}
						}
						// Replies on a server that gets nothing new end.
						for i := range servers {
							if servers[i].State != Ready {
								servers[i].Busy = 0
							}
						}
					}
					running := 0
					for _, s := range servers {
						if s.State.Wanted() {
							running++
						}
						if s.State == Draining {
							t.Fatalf("wanting %d: %s was left draining", want, s.ID)
						}
					}
					if running != want {
						t.Errorf("%v, %v, %v wanting %d: ended with %d", allStates[a], allStates[b], allStates[c], want, running)
					}
				}
			}
		}
	}
}
