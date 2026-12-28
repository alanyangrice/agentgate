package redisstore_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/admission/admissiontest"
	"github.com/alanyangrice/agentgate/internal/admission/redisstore"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests need a real Redis (make redis, then make test-redis). They
// use short leases so that "wait for the lease to run out" takes a moment.
const (
	leaseTTL = 400 * time.Millisecond
	every    = 20 * time.Millisecond
)

var (
	policy = admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1}
	quiet  = slog.New(slog.DiscardHandler)
)

// gateway returns a waiting line that stands for one gateway process using
// the Redis behind rdb.
func gateway(t *testing.T, rdb redis.Scripter, servers []core.Server, ttl time.Duration) *admission.Line {
	t.Helper()
	return gatewayRenewing(t, rdb, servers, ttl, every)
}

func gatewayRenewing(t *testing.T, rdb redis.Scripter, servers []core.Server, ttl, every time.Duration) *admission.Line {
	t.Helper()
	l := admission.NewShared(registry.Static(servers), policy, redisstore.NewSlots(rdb, ttl), every, quiet)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestRedisLinePassesTheSharedSuite(t *testing.T) {
	admissiontest.Run(t, func(t *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		// A fresh, empty database for every case: slots that an earlier
		// case left held must not count against this one.
		rdb := redistest.ClientDB(t, 2)
		return admission.NewShared(registry.Static(servers), p, redisstore.NewSlots(rdb, 5*time.Second), every, quiet)
	})
}

func TestASecondGatewayWaitsForASlotTheFirstOneHolds(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}
	first, second := gateway(t, rdb, servers, 5*time.Second), gateway(t, rdb, servers, 5*time.Second)

	held := admit(t, first, "r1")
	held.Grow(400) // the reply outgrew its guess: 10 + 400 tokens
	pending := admitAsync(second, "r2")
	// The second gateway shows the first one's slot as in use, at its
	// grown size, and its own request as waiting for it.
	eventually(t, "the second gateway sees the slot as taken", func() bool {
		s := snapshot(t, second)
		return s.Waiting == 1 && s.Servers[0].SlotsInUse == 1 && s.Servers[0].TokensReserved == 410
	})
	select {
	case <-pending:
		t.Fatal("the second gateway got a slot on a server the first one had filled")
	case <-time.After(5 * every):
	}

	held.Release(admission.Result{})
	if got := <-pending; got.err != nil {
		t.Fatalf("after the first gateway released: %v", got.err)
	}
}

func TestAGatewayThatHasJustStartedShowsTheSlotsOthersHold(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	admit(t, gateway(t, rdb, servers, time.Hour), "r1")

	// No renewal and no request happens at the new gateway during the test.
	started := gatewayRenewing(t, rdb, servers, time.Hour, time.Hour)
	eventually(t, "the new gateway shows the slot", func() bool {
		return snapshot(t, started).Servers[0].SlotsInUse == 1
	})
}

func TestACrashedGatewaysSlotsFreeThemselvesWhenTheLeaseRunsOut(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}
	crashing, survivor := gateway(t, rdb, servers, leaseTTL), gateway(t, rdb, servers, leaseTTL)

	admit(t, crashing, "r1")
	// A crash: the gateway stops without releasing anything. Close is the
	// same thing as far as Redis can tell, because it stops the renewals.
	_ = crashing.Close()
	crashed := time.Now()

	got := <-admitAsync(survivor, "r2")
	if got.err != nil {
		t.Fatalf("the crashed gateway's slot never came free: %v", got.err)
	}
	if waited := time.Since(crashed); waited < leaseTTL/2 {
		t.Fatalf("the slot came free after %v, before the %v lease could have run out", waited, leaseTTL)
	}
}

func TestAReleaseReachesRedisAtOnceNotAtTheNextRenewal(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}
	line := gatewayRenewing(t, rdb, servers, time.Hour, time.Hour) // no renewal happens during the test
	inRedis := func() int {
		others, _, err := redisstore.NewSlots(rdb, time.Hour).Sync(context.Background(), "watcher", nil, nil)
		if err != nil {
			t.Fatalf("watcher: %v", err)
		}
		return others["a"].Slots
	}

	held := admit(t, line, "r1")
	if got := inRedis(); got != 1 {
		t.Fatalf("Redis shows %d slots held straight after a grant, want 1", got)
	}
	held.Release(admission.Result{})
	eventually(t, "Redis shows the slot free", func() bool { return inRedis() == 0 })
}

func TestARequestWaitingAtOneGatewayGetsASlotTheOtherGivesBackWithoutWaitingForARenewal(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}
	// Neither gateway renews during the test. So the only way the second
	// one can hear that the slot is free is by asking because somebody is
	// waiting for it.
	first := gatewayRenewing(t, rdb, servers, time.Hour, time.Hour)
	second := gatewayRenewing(t, rdb, servers, time.Hour, time.Hour)

	held := admit(t, first, "r1")
	pending := admitAsync(second, "r2")
	eventually(t, "the second gateway's request waits for the first one's slot", func() bool {
		s := snapshot(t, second)
		return s.Waiting == 1 && s.Servers[0].SlotsInUse == 1
	})
	held.Release(admission.Result{})
	select {
	case got := <-pending:
		if got.err != nil {
			t.Fatal(got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("two seconds after the first gateway gave its slot back, the request at the second one is still waiting")
	}
}

// lossy is a ledger that loses the answer to one call when told to. That
// is not an outage: Redis is there, and the next call would get through.
// Told that Redis is down, it loses every answer. It counts the calls.
type lossy struct {
	admission.Ledger
	loseNext atomic.Bool
	down     atomic.Bool
	calls    atomic.Int64
}

func (l *lossy) Sync(ctx context.Context, g admission.GatewayID, held []admission.Held, take *admission.Take) (map[core.ServerID]admission.Usage, bool, error) {
	l.calls.Add(1)
	if l.down.Load() || l.loseNext.CompareAndSwap(true, false) {
		return nil, false, errors.New("the answer was lost")
	}
	return l.Ledger.Sync(ctx, g, held, take)
}

func TestOneLostAnswerFromRedisDoesNotLeaveAGatewayOnItsOwnCountUntilItsNextRenewal(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	// Neither gateway renews during the test. So a gateway that has
	// lost touch with Redis gets back in step only by asking again of
	// its own accord.
	first := gatewayRenewing(t, rdb, servers, time.Hour, time.Hour)
	ledger := &lossy{Ledger: redisstore.NewSlots(rdb, time.Hour)}
	second := admission.NewShared(registry.Static(servers), policy, ledger, time.Hour, quiet)
	t.Cleanup(func() { _ = second.Close() })
	inRedis := func() int {
		others, _, err := redisstore.NewSlots(rdb, time.Hour).Sync(context.Background(), "watcher", nil, nil)
		if err != nil {
			t.Fatalf("watcher: %v", err)
		}
		return others["a"].Slots
	}

	admit(t, first, "r1")
	// The second gateway loses one answer, and so takes the server's
	// other slot on its own count, as it would in an outage.
	ledger.loseNext.Store(true)
	admit(t, second, "r2")
	eventually(t, "Redis shows both slots, the second gateway's too", func() bool { return inRedis() == 2 })

	pending := admitAsync(first, "r3")
	eventually(t, "a third request waits at the first gateway, which counts both slots as taken", func() bool {
		s := snapshot(t, first)
		return s.Waiting == 1 && s.Servers[0].SlotsInUse == 2
	})
	select {
	case got := <-pending:
		t.Fatalf("a third request was let onto a server with 2 slots, both in use (err: %v)", got.err)
	default:
	}
}

func TestSlotsAreBackInRedisWithinOneRenewalAfterRedisLosesItsMemory(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}
	const renewal = 100 * time.Millisecond
	line := gatewayRenewing(t, rdb, servers, time.Hour, renewal)
	inRedis := func() int {
		others, _, err := redisstore.NewSlots(rdb, time.Hour).Sync(context.Background(), "watcher", nil, nil)
		if err != nil {
			t.Fatalf("watcher: %v", err)
		}
		return others["a"].Slots
	}
	admit(t, line, "r1")
	if got := inRedis(); got != 1 {
		t.Fatalf("Redis shows %d slots held straight after a grant, want 1", got)
	}

	// A Redis that restarts without persistence comes back empty, and can
	// do so between two of the gateway's calls, so the gateway never sees
	// it down. Until the gateway's next renewal, Redis does not know the
	// slot is taken, and another gateway could be given it. This states
	// how long that window is: one renewal, a fifth of the lease.
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	forgot := time.Now()
	if got := inRedis(); got != 0 {
		t.Fatalf("Redis shows %d slots straight after losing its memory, want 0", got)
	}
	eventually(t, "Redis shows the slot again", func() bool { return inRedis() == 1 })
	if took := time.Since(forgot); took > 3*renewal {
		t.Fatalf("the slot was back in Redis after %v, want within about one renewal of %v", took, renewal)
	}
}

func TestTwoGatewaysUnderLoadNeverOverfillAServer(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{
		{ID: "a", URL: "http://a", Slots: 3, CacheTokens: 2000},
		{ID: "b", URL: "http://b", Slots: 2, CacheTokens: 1000},
	}
	lines := []*admission.Line{gateway(t, rdb, servers, 5*time.Second), gateway(t, rdb, servers, 5*time.Second)}
	// The watcher reads Redis as a third gateway that holds nothing, so
	// what it is told the others hold is everything.
	total := func() map[core.ServerID]admission.Usage {
		others, _, err := redisstore.NewSlots(rdb, 5*time.Second).Sync(context.Background(), "watcher", nil, nil)
		if err != nil {
			t.Errorf("watcher: %v", err)
		}
		return others
	}

	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, s := range servers {
				if u := total()[s.ID]; u.Slots > s.Slots || u.Tokens > s.CacheTokens*9/10 {
					t.Errorf("server %s over its limits in Redis: %+v", s.ID, u)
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
			rng := rand.New(rand.NewPCG(uint64(g), 11))
			for range 40 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rng.IntN(20))*time.Millisecond)
				l, err := lines[g%2].Admit(ctx, request("load", 1+rng.IntN(600)))
				cancel()
				if err != nil {
					continue
				}
				time.Sleep(time.Duration(rng.IntN(500)) * time.Microsecond)
				l.Release(admission.Result{})
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-watched
	eventually(t, "Redis shows every slot free", func() bool { return len(total()) == 0 })
}

func TestTheGatewayKeepsServingWhileRedisIsDownAndCatchesUpAfter(t *testing.T) {
	direct := redistest.ClientDB(t, 2)
	link := newCuttableLink(t, direct.Options().Addr)
	opts := *direct.Options()
	opts.Addr = link.addr()
	viaLink := redis.NewClient(&opts)
	t.Cleanup(func() { _ = viaLink.Close() })

	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	line := gateway(t, viaLink, servers, 5*time.Second)
	inRedis := func() admission.Usage {
		others, _, err := redisstore.NewSlots(direct, 5*time.Second).Sync(context.Background(), "watcher", nil, nil)
		if err != nil {
			t.Fatalf("watcher: %v", err)
		}
		return others["a"]
	}

	before := admit(t, line, "before")
	eventually(t, "Redis has the first slot", func() bool { return inRedis().Slots == 1 })

	link.cut()
	during := admit(t, line, "during") // served from the gateway's own counts
	before.Release(admission.Result{})
	if s := snapshot(t, line); s.Servers[0].SlotsInUse > 2 {
		t.Fatalf("the gateway lost count of its own slots while Redis was down: %+v", s)
	}
	// With Redis gone the gateway still knows the server is full.
	admit(t, line, "during-2")
	full := admitAsync(line, "must-wait")
	eventually(t, "a third request waits", func() bool { return snapshot(t, line).Waiting == 1 })

	link.restore()
	// Redis missed one release and two grants. It is told the lot.
	eventually(t, "Redis catches up", func() bool { return inRedis() == admission.Usage{Slots: 2, Tokens: 220} })
	during.Release(admission.Result{})
	if got := <-full; got.err != nil {
		t.Fatalf("waiting request after Redis came back: %v", got.err)
	}
}

func TestARedisThatNeverAnswersFailsACallWithinItsTimeLimit(t *testing.T) {
	// A listener that accepts connections and then says nothing, like a
	// frozen Redis or a network that drops packets.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	rdb, err := redisstore.Connect("redis://" + ln.Addr().String() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err = redisstore.NewSlots(rdb, time.Minute).Sync(ctx, "gw", nil, nil)
	if err == nil {
		t.Fatal("Sync reported success against a Redis that never answers")
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Sync took %v to give up; the caller allowed 300ms", took)
	}
}

func TestDeadLettersAreKeptInARedisStream(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	ctx := context.Background()
	store := redisstore.DeadLetters{Redis: rdb, Log: quiet}
	failedAt := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	for _, id := range []admission.RequestID{"req_1", "req_2"} {
		err := store.Add(ctx, admission.DeadLetter{
			Request: admission.Request{
				ID: id, Attempt: 3, Model: "m", PromptTokens: 42,
				Source: core.Source{Name: "swarm", Priority: core.Background},
			},
			Reason:   "it answered 500",
			FailedAt: failedAt,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := rdb.XRange(ctx, "gateway:dead_letters", "-", "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("stream holds %d dead letters, want 2", len(got))
	}
	want := map[string]any{
		"request_id": "req_2", "source": "swarm", "priority": "background", "model": "m",
		"attempts": "3", "prompt_tokens": "42", "reason": "it answered 500", "failed_at": "2026-12-28T04:00:00Z",
	}
	for k, v := range want {
		if got[1].Values[k] != v {
			t.Errorf("dead letter field %s = %v, want %v", k, got[1].Values[k], v)
		}
	}
}

func TestADeadLetterIsStillLoggedWhenRedisIsDown(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1}) // nothing listens there
	t.Cleanup(func() { _ = rdb.Close() })
	var logged logSink
	store := redisstore.DeadLetters{Redis: rdb, Log: slog.New(slog.NewTextHandler(&logged, nil))}
	err := store.Add(context.Background(), admission.DeadLetter{Request: admission.Request{ID: "req_lost"}, Reason: "it answered 500"})
	if err == nil {
		t.Fatal("Add reported success with Redis down")
	}
	if got := logged.String(); !strings.Contains(got, "req_lost") || !strings.Contains(got, "it answered 500") {
		t.Fatalf("the dead letter is not in the log: %q", got)
	}
}

// ---- helpers ----

func request(id admission.RequestID, promptTokens int) admission.Request {
	return admission.Request{
		ID: id, Attempt: 1, Model: "m", PromptTokens: promptTokens,
		Source: core.Source{Name: "test", Priority: core.Interactive},
	}
}

func admit(t *testing.T, a admission.Admitter, id admission.RequestID) admission.Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l, err := a.Admit(ctx, request(id, 10))
	if err != nil {
		t.Fatalf("Admit(%s): %v", id, err)
	}
	return l
}

type admitted struct {
	lease admission.Lease
	err   error
}

func admitAsync(a admission.Admitter, id admission.RequestID) <-chan admitted {
	ch := make(chan admitted, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l, err := a.Admit(ctx, request(id, 10))
		ch <- admitted{l, err}
	}()
	return ch
}

func snapshot(t *testing.T, a admission.Admitter) admission.Snapshot {
	t.Helper()
	s, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

type logSink struct {
	mu  sync.Mutex
	buf []byte
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	return len(p), nil
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf)
}

// cuttableLink stands between a gateway and Redis so that a test can take
// Redis away and bring it back. While cut, connections are refused and the
// ones already open are closed, which is what a stopped Redis looks like.
type cuttableLink struct {
	t      *testing.T
	target string
	listen string

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]bool
}

func newCuttableLink(t *testing.T, target string) *cuttableLink {
	t.Helper()
	l := &cuttableLink{t: t, target: target, conns: make(map[net.Conn]bool)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.listen = ln.Addr().String()
	l.serve(ln)
	t.Cleanup(l.cut)
	return l
}

func (l *cuttableLink) addr() string { return l.listen }

func (l *cuttableLink) serve(ln net.Listener) {
	l.mu.Lock()
	l.ln = ln
	l.mu.Unlock()
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", l.target)
			if err != nil {
				_ = client.Close()
				continue
			}
			l.mu.Lock()
			l.conns[client], l.conns[server] = true, true
			l.mu.Unlock()
			go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
			go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
		}
	}()
}

func (l *cuttableLink) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ln != nil {
		_ = l.ln.Close()
		l.ln = nil
	}
	for c := range l.conns {
		_ = c.Close()
	}
	l.conns = make(map[net.Conn]bool)
}

func (l *cuttableLink) restore() {
	l.t.Helper()
	ln, err := net.Listen("tcp", l.listen)
	if err != nil {
		l.t.Fatalf("restore the link to Redis: %v", err)
	}
	l.serve(ln)
}

// The other side of asking again after a lost answer: in a real outage the
// second ask fails too, and then the gateway must leave Redis alone until
// its next renewal. Asking at every look, ten times a second, fills the
// log with one failed connection after another for as long as Redis is
// away.
func TestAGatewayThatCannotReachRedisAsksAgainOnceAndThenWaitsForItsNextRenewal(t *testing.T) {
	rdb := redistest.ClientDB(t, 2)
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	ledger := &lossy{Ledger: redisstore.NewSlots(rdb, time.Hour)}
	ledger.down.Store(true)
	// No renewal during the test, so every call counted is the gateway
	// asking of its own accord.
	alone := admission.NewShared(registry.Static(servers), policy, ledger, time.Hour, quiet)
	t.Cleanup(func() { _ = alone.Close() })

	admit(t, alone, "r1") // served from the gateway's own count
	eventually(t, "the gateway has asked Redis a second time", func() bool { return ledger.calls.Load() >= 2 })
	time.Sleep(600 * time.Millisecond) // six more looks at the line
	if n := ledger.calls.Load(); n != 2 {
		t.Fatalf("the gateway asked an unreachable Redis %d times in under a second, want 2: the call that failed and one more", n)
	}
}
