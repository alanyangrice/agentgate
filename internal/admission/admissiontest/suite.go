// Package admissiontest is the shared test suite every admission.Admitter
// must pass. It tests only what a caller can observe through the interface,
// so the in-memory line and the Redis line are held to the same behaviour.
//
// To use it from an implementation's tests:
//
//	func TestConformance(t *testing.T) {
//		admissiontest.Run(t, func(t *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
//			return mypkg.New(...)
//		})
//	}
package admissiontest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
)

// Factory builds a fresh, empty Admitter over the given servers. The suite
// closes it when the test ends.
type Factory func(t *testing.T, servers []core.Server, policy admission.Policy) admission.Admitter

// Run runs the whole suite against the implementation built by newAdmitter.
func Run(t *testing.T, newAdmitter Factory) {
	build := func(t *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		t.Helper()
		a := newAdmitter(t, servers, p)
		t.Cleanup(func() { _ = a.Close() })
		return a
	}
	one := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	two := []core.Server{
		{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000},
		{ID: "b", URL: "http://b", Slots: 1, CacheTokens: 1000},
	}
	policy := admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1}

	t.Run("grants a slot on a known server", func(t *testing.T) {
		a := build(t, one, policy)
		l := admit(t, a, req("r1", 50))
		if l.Server().ID != "a" || l.Server().URL != "http://a" {
			t.Fatalf("lease is on %+v, want server a", l.Server())
		}
		if l.ID() == "" {
			t.Fatal("lease has no ID")
		}
		want(t, a, 0, usage{"a", 1, 150})
		l.Release(admission.Result{Outcome: admission.Completed})
		want(t, a, 0, usage{"a", 0, 0})
	})

	t.Run("a full server makes the next request wait until a release", func(t *testing.T) {
		a := build(t, one, policy)
		l1 := admit(t, a, req("r1", 10))
		admit(t, a, req("r2", 10))
		pending := admitAsync(a, req("r3", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		l1.Release(admission.Result{})
		if got := <-pending; got.err != nil {
			t.Fatalf("waiting request: %v", got.err)
		}
		want(t, a, 0, usage{"a", 2, 220})
	})

	t.Run("tokens, not only slots, limit admission", func(t *testing.T) {
		a := build(t, one, policy) // 900 tokens may be reserved
		l1 := admit(t, a, req("r1", 500))
		pending := admitAsync(a, req("r2", 400)) // 600 + 500 > 900
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		l1.Release(admission.Result{})
		if got := <-pending; got.err != nil {
			t.Fatalf("waiting request: %v", got.err)
		}
	})

	t.Run("the client's own reply cap bounds the reservation", func(t *testing.T) {
		a := build(t, one, policy)
		r := req("r1", 50)
		r.MaxOutputTokens = 20
		admit(t, a, r)
		want(t, a, 0, usage{"a", 1, 70})
	})

	t.Run("a reply that outgrows the guess raises the reservation", func(t *testing.T) {
		a := build(t, one, policy)
		l := admit(t, a, req("r1", 50))
		l.Grow(40) // still inside the 100-token guess
		want(t, a, 0, usage{"a", 1, 150})
		l.Grow(300)
		want(t, a, 0, usage{"a", 1, 350})
		l.Release(admission.Result{})
		want(t, a, 0, usage{"a", 0, 0})
	})

	t.Run("a reply may grow past the server's limit, and new requests then wait", func(t *testing.T) {
		a := build(t, one, policy) // 900 tokens may be reserved
		l := admit(t, a, req("r1", 50))
		l.Grow(2000)
		want(t, a, 0, usage{"a", 1, 2050})
		pending := admitAsync(a, req("r2", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		l.Release(admission.Result{})
		if got := <-pending; got.err != nil {
			t.Fatalf("waiting request: %v", got.err)
		}
		want(t, a, 0, usage{"a", 1, 110})
	})

	t.Run("releasing twice frees the slot once", func(t *testing.T) {
		a := build(t, one, policy)
		l1 := admit(t, a, req("r1", 10))
		admit(t, a, req("r2", 10))
		l1.Release(admission.Result{})
		l1.Release(admission.Result{})
		l1.Grow(500) // after release: ignored
		want(t, a, 0, usage{"a", 1, 110})
	})

	t.Run("a canceled waiter leaves the line and holds nothing", func(t *testing.T) {
		a := build(t, two[:1], policy)
		l1 := admit(t, a, req("r1", 10))
		ctx, cancel := context.WithCancel(context.Background())
		pending := admitAsyncCtx(ctx, a, req("r2", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		cancel()
		if got := <-pending; !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v, want context.Canceled", got.err)
		}
		want(t, a, 0, usage{"a", 1, 110})
		l1.Release(admission.Result{})
		want(t, a, 0, usage{"a", 0, 0})
	})

	t.Run("a request no server can ever hold is refused at once", func(t *testing.T) {
		a := build(t, one, policy)
		_, err := a.Admit(context.Background(), req("r1", 5000))
		if !errors.Is(err, admission.ErrTooLarge) {
			t.Fatalf("got %v, want ErrTooLarge", err)
		}
		want(t, a, 0, usage{"a", 0, 0})
	})

	t.Run("no servers is an error, not an endless wait", func(t *testing.T) {
		a := build(t, nil, policy)
		_, err := a.Admit(context.Background(), req("r1", 10))
		if !errors.Is(err, admission.ErrNoServers) {
			t.Fatalf("got %v, want ErrNoServers", err)
		}
	})

	t.Run("a server that just failed the request is avoided", func(t *testing.T) {
		a := build(t, two, policy)
		for range 5 {
			r := req("r1", 10)
			r.Attempt, r.Avoid = 2, []string{"a"}
			l := admit(t, a, r)
			if l.Server().ID != "b" {
				t.Fatalf("placed on %q, want b", l.Server().ID)
			}
			l.Release(admission.Result{})
		}
	})

	t.Run("avoiding every server still gets a slot", func(t *testing.T) {
		a := build(t, two, policy)
		r := req("r1", 10)
		r.Avoid = []string{"a", "b"}
		admit(t, a, r)
	})

	// The ordering promises. Each of these uses a server with one slot, so
	// requests are served one at a time and the order can be read off.
	interactive := core.Source{Name: "laptop", Priority: core.Interactive}
	swarm := core.Source{Name: "swarm", Priority: core.Background}
	batch := core.Source{Name: "batch", Priority: core.Background}
	oneSlot := two[:1]

	t.Run("an interactive request goes ahead of background requests that arrived first", func(t *testing.T) {
		a := build(t, oneSlot, policy)
		got := served(t, a, admit(t, a, req("r0", 10)),
			from(swarm, "bg1", 10), from(swarm, "bg2", 10), from(interactive, "person", 10))
		wantOrder(t, got, "person", "bg1", "bg2")
	})

	t.Run("sources take turns, however many requests each has waiting", func(t *testing.T) {
		a := build(t, oneSlot, policy)
		got := served(t, a, admit(t, a, req("r0", 10)),
			from(swarm, "s1", 10), from(swarm, "s2", 10), from(swarm, "s3", 10), from(batch, "b1", 10))
		wantOrder(t, got, "s1", "b1", "s2", "s3")
	})

	t.Run("a background request that has waited long enough is ordered like an interactive one", func(t *testing.T) {
		p := policy
		p.PromoteAfter = time.Minute
		a := build(t, oneSlot, p)
		old := from(swarm, "old", 10)
		old.Enqueued = time.Now().Add(-2 * time.Minute)
		got := served(t, a, admit(t, a, req("r0", 10)),
			from(swarm, "fresh", 10), from(interactive, "person", 10), old)
		wantOrder(t, got, "old", "person", "fresh")
	})

	t.Run("a small request gets a head start over larger ones from its own source", func(t *testing.T) {
		p := policy
		p.SmallTokens, p.SmallHeadStart = 50, time.Minute
		a := build(t, oneSlot, p)
		longAgo := from(swarm, "large-long-ago", 400)
		longAgo.Enqueued = time.Now().Add(-2 * time.Minute)
		got := served(t, a, admit(t, a, req("r0", 10)),
			from(swarm, "large", 400), from(swarm, "small", 10), longAgo)
		wantOrder(t, got, "large-long-ago", "small", "large")
	})

	t.Run("one slot is kept free for interactive sources", func(t *testing.T) {
		p := policy
		p.InteractiveSlots = 1
		a := build(t, one, p) // two slots
		bg1 := admit(t, a, from(swarm, "bg1", 10))
		bg2 := admitAsync(a, from(swarm, "bg2", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		person := admit(t, a, from(interactive, "person", 10)) // takes the slot bg2 may not have
		bg1.Release(admission.Result{})
		want(t, a, 1, usage{"a", 1, 110}) // one slot is free again, and it is still not for bg2
		person.Release(admission.Result{})
		if got := <-bg2; got.err != nil {
			t.Fatalf("background request: %v", got.err)
		}
		want(t, a, 0, usage{"a", 1, 110})
	})

	t.Run("keeping a slot free never shuts background work out of a one-slot cluster", func(t *testing.T) {
		p := policy
		p.InteractiveSlots = 1
		a := build(t, oneSlot, p)
		admit(t, a, from(swarm, "bg1", 10))
	})

	t.Run("an interactive request goes around a background request stuck at the head", func(t *testing.T) {
		p := policy
		p.PromoteAfter = time.Minute
		a := build(t, one, p)       // two slots, 900 tokens may be reserved
		admit(t, a, req("r0", 400)) // 500 reserved, so 400 are left
		stuck := from(swarm, "stuck", 700)
		stuck.Enqueued = time.Now().Add(-2 * time.Minute) // promoted, and the oldest: it is the head
		admitAsync(a, stuck)
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		admit(t, a, from(interactive, "person", 10))
		want(t, a, 1, usage{"a", 2, 610})
	})

	t.Run("random load never overfills a server and ends empty", func(t *testing.T) {
		servers := []core.Server{
			{ID: "a", URL: "http://a", Slots: 3, CacheTokens: 2000},
			{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 1000},
		}
		a := build(t, servers, policy)

		stop := make(chan struct{})
		watched := make(chan error, 1)
		go func() { // the watcher checks the invariant while the load runs
			for {
				select {
				case <-stop:
					watched <- nil
					return
				default:
				}
				s, err := a.Snapshot(context.Background())
				if err != nil {
					watched <- err
					return
				}
				for _, u := range s.Servers {
					if u.SlotsInUse > u.Slots || u.SlotsInUse < 0 || u.TokensReserved > u.CacheTokens*9/10 || u.TokensReserved < 0 {
						watched <- fmt.Errorf("server over its limits: %+v", u)
						return
					}
				}
			}
		}()

		var wg sync.WaitGroup
		for g := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(uint64(g), 7))
				for range 50 {
					ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rng.IntN(3000))*time.Microsecond)
					l, err := a.Admit(ctx, req("load", 1+rng.IntN(600)))
					cancel()
					if err != nil {
						continue // gave up waiting: must hold nothing
					}
					time.Sleep(time.Duration(rng.IntN(300)) * time.Microsecond)
					l.Release(admission.Result{})
					if rng.IntN(4) == 0 {
						l.Release(admission.Result{}) // a second release must be harmless
					}
				}
			}()
		}
		wg.Wait()
		close(stop)
		if err := <-watched; err != nil {
			t.Fatal(err)
		}
		want(t, a, 0, usage{"a", 0, 0}, usage{"b", 0, 0})
	})
}

type usage struct {
	id     string
	slots  int
	tokens int
}

func req(id string, promptTokens int) admission.Request {
	return admission.Request{
		ID:           id,
		Attempt:      1,
		Source:       core.Source{Name: "test", Priority: core.Interactive},
		Model:        "m",
		PromptTokens: promptTokens,
		Enqueued:     time.Now(),
	}
}

// from is a request of promptTokens from the given source.
func from(source core.Source, id string, promptTokens int) admission.Request {
	r := req(id, promptTokens)
	r.Source = source
	return r
}

// served reports the order in which the line serves reqs. The caller holds
// the line's only slot as blocker, so every request has to wait. Each one
// joins the line before the next is sent, then the slot is freed and
// passed from one request to the next.
func served(t *testing.T, a admission.Admitter, blocker admission.Lease, reqs ...admission.Request) []string {
	t.Helper()
	type result struct {
		id string
		admitted
	}
	results := make(chan result, len(reqs))
	for i, r := range reqs {
		pending := admitAsync(a, r)
		go func() { results <- result{r.ID, <-pending} }()
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == i+1 })
	}
	blocker.Release(admission.Result{})
	var order []string
	for range reqs {
		got := <-results
		if got.err != nil {
			t.Fatalf("Admit(%s): %v", got.id, got.err)
		}
		order = append(order, got.id)
		got.lease.Release(admission.Result{})
	}
	return order
}

func wantOrder(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("served in the order %v, want %v", got, want)
	}
}

func admit(t *testing.T, a admission.Admitter, r admission.Request) admission.Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l, err := a.Admit(ctx, r)
	if err != nil {
		t.Fatalf("Admit(%s): %v", r.ID, err)
	}
	return l
}

type admitted struct {
	lease admission.Lease
	err   error
}

func admitAsync(a admission.Admitter, r admission.Request) <-chan admitted {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	ch := admitAsyncCtx(ctx, a, r)
	out := make(chan admitted, 1)
	go func() { defer cancel(); out <- <-ch }()
	return out
}

func admitAsyncCtx(ctx context.Context, a admission.Admitter, r admission.Request) <-chan admitted {
	ch := make(chan admitted, 1)
	go func() {
		l, err := a.Admit(ctx, r)
		ch <- admitted{l, err}
	}()
	return ch
}

// want checks the line's state once it has settled.
func want(t *testing.T, a admission.Admitter, waiting int, servers ...usage) {
	t.Helper()
	ok := func(s admission.Snapshot) bool {
		if s.Waiting != waiting {
			return false
		}
		for _, w := range servers {
			found := false
			for _, u := range s.Servers {
				if u.ID == w.id {
					found = u.SlotsInUse == w.slots && u.TokensReserved == w.tokens
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	waitFor(t, a, ok)
}

// waitFor polls the snapshot until ok holds. An implementation backed by a
// store may take a moment to show a change.
func waitFor(t *testing.T, a admission.Admitter, ok func(admission.Snapshot) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if ok(s) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("line never reached the expected state; last snapshot: %+v", s)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
