package admission_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/admission/admissiontest"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

func TestMemoryConformance(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewMemory(registry.Static(servers), p)
	})
}

// downLedger is a ledger that can never be reached, like a stopped Redis.
type downLedger struct{}

func (downLedger) Sync(context.Context, admission.GatewayID, []admission.Held, *admission.Take) (map[core.ServerID]admission.Usage, bool, error) {
	return nil, false, errors.New("the ledger is down")
}

// hungLedger is a ledger that accepts a call and never answers, like a
// Redis that is frozen or behind a network that drops packets. The caller's
// own time limit is the only thing that ends a call.
type hungLedger struct{}

func (hungLedger) Sync(ctx context.Context, _ admission.GatewayID, _ []admission.Held, _ *admission.Take) (map[core.ServerID]admission.Usage, bool, error) {
	<-ctx.Done()
	return nil, false, ctx.Err()
}

func TestAHungLedgerDelaysOneRequestAndNoneAfterIt(t *testing.T) {
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	every := 10 * time.Millisecond // the line tries the ledger again this often
	line := admission.NewShared(registry.Static(servers), admission.Policy{}, hungLedger{}, every, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = line.Close() })
	admitAndRelease := func() time.Duration {
		start := time.Now()
		l, err := line.Admit(context.Background(), admission.Request{ID: "r", PromptTokens: 1})
		if err != nil {
			t.Fatal(err)
		}
		l.Release(admission.Result{})
		return time.Since(start)
	}

	// The request that finds the ledger hung pays for finding out.
	if took := admitAndRelease(); took > 3*time.Second {
		t.Fatalf("the first request waited %v for a ledger that never answers", took)
	}
	// From then on the line is alone. Its attempts to reach the ledger
	// again, one every 10 ms here, must not hold requests up.
	for range 50 {
		if took := admitAndRelease(); took > 200*time.Millisecond {
			t.Fatalf("a request waited %v while the line was trying a hung ledger again", took)
		}
		time.Sleep(every)
	}
}

// The plan's rule for a Redis outage is that a gateway keeps serving from
// its own slot counts. So a line that cannot reach its ledger must keep
// every promise a lone gateway keeps, the order of the line included.
func TestALineThatCannotReachItsLedgerPassesTheSharedSuite(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewShared(registry.Static(servers), p, downLedger{}, 5*time.Millisecond, slog.New(slog.DiscardHandler))
	})
}

// listing is a registry whose list a test can change.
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

// A server that drops off the list and comes back is a new process with an
// empty cache. If the line still believed it held the conversations it had
// read, it would keep sending them there to be read again from the start.
func TestAServerThatLeftTheListIsNoLongerTakenToHoldConversations(t *testing.T) {
	a := core.Server{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 100_000}
	b := core.Server{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 100_000}
	t.Run("while another server stayed", func(t *testing.T) { leaveAndComeBack(t, a, b, []core.Server{b}) })
	// No request can be placed then, so nothing makes the line look at
	// the list. It has to notice by itself.
	t.Run("while no server was listed and no request arrived", func(t *testing.T) { leaveAndComeBack(t, a, b, nil) })
}

// leaveAndComeBack has a read eight conversations, lists only meanwhile for
// a moment, lists a and b again, and checks where the next turns go.
func leaveAndComeBack(t *testing.T, a, b core.Server, meanwhile []core.Server) {
	reg := &listing{}
	reg.set(a)
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1})
	defer func() { _ = line.Close() }()

	// turn is one turn of an agent's conversation, of that many messages.
	turn := func(agent uint64, messages int) admission.Request {
		r := admission.Request{ID: "r", Attempt: 1, PromptTokens: 100 * messages, Conversation: agent}
		for i := range messages {
			r.Prefixes = append(r.Prefixes, admission.Prefix{Hash: agent + uint64(i), Tokens: 100 * (i + 1)})
		}
		return r
	}
	admit := func(r admission.Request) core.ServerID {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l, err := line.Admit(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		l.Release(admission.Result{Outcome: admission.Completed})
		return l.Server().ID
	}
	const agents = 8
	for i := range agents {
		admit(turn(uint64(1000*(i+1)), 1)) // a is the only server, so it reads them all
	}

	reg.set(meanwhile...)
	time.Sleep(500 * time.Millisecond) // several of the line's own looks at the list
	reg.set(a, b)
	onA := 0
	for i := range agents {
		if admit(turn(uint64(1000*(i+1)), 2)) == "a" {
			onA++
		}
	}
	if onA == agents {
		t.Fatalf("all %d conversations went back to the server that had left the list, as if it still held them", agents)
	}
}

// The wait for a busy server is longer for the second request that wants it
// than for the first. A request that forgot those ahead of it would queue
// for a server when reading its conversation again elsewhere is quicker.
func TestARequestCountsThoseAlreadyWaitingForABusyServer(t *testing.T) {
	t.Parallel()
	a := core.Server{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 100_000}
	b := core.Server{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 100_000}
	reg := &listing{}
	reg.set(a)
	// 300 tokens a message at 100 tokens a second: a second turn takes 3 s
	// to read where the first was read, and 6 s anywhere else.
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, PromptTokensPerSecond: 100})
	defer func() { _ = line.Close() }()
	turn := func(agent uint64, messages int) admission.Request {
		r := admission.Request{ID: "r", Attempt: 1, PromptTokens: 300 * messages, Conversation: agent}
		for i := range messages {
			r.Prefixes = append(r.Prefixes, admission.Prefix{Hash: agent + uint64(i), Tokens: 300 * (i + 1)})
		}
		return r
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admit := func(r admission.Request) admission.Lease {
		t.Helper()
		l, err := line.Admit(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	later := func(r admission.Request) <-chan admission.Lease {
		got := make(chan admission.Lease, 1)
		go func() {
			if l, err := line.Admit(ctx, r); err == nil {
				got <- l
			}
			close(got)
		}()
		return got
	}
	waiting := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if s, err := line.Snapshot(ctx); err == nil && s.Waiting == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %d requests wait in line", n)
			}
		}
	}
	completed := admission.Result{Outcome: admission.Completed}

	// The line learns how long a slot is held from the replies it has
	// seen: 5 s, then a quick one, which makes about 4 s. With two slots
	// busy, one comes free about every 2 s.
	first := admit(turn(1000, 1))
	time.Sleep(5 * time.Second)
	first.Release(completed)
	admit(turn(2000, 1)).Release(completed)
	busy1, busy2 := admit(turn(3000, 1)), admit(turn(4000, 1)) // a is full
	reg.set(a, b)

	// First in line for a: about 2 s of waiting and 3 s of reading, against
	// 6 s of reading on b. It waits.
	x := later(turn(1000, 2))
	waiting(1)
	// Second in line for a: about 4 s of waiting and 3 s of reading. b is
	// quicker, and it goes there at once.
	y := later(turn(2000, 2))
	time.Sleep(400 * time.Millisecond)
	busy1.Release(admission.Result{})
	busy2.Release(admission.Result{}) // now a has room for both
	if l := <-x; l == nil || l.Server().ID != "a" {
		t.Errorf("the first request waiting for a was not served there: %v", l)
	}
	if l := <-y; l == nil || l.Server().ID != "b" {
		t.Errorf("the second request waited behind the first for a, though reading on b was quicker: %v", l)
	}
}

// The first request of the day arrives when every server is stopped. It is
// what makes the autoscaler start one, so it has to still be in line when
// that server registers.
func TestARequestThatArrivesBeforeAnyServerIsServedWhenOneRegisters(t *testing.T) {
	reg := &listing{}
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: time.Minute})
	defer func() { _ = line.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type result struct {
		id  admission.RequestID
		on  core.ServerID
		err error
	}
	results := make(chan result, 3)
	send := func(r admission.Request) {
		go func() {
			l, err := line.Admit(ctx, r)
			if err != nil {
				results <- result{id: r.ID, err: err}
				return
			}
			results <- result{id: r.ID, on: l.Server().ID}
			time.Sleep(50 * time.Millisecond) // long enough for the order to show
			l.Release(admission.Result{Outcome: admission.Completed})
		}()
	}
	waiting := func(n int) {
		t.Helper()
		for {
			s, err := line.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if s.Waiting == n {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%d waiting, want %d", s.Waiting, n)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	swarm := core.Source{Name: "swarm", Priority: core.Background}
	person := core.Source{Name: "laptop", Priority: core.Interactive}

	// The swarm's request is first in line, a person's is second, and a
	// third is larger than the server that is about to appear.
	send(admission.Request{ID: "swarm", Attempt: 1, PromptTokens: 10, Source: swarm})
	waiting(1)
	send(admission.Request{ID: "person", Attempt: 1, PromptTokens: 10, Source: person})
	waiting(2)
	send(admission.Request{ID: "huge", Attempt: 1, PromptTokens: 5_000, Source: swarm})
	waiting(3)

	reg.set(core.Server{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1_000})

	got := map[admission.RequestID]result{}
	var order []admission.RequestID
	for range 3 {
		select {
		case r := <-results:
			got[r.id] = r
			if r.err == nil {
				order = append(order, r.id)
			}
		case <-ctx.Done():
			t.Fatalf("only %d of 3 requests were answered: %v", len(got), got)
		}
	}
	if !errors.Is(got["huge"].err, admission.ErrTooLarge) {
		t.Errorf("the request no server can hold got %v, want ErrTooLarge once a server is listed", got["huge"].err)
	}
	if got["swarm"].on != "a" || got["person"].on != "a" {
		t.Fatalf("swarm: %+v, person: %+v; want both served on a", got["swarm"], got["person"])
	}
	// The line's order held while there was no server: a person first.
	if len(order) != 2 || order[0] != "person" {
		t.Errorf("served in the order %v, want the person first", order)
	}
	waiting(0)
}

// A retry is a new try in the line. If the only server died under the
// request, the retry finds no server listed, and it is given the whole wait
// again, though its request is older than that.
func TestARetryWithNoServerListedWaitsTheFullTime(t *testing.T) {
	reg := &listing{}
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 300 * time.Millisecond})
	defer func() { _ = line.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := line.Admit(ctx, admission.Request{ID: "r", Attempt: 2, PromptTokens: 10, Enqueued: start.Add(-time.Hour)})
	if !errors.Is(err, admission.ErrNoServers) {
		t.Fatalf("got %v, want ErrNoServers", err)
	}
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Errorf("refused after %v, want the full 300ms", waited)
	}
}
