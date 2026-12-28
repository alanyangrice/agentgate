package admission_test

import (
	"context"
	"errors"
	"fmt"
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

// held admits a request that must be served at once, and fails the test if
// it is not.
func held(t *testing.T, line *admission.Line, id admission.RequestID) admission.Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l, err := line.Admit(ctx, admission.Request{ID: id, Attempt: 1, PromptTokens: 10})
	if err != nil {
		t.Fatalf("Admit(%s): %v", id, err)
	}
	return l
}

// answer is how a request that waited came out, and how long it took.
type answer struct {
	err   error
	after time.Duration
}

// queue admits a request that is expected to wait, and reports how it ends.
// It returns once the line counts it as waiting.
func queue(t *testing.T, line *admission.Line, id admission.RequestID, waiting int) <-chan answer {
	t.Helper()
	return queueSized(t, line, id, 10, waiting)
}

// queueSized is queue for a request with a prompt of the given size.
func queueSized(t *testing.T, line *admission.Line, id admission.RequestID, tokens, waiting int) <-chan answer {
	t.Helper()
	out := make(chan answer, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		l, err := line.Admit(ctx, admission.Request{ID: id, Attempt: 1, PromptTokens: tokens})
		if err == nil {
			l.Release(admission.Result{Outcome: admission.Completed})
		}
		out <- answer{err, time.Since(start)}
	}()
	inLine(t, line, waiting)
	return out
}

// inLine returns once the line counts n requests as waiting.
func inLine(t *testing.T, line *admission.Line, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, err := line.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if s.Waiting == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d waiting, want %d", s.Waiting, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// unanswered fails the test if the request is answered within d.
func unanswered(t *testing.T, what string, got <-chan answer, d time.Duration) {
	t.Helper()
	select {
	case a := <-got:
		t.Fatalf("%s: answered after %v with error %v, want it still waiting", what, a.after, a.err)
	case <-time.After(d):
	}
}

// refused fails the test unless the request is refused for want of a
// server, no sooner than atLeast after from and within five seconds.
func refused(t *testing.T, what string, got <-chan answer, from time.Time, atLeast time.Duration) {
	t.Helper()
	select {
	case a := <-got:
		if !errors.Is(a.err, admission.ErrNoServers) {
			t.Fatalf("%s: got %v, want ErrNoServers", what, a.err)
		}
		if waited := time.Since(from); waited < atLeast {
			t.Fatalf("%s: refused %v after the list emptied, want no sooner than %v", what, waited, atLeast)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: still waiting 5 s after the last server left, want it refused", what)
	}
}

var onlyServer = core.Server{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1_000}

// Without a limit here, an agent whose request was in line when the last
// server died would wait until its own client gave up.
func TestARequestInLineWhenTheLastServerLeavesIsRefusedAfterTheWait(t *testing.T) {
	reg := &listing{}
	reg.set(onlyServer)
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 400 * time.Millisecond})
	defer func() { _ = line.Close() }()

	running := held(t, line, "running")
	second := queue(t, line, "second", 1)
	// It has been in line longer than the wait allows, with a server
	// listed all along. That alone refuses nothing.
	unanswered(t, "while the server is listed", second, 600*time.Millisecond)

	reg.set()
	gone := time.Now()
	refused(t, "after the server left", second, gone, 400*time.Millisecond)
	running.Release(admission.Result{Outcome: admission.ServerFailed})
}

// The first server of the day registers, takes one request and dies. The
// requests that saw it arrive must not wait for ever for it to come back.
func TestARequestThatSawAServerComeAndGoIsRefusedAfterTheWait(t *testing.T) {
	reg := &listing{}
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 400 * time.Millisecond})
	defer func() { _ = line.Close() }()

	// Two requests arrive with nothing on. The first takes the server's
	// one slot when it registers, and keeps it.
	taken := make(chan admission.Lease, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		l, err := line.Admit(ctx, admission.Request{ID: "first", Attempt: 1, PromptTokens: 10})
		if err != nil {
			t.Errorf("the first request: %v", err)
		}
		taken <- l
	}()
	inLine(t, line, 1)
	second := queue(t, line, "second", 2)
	reg.set(onlyServer)
	first := <-taken
	if first == nil {
		t.FailNow()
	}
	// The second has now seen a server, and waits for its slot like any
	// request. Being past the wait while a server is listed refuses nothing.
	unanswered(t, "while a server is listed", second, 600*time.Millisecond)

	reg.set()
	gone := time.Now()
	refused(t, "the request that saw the server come and go", second, gone, 400*time.Millisecond)
	first.Release(admission.Result{Outcome: admission.ServerFailed})
}

// The morning of scaling to zero: no server has been listed for hours, far
// longer than the wait. A request that arrives then still gets the whole
// wait, because a server is only started once it has asked.
func TestARequestThatArrivesLongAfterTheListEmptiedStillGetsTheWholeWait(t *testing.T) {
	reg := &listing{}
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 400 * time.Millisecond})
	defer func() { _ = line.Close() }()

	// An earlier request makes sure the line has looked and found no
	// server. It waits its time out, and then nothing happens for a while.
	early := time.Now()
	refused(t, "the earlier request", queue(t, line, "early", 1), early, 400*time.Millisecond)
	time.Sleep(300 * time.Millisecond)

	arrived := time.Now()
	next := queue(t, line, "next", 1)
	unanswered(t, "the request that arrived long after the list emptied", next, 250*time.Millisecond)
	refused(t, "the same request, once its own wait is over", next, arrived, 400*time.Millisecond)
}

func TestTheWaitForAServerStartsAgainEachTimeTheListEmpties(t *testing.T) {
	reg := &listing{}
	reg.set(onlyServer)
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 500 * time.Millisecond})
	defer func() { _ = line.Close() }()

	running := held(t, line, "running")
	second := queue(t, line, "second", 1)

	// Empty for 300 ms, a server for 300 ms, empty again. The two empty
	// spells together are longer than the wait, and neither is.
	reg.set()
	unanswered(t, "in the first spell with no server", second, 300*time.Millisecond)
	reg.set(onlyServer)
	unanswered(t, "while the server is back", second, 300*time.Millisecond)
	reg.set()
	again := time.Now()
	unanswered(t, "early in the second spell", second, 300*time.Millisecond)
	refused(t, "late in the second spell", second, again, 500*time.Millisecond)
	running.Release(admission.Result{Outcome: admission.ServerFailed})
}

func TestWithNoWaitSetARequestInLineOutlastsAnEmptyList(t *testing.T) {
	reg := &listing{}
	reg.set(onlyServer)
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1})
	defer func() { _ = line.Close() }()

	running := held(t, line, "running")
	second := queue(t, line, "second", 1)
	reg.set()
	unanswered(t, "with no server listed and no wait set", second, 700*time.Millisecond)

	// The server comes back and its slot is freed: the request is served.
	reg.set(onlyServer)
	running.Release(admission.Result{Outcome: admission.Completed})
	select {
	case a := <-second:
		if a.err != nil {
			t.Fatalf("the request that outlasted the empty list got %v, want a slot", a.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not served after the server came back")
	}
}

// Two servers of different sizes. Only the large one can hold a prompt of
// 5,000 tokens; either can hold a small one.
var (
	largeServer = core.Server{ID: "large", URL: "http://large", Slots: 1, CacheTokens: 10_000}
	smallServer = core.Server{ID: "small", URL: "http://small", Slots: 1, CacheTokens: 1_000}
)

// stranding returns a line where one large request runs on the large
// server and another waits for it, and the answer the waiting one gets.
func stranding(t *testing.T, reg *listing, wait time.Duration) (*admission.Line, admission.Lease, <-chan answer) {
	t.Helper()
	reg.set(largeServer, smallServer)
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: wait})
	t.Cleanup(func() { _ = line.Close() })
	running, err := line.Admit(context.Background(), admission.Request{ID: "running", Attempt: 1, PromptTokens: 5_000})
	if err != nil || running.Server().ID != largeServer.ID {
		t.Fatalf("the first large request: lease %v, error %v; want it on the large server", running, err)
	}
	return line, running, queueSized(t, line, "large", 5_000, 1)
}

// served fails the test unless the request is given a server within d.
func served(t *testing.T, what string, got <-chan answer, d time.Duration) {
	t.Helper()
	select {
	case a := <-got:
		if a.err != nil {
			t.Fatalf("%s: refused with %v, want it served", what, a.err)
		}
	case <-time.After(d):
		t.Fatalf("%s: still waiting after %v, want it served", what, d)
	}
}

// The request at the head waits for the large server. When that server
// leaves the list, nothing that could happen on the small one would make
// room for it, so it must not keep the small server idle while others wait.
func TestARequestWhoseOnlyServerLeftHoldsNobodyBack(t *testing.T) {
	reg := &listing{}
	line, running, large := stranding(t, reg, 0)
	reg.set(smallServer)

	small := queueSized(t, line, "small", 50, 1)
	served(t, "a small request behind the stranded one", small, time.Second)
	// No wait for a server is set, so the stranded request stays in
	// line, as a request does when the whole list is empty.
	unanswered(t, "the stranded request", large, 600*time.Millisecond)

	// Its server comes back, and it is served there once there is room.
	reg.set(largeServer, smallServer)
	running.Release(admission.Result{Outcome: admission.Completed})
	served(t, "the large request, once its server is back and free", large, 2*time.Second)
}

// The limit on waiting for a server is for every request with no server
// to wait for, not only when the list is empty.
func TestARequestWhoseOnlyServerLeftIsRefusedAfterTheWait(t *testing.T) {
	reg := &listing{}
	_, running, large := stranding(t, reg, 400*time.Millisecond)
	// With its server listed it may wait as long as it likes.
	unanswered(t, "while the large server is listed", large, 600*time.Millisecond)

	reg.set(smallServer)
	gone := time.Now()
	refused(t, "after the large server left", large, gone, 400*time.Millisecond)
	running.Release(admission.Result{Outcome: admission.ServerFailed})
}

func TestTheWaitStartsAgainWhenTheOnlyServerLargeEnoughComesBack(t *testing.T) {
	reg := &listing{}
	_, running, large := stranding(t, reg, 400*time.Millisecond)

	reg.set(smallServer)
	unanswered(t, "while its server is away the first time", large, 250*time.Millisecond)
	reg.set(largeServer, smallServer)
	unanswered(t, "while its server is back and busy", large, 300*time.Millisecond)

	reg.set(smallServer)
	gone := time.Now()
	// 250 ms were spent the first time. They do not count now.
	refused(t, "after the large server left again", large, gone, 400*time.Millisecond)
	running.Release(admission.Result{Outcome: admission.ServerFailed})
}

// ask is queueSized for a request from the given source. With waiting
// below zero it does not wait for the request to be counted as in line.
func ask(t *testing.T, line *admission.Line, id string, tokens int, src core.Source, waiting int) <-chan answer {
	t.Helper()
	out := make(chan answer, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		l, err := line.Admit(ctx, admission.Request{ID: admission.RequestID(id), Attempt: 1, PromptTokens: tokens, Source: src})
		if err == nil {
			defer l.Release(admission.Result{Outcome: admission.Completed})
			time.Sleep(50 * time.Millisecond)
		}
		out <- answer{err, time.Since(start)}
	}()
	if waiting >= 0 {
		inLine(t, line, waiting)
	}
	return out
}

// The rule is for every priority. A swarm's requests are background ones,
// and a stranded one at their head must not hold the swarm back either.
// This test came from the review of the change.
func TestAStrandedRequestOfOnePriorityHoldsNobodyOfAnotherBack(t *testing.T) {
	swarm := core.Source{Name: "swarm", Priority: core.Background}
	person := core.Source{Name: "laptop", Priority: core.Interactive}
	for _, c := range []struct{ stranded, behind core.Source }{{swarm, swarm}, {swarm, person}, {person, swarm}, {person, person}} {
		for _, smallBusy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stranded, %s behind, small server busy=%v", c.stranded.Name, c.behind.Name, smallBusy), func(t *testing.T) {
				reg := &listing{}
				reg.set(largeServer, smallServer)
				line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1})
				t.Cleanup(func() { _ = line.Close() })
				running, err := line.Admit(context.Background(), admission.Request{ID: "running", Attempt: 1, PromptTokens: 5_000, Source: c.stranded})
				if err != nil || running.Server().ID != largeServer.ID {
					t.Fatalf("the first large request: lease %v, error %v; want it on the large server", running, err)
				}
				var onSmall admission.Lease
				if smallBusy {
					if onSmall, err = line.Admit(context.Background(), admission.Request{ID: "on-small", Attempt: 1, PromptTokens: 50, Source: c.behind}); err != nil || onSmall.Server().ID != smallServer.ID {
						t.Fatalf("the request to fill the small server: lease %v, error %v", onSmall, err)
					}
				}
				large := ask(t, line, "large", 5_000, c.stranded, 1)
				reg.set(smallServer)
				time.Sleep(150 * time.Millisecond) // the line has looked at the list
				// With the small server free they are served at once and
				// never counted as waiting.
				n := -1
				if smallBusy {
					n = 2
				}
				first := ask(t, line, "behind-1", 50, c.behind, n)
				if smallBusy {
					n = 3
				}
				second := ask(t, line, "behind-2", 50, c.behind, n)
				if smallBusy {
					unanswered(t, "behind the busy small server", first, 200*time.Millisecond)
					onSmall.Release(admission.Result{Outcome: admission.Completed})
				}
				served(t, "the first request behind the stranded one", first, time.Second)
				served(t, "the second request behind the stranded one", second, time.Second)
				unanswered(t, "the stranded request", large, 300*time.Millisecond)
				reg.set(largeServer, smallServer)
				running.Release(admission.Result{Outcome: admission.Completed})
				served(t, "the large request, once its server is back and free", large, 2*time.Second)
			})
		}
	}
}

// A request that arrived with nothing listed is checked against the first
// server to register. Once it has been found to fit, it is a request like
// any other: if that server leaves, it is given the wait, not refused as
// too large on the spot.
func TestARequestThatArrivedWithNoServerIsGivenTheWaitWhenItsServerLeaves(t *testing.T) {
	reg := &listing{}
	line := admission.NewMemory(reg, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 400 * time.Millisecond})
	t.Cleanup(func() { _ = line.Close() })
	src := core.Source{Name: "laptop", Priority: core.Interactive}
	// The first takes the large server's one slot and holds it for the
	// whole test. The second is found to fit and waits its turn.
	type held struct {
		lease admission.Lease
		err   error
	}
	first := make(chan held, 1)
	go func() {
		l, err := line.Admit(context.Background(), admission.Request{ID: "first", Attempt: 1, PromptTokens: 5_000, Source: src})
		first <- held{l, err}
	}()
	inLine(t, line, 1)
	second := ask(t, line, "second", 5_000, src, 2)
	reg.set(largeServer, smallServer)
	got := <-first
	if got.err != nil {
		t.Fatalf("the first request: %v, want it served by the server that registered", got.err)
	}
	defer got.lease.Release(admission.Result{Outcome: admission.Completed})
	inLine(t, line, 1)
	time.Sleep(150 * time.Millisecond) // the line has looked again, and found that the second fits

	reg.set(smallServer)
	gone := time.Now()
	refused(t, "after the large server left", second, gone, 400*time.Millisecond)
}
