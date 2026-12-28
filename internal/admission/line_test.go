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
