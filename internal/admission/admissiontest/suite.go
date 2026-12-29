// Package admissiontest is the shared test suite every admission.Admitter
// must pass. It tests only what a caller can observe through the interface,
// so the in-memory line and the Redis line are held to the same behaviour.
//
// To use it from an implementation's tests:
//
//	func TestConformance(t *testing.T) {
//		admissiontest.Run(t, func(t *testing.T, servers registry.Registry, p admission.Policy) admission.Admitter {
//			return mypkg.New(servers, ...)
//		})
//	}
package admissiontest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// Factory builds a fresh, empty Admitter over the servers the registry
// lists. The list can change while requests wait, as it does when an
// autoscaler stops a server, so the Admitter must read it from the
// registry and not copy it. The suite closes the Admitter when the test ends.
type Factory func(t *testing.T, servers registry.Registry, policy admission.Policy) admission.Admitter

// Run runs the whole suite against the implementation built by newAdmitter.
func Run(t *testing.T, newAdmitter Factory) {
	buildOn := func(t *testing.T, servers registry.Registry, p admission.Policy) admission.Admitter {
		t.Helper()
		a := newAdmitter(t, servers, p)
		t.Cleanup(func() { _ = a.Close() })
		return a
	}
	build := func(t *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		t.Helper()
		return buildOn(t, registry.Static(servers), p)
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

	t.Run("with a wait for a server allowed, a request stays in line that long and is then refused", func(t *testing.T) {
		p := policy
		p.WaitForServer = 400 * time.Millisecond
		a := build(t, nil, p)
		// The deadline is only so that a line which never refuses fails
		// this test, and does not hang it.
		ctx, cancel := context.WithTimeout(context.Background(), 10*p.WaitForServer)
		defer cancel()
		start := time.Now()
		pending := admitAsyncCtx(ctx, a, req("r1", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		got := <-pending
		if !errors.Is(got.err, admission.ErrNoServers) {
			t.Fatalf("got %v, want ErrNoServers", got.err)
		}
		if waited := time.Since(start); waited < p.WaitForServer || waited > 5*p.WaitForServer {
			t.Fatalf("refused after %v, want about %v", waited, p.WaitForServer)
		}
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 0 })
	})

	// The servers can change while requests wait: an autoscaler stops
	// one, or one dies. A request with no server left to wait for is in
	// the same place as one that arrived with none listed.
	large := core.Server{ID: "large", URL: "http://large", Slots: 1, CacheTokens: 10_000}
	small := core.Server{ID: "small", URL: "http://small", Slots: 1, CacheTokens: 1_000}

	t.Run("a request in line when the last server leaves is refused after the wait, and not while the server is listed", func(t *testing.T) {
		p := policy
		p.WaitForServer = 400 * time.Millisecond
		list := &listing{}
		list.set(two[0])
		a := buildOn(t, list, p)
		running := admit(t, a, req("running", 10))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		second := admitAsyncCtx(ctx, a, req("second", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		// It waits longer than the limit with a server listed all along.
		// That alone refuses nothing.
		unanswered(t, "while the server is listed", second, 600*time.Millisecond)

		// The time is taken before the list changes, so that the line's
		// own count of the wait can only start later than this one.
		gone := time.Now()
		list.set()
		refused(t, "after the last server left", second, gone, p.WaitForServer)
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 0 })
		running.Release(admission.Result{Outcome: admission.ServerFailed})
	})

	t.Run("a request whose only server large enough has left holds nobody back, and is served when the server returns", func(t *testing.T) {
		list := &listing{}
		list.set(large, small)
		a := buildOn(t, list, policy)
		running := admit(t, a, req("running", 5_000))
		if running.Server().ID != large.ID {
			t.Fatalf("the first large request is on %s, want the large server", running.Server().ID)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stranded := admitAsyncCtx(ctx, a, req("stranded", 5_000))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })

		// Nothing that happens on the small server makes room for the
		// request at the head, so it must not keep that server idle.
		list.set(small)
		behind := admitAsync(a, req("behind", 50))
		select {
		case got := <-behind:
			if got.err != nil || got.lease.Server().ID != small.ID {
				t.Fatalf("the small request behind the stranded one: lease %v, error %v; want it on the small server", got.lease, got.err)
			}
			got.lease.Release(admission.Result{Outcome: admission.Completed})
		case <-time.After(2 * time.Second):
			t.Fatal("the small request behind the stranded one is still waiting after 2 s, with the small server free")
		}
		// No wait for a server is set, so the stranded request stays in
		// line, as a request does when no server is listed at all.
		unanswered(t, "the stranded request", stranded, 600*time.Millisecond)

		list.set(large, small)
		running.Release(admission.Result{Outcome: admission.Completed})
		select {
		case got := <-stranded:
			if got.err != nil || got.lease.Server().ID != large.ID {
				t.Fatalf("the stranded request, once its server is back and free: lease %v, error %v; want it on the large server", got.lease, got.err)
			}
			got.lease.Release(admission.Result{Outcome: admission.Completed})
		case <-time.After(3 * time.Second):
			t.Fatal("the stranded request is still waiting 3 s after its server came back and was free")
		}
	})

	t.Run("a request whose only server large enough has left is refused after the wait", func(t *testing.T) {
		p := policy
		p.WaitForServer = 400 * time.Millisecond
		list := &listing{}
		list.set(large, small)
		a := buildOn(t, list, p)
		running := admit(t, a, req("running", 5_000))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stranded := admitAsyncCtx(ctx, a, req("stranded", 5_000))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		unanswered(t, "while the large server is listed", stranded, 600*time.Millisecond)

		// The limit is for every request with no server to wait for,
		// not only when the whole list is empty.
		gone := time.Now()
		list.set(small)
		refused(t, "after the large server left", stranded, gone, p.WaitForServer)
		running.Release(admission.Result{Outcome: admission.ServerFailed})
	})

	t.Run("the wait starts again when the only server large enough comes back", func(t *testing.T) {
		p := policy
		p.WaitForServer = 400 * time.Millisecond
		list := &listing{}
		list.set(large, small)
		a := buildOn(t, list, p)
		running := admit(t, a, req("running", 5_000))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stranded := admitAsyncCtx(ctx, a, req("stranded", 5_000))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })

		list.set(small)
		unanswered(t, "while its server is away the first time", stranded, 250*time.Millisecond)
		list.set(large, small)
		unanswered(t, "while its server is back and busy", stranded, 300*time.Millisecond)

		// 250 ms were spent the first time. They do not count now: a
		// server that keeps coming back would otherwise use the wait up
		// in pieces, and the request would be refused the moment it left.
		gone := time.Now()
		list.set(small)
		refused(t, "after the large server left again", stranded, gone, p.WaitForServer)
		running.Release(admission.Result{Outcome: admission.ServerFailed})
	})

	t.Run("a caller that gives up while waiting for a server leaves the line", func(t *testing.T) {
		p := policy
		p.WaitForServer = time.Minute
		a := build(t, nil, p)
		ctx, cancel := context.WithCancel(context.Background())
		pending := admitAsyncCtx(ctx, a, req("r1", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		cancel()
		if got := <-pending; !errors.Is(got.err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", got.err)
		}
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 0 })
	})

	t.Run("a server that just failed the request is avoided", func(t *testing.T) {
		a := build(t, two, policy)
		for range 5 {
			r := req("r1", 10)
			r.Attempt, r.Avoid = 2, []core.ServerID{"a"}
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
		r.Avoid = []core.ServerID{"a", "b"}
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

	// The routing promises: which server a request is put on. Each test
	// steers its opening requests with Avoid, so that the line's own
	// tie-break cannot decide the outcome by luck.
	pair := []core.Server{
		{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 100_000},
		{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 100_000},
	}
	// send puts r on the named server.
	send := func(t *testing.T, a admission.Admitter, r admission.Request, server core.ServerID) admission.Lease {
		t.Helper()
		r.Avoid = []core.ServerID{map[core.ServerID]core.ServerID{"a": "b", "b": "a"}[server]}
		l := admit(t, a, r)
		if l.Server().ID != server {
			t.Fatalf("%s was placed on %q while avoiding the other server, want %q", r.ID, l.Server().ID, server)
		}
		return l
	}
	// read is send, and then the server reads the prompt and starts its
	// reply.
	read := func(t *testing.T, a admission.Admitter, r admission.Request, server core.ServerID) admission.Lease {
		t.Helper()
		l := send(t, a, r, server)
		l.Grow(1)
		return l
	}
	done := func(l admission.Lease) { l.Release(admission.Result{Outcome: admission.Completed}) }
	on := func(t *testing.T, l admission.Lease, server core.ServerID, why string) {
		t.Helper()
		if l.Server().ID != server {
			t.Fatalf("placed on %q, want %q: %s", l.Server().ID, server, why)
		}
	}

	t.Run("the next turn of a conversation goes to the server that read the earlier ones", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1000
		a := build(t, pair, p)
		for i := range 8 {
			agent := fmt.Sprintf("agent-%d", i)
			home := []core.ServerID{"a", "b"}[i%2]
			first := send(t, a, turn(agent, 1), home)
			if i < 4 {
				first.Grow(1) // a streamed reply: the gateway reports each piece
			} // otherwise an unstreamed one: only its end is reported
			done(first)
			busy := read(t, a, turn("other-"+agent, 1), home) // the home is now the fuller server
			next := admit(t, a, turn(agent, 2))
			on(t, next, home, agent+"'s first turn was read there")
			done(next)
			done(busy)
		}
	})

	t.Run("a server that is still reading a prompt is not yet taken to hold it", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1000
		a := build(t, pair, p)
		send(t, a, turn("x", 1), "a") // a has the instructions in front of it, and no reply has started
		got := map[core.ServerID]int{}
		for i := range 8 {
			l := admit(t, a, turn(fmt.Sprintf("new-%d", i), 1))
			got[l.Server().ID]++
			l.Release(admission.Result{Outcome: admission.Canceled}) // gone before its own reply started
		}
		if got["b"] == 0 {
			t.Fatalf("8 new agents were placed %v, as if a had already read the instructions they share", got)
		}
	})

	t.Run("agents that share only their instructions are spread over the servers", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1000
		a := build(t, pair, p)
		done(read(t, a, turn("x", 1), "a")) // both servers have read the instructions
		done(read(t, a, turn("y", 1), "b"))
		got := map[core.ServerID]int{}
		for i := range 16 {
			l := admit(t, a, turn(fmt.Sprintf("new-%d", i), 1))
			got[l.Server().ID]++
			done(l)
		}
		if got["a"] == 0 || got["b"] == 0 {
			t.Fatalf("16 new agents were placed %v, want some on each server", got)
		}
	})

	t.Run("a conversation waits for the busy server that holds it rather than move for a small gain, and a new agent does not", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1000 // moving x's second turn adds 0.1 s of reading
		p.MoveMargin = 1000            // and the gain must be a thousand times that
		a := build(t, two, p)          // one slot each
		done(read(t, a, turn("x", 1), "a"))
		done(read(t, a, turn("y", 1), "b"))
		busy := read(t, a, turn("z", 1), "a") // a is full, and it has read the shared instructions

		fresh := admit(t, a, turn("new", 1))
		on(t, fresh, "b", "a new agent has no server of its own to wait for")
		done(fresh)

		pending := admitAsync(a, turn("x", 2))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		time.Sleep(300 * time.Millisecond)
		want(t, a, 1, usage{"b", 0, 0}) // still waiting, with b free
		done(busy)
		got := <-pending
		if got.err != nil {
			t.Fatalf("x's second turn: %v", got.err)
		}
		on(t, got.lease, "a", "x waited for the server that holds it")
	})

	t.Run("a conversation moves to a free server when its own is busy and nothing is gained by waiting, and then stays", func(t *testing.T) {
		a := build(t, pair, policy) // reading counts as instant, and no margin
		for i := range 6 {
			agent := fmt.Sprintf("agent-%d", i)
			done(read(t, a, turn(agent, 1), "a"))
			busy1, busy2 := read(t, a, turn("p-"+agent, 1), "a"), read(t, a, turn("q-"+agent, 1), "a")
			moved := admit(t, a, turn(agent, 2))
			on(t, moved, "b", "a was full and b was free")
			moved.Grow(1)
			done(moved)
			done(busy1)
			done(busy2)
			// Both have room now. a has read one turn and b two.
			stays := admit(t, a, turn(agent, 3))
			on(t, stays, "b", "b has read more of the conversation than a")
			done(stays)
		}
	})

	t.Run("a request that waits for its server lets those behind it go ahead", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1 // reading a conversation again takes minutes
		a := build(t, pair, p)
		done(read(t, a, turn("x", 1), "a"))
		done(read(t, a, turn("y", 1), "b"))
		busy, _ := read(t, a, turn("p", 1), "a"), read(t, a, turn("q", 1), "a") // a is full

		pending := admitAsync(a, turn("x", 2))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		behind := admit(t, a, turn("new", 1))
		on(t, behind, "b", "it arrived behind x, and b had room")
		want(t, a, 1) // x is still waiting
		done(busy)
		got := <-pending
		if got.err != nil {
			t.Fatalf("x's second turn: %v", got.err)
		}
		on(t, got.lease, "a", "x waited for the server that holds it")
	})

	t.Run("a request gives up on a busy server once waiting has cost what moving would", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 200 // x's second turn: 0.5 s to read on a, 1 s on b
		a := build(t, pair, p)
		done(read(t, a, turn("x", 1), "a"))
		done(read(t, a, turn("y", 1), "b"))
		read(t, a, turn("p", 1), "a")
		read(t, a, turn("q", 1), "a") // a is full, and stays full

		pending := admitAsync(a, turn("x", 2))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		got := <-pending
		if got.err != nil {
			t.Fatalf("x's second turn never left the line: %v", got.err)
		}
		on(t, got.lease, "b", "a never had room")
	})

	t.Run("a conversation that costs little to read again does not wait for its busy server", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1_000_000 // moving x's second turn adds 0.1 ms of reading
		p.MoveMargin = 1000                 // so a gain of 0.1 s is clear enough
		a := build(t, pair, p)
		done(read(t, a, turn("x", 1), "a"))
		done(read(t, a, turn("y", 1), "b"))
		read(t, a, turn("p", 1), "a")
		read(t, a, turn("q", 1), "a") // a is full, and stays full

		start := time.Now()
		next := admit(t, a, turn("x", 2))
		on(t, next, "b", "a never had room")
		if waited := time.Since(start); waited > 2*time.Second {
			t.Fatalf("x waited %v for a busy server to save 0.1 ms of reading", waited)
		}
	})

	t.Run("a retry is not sent back to the server that failed it, though that server holds the conversation", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1 // reading the conversation again takes minutes
		p.MoveMargin = 1000
		a := build(t, pair, p)
		done(read(t, a, turn("x", 1), "a"))
		done(read(t, a, turn("y", 1), "b"))
		retry := turn("x", 2)
		retry.Attempt, retry.Avoid = 2, []core.ServerID{"a"}
		on(t, admit(t, a, retry), "b", "a has just failed this request")
	})

	t.Run("a conversation a server no longer has room to hold is not waited for there", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1
		small := []core.Server{
			{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000},
			{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 1000},
		}
		a := build(t, small, p)
		done(read(t, a, turn("x", 2), "a")) // a holds x: 400 of its 1,000 tokens
		done(read(t, a, turn("y", 1), "b"))
		for _, other := range []string{"u", "v", "w"} {
			done(read(t, a, turn(other, 3), "a")) // 300 new tokens each: x is pushed out
		}
		read(t, a, turn("p", 1), "a")
		read(t, a, turn("q", 1), "a") // a is full

		next := admit(t, a, turn("x", 3))
		on(t, next, "b", "a can no longer be holding x, so there is nothing to wait for")
	})

	// The promises about distance. Server b is 100 ms further away than a,
	// as a server in another cloud is. The delay counts only for a request
	// that takes less time to read than the delay itself. For a longer one
	// the nearer server would have to make room in its memory, and reading
	// again what it pushed out costs more than the delay saved.
	apart := []core.Server{
		{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 100_000},
		{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 100_000, Delay: 100 * time.Millisecond},
	}
	// spread places 16 new agents and counts where they went.
	spread := func(t *testing.T, a admission.Admitter) map[core.ServerID]int {
		t.Helper()
		done(read(t, a, turn("x", 1), "a")) // both servers have read the instructions
		done(read(t, a, turn("y", 1), "b"))
		got := map[core.ServerID]int{}
		for i := range 16 {
			l := admit(t, a, turn(fmt.Sprintf("new-%d", i), 1))
			got[l.Server().ID]++
			done(l)
		}
		return got
	}

	t.Run("a request that takes less time to read than the extra delay goes to the nearer server", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 10_000 // a new agent's 100 tokens take 10 ms to read
		if got := spread(t, build(t, apart, p)); got["b"] != 0 {
			t.Fatalf("16 new agents were placed %v, want all on a: b is 100 ms further away and the reading takes 10 ms on either", got)
		}
	})

	t.Run("a request that takes longer to read than the extra delay is not drawn to the nearer server", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 100 // a new agent's 100 tokens take a second to read
		if got := spread(t, build(t, apart, p)); got["a"] == 0 || got["b"] == 0 {
			t.Fatalf("16 new agents were placed %v, want some on each server: the reading takes ten times the extra delay", got)
		}
	})

	// The two promises above are ten times to either side of the delay.
	// These two hold the line itself: a reading just shorter than the
	// delay is charged it, and one just longer is not.
	t.Run("a request that reads in a little less than the extra delay goes to the nearer server", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1250 // a new agent's 100 tokens take 80 ms to read
		if got := spread(t, build(t, apart, p)); got["b"] != 0 {
			t.Fatalf("16 new agents were placed %v, want all on a: b is 100 ms further away and the reading takes 80 ms on either", got)
		}
	})

	t.Run("a request that reads in a little more than the extra delay is not drawn to the nearer server", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 800 // a new agent's 100 tokens take 125 ms to read
		if got := spread(t, build(t, apart, p)); got["a"] == 0 || got["b"] == 0 {
			t.Fatalf("16 new agents were placed %v, want some on each server: the reading takes 125 ms and the extra delay is 100 ms", got)
		}
	})

	t.Run("a conversation both servers hold goes where it is answered sooner with the whole delay counted", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1400
		a := build(t, apart, p)
		done(read(t, a, turn("x", 4), "a")) // a holds 600 tokens of x
		done(read(t, a, turn("x", 5), "b")) // b holds 700
		// Of x's next turn b has 100 tokens left to read, which is 71 ms,
		// less than its delay, so the delay is added: 171 ms. a has 200
		// left, which is 143 ms. With half the delay, or the delay in
		// place of the reading, b would look sooner.
		on(t, admit(t, a, turn("x", 6)), "a", "a answers in 143 ms and b in 171 ms with its delay counted")
	})

	t.Run("a conversation held by the further server stays there", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 2000
		a := build(t, apart, p)
		done(read(t, a, turn("y", 1), "a")) // a has read the instructions
		done(read(t, a, turn("x", 5), "b")) // b holds x
		// Of x's next turn b has 100 tokens left to read, which is 50 ms
		// and then 100 ms of delay. a has 600 left, which is 300 ms.
		on(t, admit(t, a, turn("x", 6)), "b", "b answers sooner even with its delay counted")
	})

	t.Run("servers a few milliseconds apart count as equally near, however far away both are", func(t *testing.T) {
		p := policy
		p.PromptTokensPerSecond = 1_000_000 // any reading here takes less than the 2 ms
		level := []core.Server{
			{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 100_000, Delay: 100 * time.Millisecond},
			{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 100_000, Delay: 102 * time.Millisecond},
		}
		if got := spread(t, build(t, level, p)); got["a"] == 0 || got["b"] == 0 {
			t.Fatalf("16 new agents were placed %v, want some on each server: the timing of one heartbeat differs from the next by more than 2 ms", got)
		}
	})

	t.Run("with no reading speed set, the delay decides nothing", func(t *testing.T) {
		if got := spread(t, build(t, apart, policy)); got["a"] == 0 || got["b"] == 0 {
			t.Fatalf("16 new agents were placed %v, want some on each server: there is no reading time to weigh the delay against", got)
		}
	})

	t.Run("a request given another server than its conversation's last one is counted as moved, and no other is", func(t *testing.T) {
		a := build(t, pair, policy)
		moved := func(want int, why string) {
			t.Helper()
			if got := snapshot(t, a).ConversationsMoved; got != want {
				t.Fatalf("%d conversations counted as moved, want %d: %s", got, want, why)
			}
		}
		done(read(t, a, turn("x", 1), "a"))
		moved(0, "a conversation's first request has nowhere to move from")
		done(read(t, a, turn("x", 2), "a"))
		moved(0, "x went back to the server it was on")
		done(read(t, a, turn("y", 1), "b"))
		moved(0, "y is another conversation, and its first request went to b")
		done(read(t, a, turn("x", 3), "b"))
		moved(1, "x was on a and its third turn was sent to b")
		done(read(t, a, turn("x", 4), "b"))
		moved(1, "x stayed on b")
		// A request that names no conversation is never a move.
		done(send(t, a, req("r1", 10), "a"))
		done(send(t, a, req("r2", 10), "b"))
		moved(1, "requests that name no conversation went to both servers")
	})

	t.Run("a request that is still waiting has not moved its conversation", func(t *testing.T) {
		a := build(t, one, policy) // one server, two slots
		done(read(t, a, turn("x", 1), "a"))
		busy1, busy2 := admit(t, a, req("r1", 10)), admit(t, a, req("r2", 10))
		pending := admitAsync(a, turn("x", 2))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		if got := snapshot(t, a).ConversationsMoved; got != 0 {
			t.Fatalf("%d conversations counted as moved while x waits for its own server, want 0", got)
		}
		done(busy1)
		done(busy2)
		if got := <-pending; got.err != nil {
			t.Fatal(got.err)
		}
		if got := snapshot(t, a).ConversationsMoved; got != 0 {
			t.Fatalf("%d conversations counted as moved after x was served where it was, want 0", got)
		}
	})

	t.Run("the snapshot says where the slot counts are kept", func(t *testing.T) {
		a := build(t, one, policy)
		admit(t, a, req("r1", 10)).Release(admission.Result{Outcome: admission.Completed})
		// Which of the three it is depends on the line, and each line's
		// own tests say which. Here: it is always one of them.
		switch got := snapshot(t, a).Ledger; got {
		case admission.LedgerNone, admission.LedgerReachable, admission.LedgerUnreachable:
		default:
			t.Fatalf("the snapshot's ledger is %q, want none, reachable or unreachable", got)
		}
	})

	t.Run("the snapshot lists each conversation once, with the size of its latest prompt", func(t *testing.T) {
		a := build(t, one, policy)
		talk := func(id admission.RequestID, conversation uint64, prompt int) {
			r := req(id, prompt)
			r.Conversation = conversation
			admit(t, a, r).Release(admission.Result{Outcome: admission.Completed})
		}
		talk("r1", 7, 50)
		talk("r2", 3, 20)
		talk("r3", 7, 80)
		// A request that names no conversation is not listed.
		talk("r4", 0, 10)

		s := snapshot(t, a)
		if len(s.Conversations) != 2 || s.Conversations[0].ID != 3 || s.Conversations[1].ID != 7 {
			t.Fatalf("conversations are %+v, want 3 and 7 in that order", s.Conversations)
		}
		if s.Conversations[0].PromptTokens != 20 || s.Conversations[1].PromptTokens != 80 {
			t.Errorf("sizes are %+v, want 20 for conversation 3 and 80, its latest, for conversation 7", s.Conversations)
		}
		for _, c := range s.Conversations {
			if c.SecondsSinceSeen < 0 || c.SecondsSinceSeen > 5 {
				t.Errorf("conversation %d was seen %.1f s ago, want just now", c.ID, c.SecondsSinceSeen)
			}
		}
	})

	t.Run("a conversation is still listed while it sends nothing, and the time since it was seen grows", func(t *testing.T) {
		a := build(t, one, policy)
		r := req("r1", 50)
		r.Conversation = 7
		admit(t, a, r).Release(admission.Result{Outcome: admission.Completed})
		time.Sleep(300 * time.Millisecond)
		s := snapshot(t, a)
		if len(s.Conversations) != 1 || s.Conversations[0].SecondsSinceSeen < 0.3 {
			t.Fatalf("conversations are %+v, want conversation 7 seen at least 0.3 s ago", s.Conversations)
		}

		// It sends again, and the time starts over. An autoscaler counts
		// an agent as active by this number.
		r.ID = "r2"
		admit(t, a, r).Release(admission.Result{Outcome: admission.Completed})
		if s := snapshot(t, a); len(s.Conversations) != 1 || s.Conversations[0].SecondsSinceSeen >= 0.3 {
			t.Fatalf("conversations are %+v, want conversation 7 seen just now, after its second request", s.Conversations)
		}
	})

	t.Run("a request refused for want of a server is still listed as a conversation", func(t *testing.T) {
		// With every server stopped, this is the only sign that someone
		// is asking, and an autoscaler starts a server on it.
		a := build(t, nil, policy)
		r := req("r1", 50)
		r.Conversation = 7
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := a.Admit(ctx, r); !errors.Is(err, admission.ErrNoServers) {
			t.Fatalf("Admit with no servers: %v, want ErrNoServers", err)
		}
		if s := snapshot(t, a); len(s.Conversations) != 1 || s.Conversations[0].ID != 7 || s.Conversations[0].PromptTokens != 50 {
			t.Fatalf("conversations are %+v, want conversation 7 with 50 tokens", s.Conversations)
		}
	})

	t.Run("a request too large for every server is not listed as a conversation", func(t *testing.T) {
		a := build(t, one, policy)
		r := req("r1", 5000)
		r.Conversation = 7
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := a.Admit(ctx, r); !errors.Is(err, admission.ErrTooLarge) {
			t.Fatalf("Admit: %v, want ErrTooLarge", err)
		}
		if s := snapshot(t, a); len(s.Conversations) != 0 {
			t.Fatalf("conversations are %+v, want none: no server could ever hold it", s.Conversations)
		}
	})

	t.Run("the longest wait is that of the request in line longest, and zero when nobody waits", func(t *testing.T) {
		a := build(t, one, policy)
		if s := snapshot(t, a); s.LongestWaitSeconds != 0 {
			t.Fatalf("the longest wait is %.2f s with nobody in line, want 0", s.LongestWaitSeconds)
		}
		l1 := admit(t, a, req("r1", 10))
		l2 := admit(t, a, req("r2", 10))
		// Running requests are not waiting.
		if s := snapshot(t, a); s.LongestWaitSeconds != 0 {
			t.Fatalf("the longest wait is %.2f s while both requests run, want 0", s.LongestWaitSeconds)
		}
		first := admitAsync(a, req("r3", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 1 })
		time.Sleep(300 * time.Millisecond)
		second := admitAsync(a, req("r4", 10))
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 2 })
		if s := snapshot(t, a); s.LongestWaitSeconds < 0.3 || s.LongestWaitSeconds > 5 {
			t.Fatalf("the longest wait is %.2f s, want that of the first in line: at least 0.3 s", s.LongestWaitSeconds)
		}
		l1.Release(admission.Result{})
		l2.Release(admission.Result{})
		for _, pending := range []<-chan admitted{first, second} {
			got := <-pending
			if got.err != nil {
				t.Fatalf("waiting request: %v", got.err)
			}
			got.lease.Release(admission.Result{})
		}
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == 0 && s.LongestWaitSeconds == 0 })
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

// listing is a registry whose list a case can change.
type listing struct {
	mu      sync.Mutex
	servers []core.Server
}

func (l *listing) Servers(context.Context) ([]core.Server, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.servers), nil
}

func (l *listing) set(servers ...core.Server) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.servers = servers
}

// unanswered fails the test if the request is answered within d.
func unanswered(t *testing.T, what string, got <-chan admitted, d time.Duration) {
	t.Helper()
	select {
	case a := <-got:
		t.Fatalf("%s: answered with lease %v and error %v, want it still waiting", what, a.lease, a.err)
	case <-time.After(d):
	}
}

// refused fails the test unless the request is refused for want of a
// server, no sooner than atLeast after from and within five seconds.
func refused(t *testing.T, what string, got <-chan admitted, from time.Time, atLeast time.Duration) {
	t.Helper()
	select {
	case a := <-got:
		if !errors.Is(a.err, admission.ErrNoServers) {
			t.Fatalf("%s: got %v, want ErrNoServers", what, a.err)
		}
		if waited := time.Since(from); waited < atLeast {
			t.Fatalf("%s: refused after %v, want no sooner than %v", what, waited, atLeast)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: still waiting after 5 s, want it refused", what)
	}
}

type usage struct {
	id     core.ServerID
	slots  int
	tokens int
}

func req(id admission.RequestID, promptTokens int) admission.Request {
	return admission.Request{
		ID:           id,
		Attempt:      1,
		Source:       core.Source{Name: "test", Priority: core.Interactive},
		Model:        "m",
		PromptTokens: promptTokens,
		Enqueued:     time.Now(),
	}
}

// turn is the request for one turn of an agent's conversation, with the
// fingerprint a gateway would give it. Every agent's prompt starts with the
// same instructions, 200 tokens long. After that come the agent's own
// messages, 100 tokens each, and each turn adds one.
func turn(agent string, turns int) admission.Request {
	hash := func(text string) uint64 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(text))
		return h.Sum64()
	}
	prefixes := []admission.Prefix{{Hash: hash("instructions"), Tokens: 200}}
	for i := range turns {
		prefixes = append(prefixes, admission.Prefix{Hash: hash(fmt.Sprintf("instructions/%s/%d", agent, i)), Tokens: 300 + 100*i})
	}
	r := req(admission.RequestID(fmt.Sprintf("%s turn %d", agent, turns)), prefixes[turns].Tokens)
	r.Prefixes, r.Conversation = prefixes, prefixes[1].Hash
	return r
}

// from is a request of promptTokens from the given source.
func from(source core.Source, id admission.RequestID, promptTokens int) admission.Request {
	r := req(id, promptTokens)
	r.Source = source
	return r
}

// served reports the order in which the line serves reqs. The caller holds
// the line's only slot as blocker, so every request has to wait. Each one
// joins the line before the next is sent, then the slot is freed and
// passed from one request to the next.
func served(t *testing.T, a admission.Admitter, blocker admission.Lease, reqs ...admission.Request) []admission.RequestID {
	t.Helper()
	type result struct {
		id admission.RequestID
		admitted
	}
	results := make(chan result, len(reqs))
	for i, r := range reqs {
		pending := admitAsync(a, r)
		go func() { results <- result{r.ID, <-pending} }()
		waitFor(t, a, func(s admission.Snapshot) bool { return s.Waiting == i+1 })
	}
	blocker.Release(admission.Result{})
	var order []admission.RequestID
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

func wantOrder(t *testing.T, got []admission.RequestID, want ...admission.RequestID) {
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

// snapshot reads the line's state once.
func snapshot(t *testing.T, a admission.Admitter) admission.Snapshot {
	t.Helper()
	s, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return s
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
