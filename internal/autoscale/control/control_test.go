package control_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/auth"
	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/gateway"
	"github.com/alanyangrice/agentgate/internal/metrics"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/alanyangrice/agentgate/internal/registry"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

// These tests run a real gateway in this process and real fake model
// servers as processes of their own, started and stopped by the autoscaler
// under test. Times are short so that a quiet period passes in a second.

const (
	gatewayKey = "test-laptop-key"
	serverKey  = "test-server-key"
	// startupDelay is how long a fake server says "not ready" after it
	// starts. It stands for loading the model.
	startupDelay = 300 * time.Millisecond
	quiet        = time.Second
	activeFor    = time.Second
	// emptyFor is how long a draining server must be seen empty before
	// it is stopped.
	emptyFor = 500 * time.Millisecond
)

// fakeserver is the path of the fake model server, built once.
var fakeserver string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "control-test-")
	if err != nil {
		log.Fatal(err)
	}
	fakeserver = filepath.Join(dir, "fakeserver")
	if out, err := exec.Command("go", "build", "-o", fakeserver, "github.com/alanyangrice/agentgate/cmd/fakeserver").CombinedOutput(); err != nil {
		log.Fatalf("build the fake server: %v\n%s", err, out)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// world is one gateway, a pool of two fake servers that are not running,
// and what an autoscaler needs to be made.
type world struct {
	gateway *httptest.Server
	pool    *pool.Local
	dir     string // the pool's directory
	ids     []core.ServerID
	cfg     autoscale.Config
	opt     control.Options
}

// start builds a world. key is the registration key the fake servers are
// given: with a wrong one they run and the gateway never lists them.
func start(t *testing.T, key string) *world {
	t.Helper()
	keys, err := auth.NewKeyring(map[string]core.Source{gatewayKey: {Name: "laptop", Priority: core.Interactive}})
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	live := registry.NewLive(nil, registry.Limits{DropAfter: 500 * time.Millisecond}, silent)
	// A request that finds no server waits for one, as it has to when
	// every server is stopped while nothing runs.
	line := admission.NewMemory(live, admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 20 * time.Second})
	w := &world{ids: []core.ServerID{"fake-1", "fake-2"}}
	w.gateway = httptest.NewUnstartedServer(gateway.New(gateway.Deps{
		Keys: keys, Admitter: line, DeadLetters: discard{}, Estimator: tokens.Rough{},
		Metrics: metrics.New(reg), Gatherer: reg, Heartbeats: live.Handler(serverKey), Servers: live,
		Models: []string{"fake-model"}, MaxBodyBytes: 1 << 20, Upstream: &http.Client{},
		RetryBackoff: 10 * time.Millisecond, Log: silent,
	}))
	w.gateway.Config.ErrorLog = log.New(io.Discard, "", 0)
	w.gateway.Start()

	ports := map[core.ServerID]int{}
	for _, id := range w.ids {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ports[id] = l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
	}
	command := func(id core.ServerID) *exec.Cmd {
		addr := fmt.Sprintf("127.0.0.1:%d", ports[id])
		return exec.Command(fakeserver, "-addr", addr, "-url", "http://"+addr, "-id", string(id),
			"-register", w.gateway.URL, "-server-key", key, "-heartbeat", "50ms",
			"-startup-delay", startupDelay.String(), "-slots", "2", "-cache-tokens", "10000",
			"-reply-tokens", "5", "-tokens-per-second", "0")
	}
	w.dir = t.TempDir()
	if w.pool, err = pool.NewLocal(w.dir, w.ids, command, time.Second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range w.ids {
			_ = w.pool.Stop(id)
		}
		w.gateway.CloseClientConnections()
		w.gateway.Close()
		_ = line.Close()
	})

	limits, err := autoscale.NewLimits(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	w.cfg = autoscale.Config{
		Limits: limits, Setting: autoscale.Balanced, Shape: autoscale.Shape{Slots: 2, Cache: 10_000},
		Quiet: quiet, DrainDeadline: 2 * time.Second, PricePerHour: 3.36, ReadSpeed: 7000,
	}
	w.opt = control.Options{ActiveFor: activeFor, Startup: startupDelay, StartTimeout: 5 * time.Second, Service: time.Second, EmptyFor: emptyFor}
	return w
}

type discard struct{}

func (discard) Add(context.Context, admission.DeadLetter) error { return nil }

// autoscaler returns a controller for the world that reads the given
// gateways, or the world's own when none is given.
func (w *world) autoscaler(t *testing.T, lease *leader.Lease, gateways ...string) *control.Controller {
	t.Helper()
	if len(gateways) == 0 {
		gateways = []string{w.gateway.URL}
	}
	var gs []control.Gateway
	for _, url := range gateways {
		gs = append(gs, control.Gateway{URL: url, Key: gatewayKey})
	}
	c, err := control.New(w.cfg, autoscale.Forecast{}, w.opt, w.pool, gs, lease, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// running is how many of the pool's servers have a process.
func (w *world) running(t *testing.T) int {
	t.Helper()
	machines, err := w.pool.List()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range machines {
		if m.Running {
			n++
		}
	}
	return n
}

// ask sends one chat request for the conversation named by topic, and
// reports the status and the body when the reply is over.
func (w *world) ask(t *testing.T, topic string) <-chan string {
	// A request still waiting when the test ends is called off, so that
	// the gateway can be closed.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	out := make(chan string, 1)
	go func() {
		body := `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"` + topic + `"}]}`
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, w.gateway.URL+"/v1/chat/completions", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+gatewayKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- "error: " + err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		page, _ := io.ReadAll(resp.Body)
		out <- fmt.Sprintf("%d %s", resp.StatusCode, page)
	}()
	return out
}

// look is how often the tests make the autoscaler look.
const look = 50 * time.Millisecond

// until makes the autoscaler look again and again until ok says the last
// look shows what the test is waiting for. It returns every step taken on
// the way, in order, as "step server".
func until(t *testing.T, c *control.Controller, what string, limit time.Duration, ok func(control.Status) bool) []string {
	t.Helper()
	var steps []string
	deadline := time.Now().Add(limit)
	for {
		st := c.Step(context.Background(), time.Now())
		for _, s := range st.Steps {
			if s.Error == "" {
				steps = append(steps, s.Step+" "+string(s.Server))
			}
		}
		if ok(st) {
			return steps
		}
		if time.Now().After(deadline) {
			t.Fatalf("gave up after %v waiting until %s; the last look was %+v", limit, what, st)
		}
		time.Sleep(look)
	}
}

// whole fails the test unless the reply arrives, complete, within limit.
func whole(t *testing.T, reply <-chan string, limit time.Duration) {
	t.Helper()
	select {
	case got := <-reply:
		if !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "[DONE]") {
			t.Fatalf("the reply is %q, want a whole streamed reply", got)
		}
	case <-time.After(limit):
		t.Fatalf("no reply after %v", limit)
	}
}

func count(steps []string, prefix string) int {
	n := 0
	for _, s := range steps {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func state(st control.Status, id core.ServerID) string {
	for _, s := range st.Servers {
		if s.ID == id {
			return s.State
		}
	}
	return "unknown"
}

func TestNothingRunsUntilSomeoneAsksAndThenTheRequestIsAnswered(t *testing.T) {
	w := start(t, serverKey)
	c := w.autoscaler(t, nil)

	// Nobody is asking. A second of looking starts nothing.
	end := time.Now().Add(time.Second)
	steps := until(t, c, "a second has passed", 3*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if len(steps) != 0 || w.running(t) != 0 {
		t.Fatalf("with nobody asking, the steps were %v and %d servers run; want none", steps, w.running(t))
	}

	reply := w.ask(t, "fix the parser")
	steps = until(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool {
		return state(st, "fake-1") == "ready" || state(st, "fake-2") == "ready"
	})
	whole(t, reply, 10*time.Second)
	if count(steps, "start") != 1 || w.running(t) != 1 {
		t.Errorf("for one small conversation the steps were %v and %d servers run; want one start and one server", steps, w.running(t))
	}
}

func TestAServerWithNothingToDoIsDrainedAndThenStopped(t *testing.T) {
	w := start(t, serverKey)
	c := w.autoscaler(t, nil)
	asked := time.Now()
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool {
		return st.Want == 1 && w.running(t) == 1 && state(st, "fake-1") == "ready"
	})
	whole(t, reply, 10*time.Second)

	var drained, stopped time.Time
	steps := until(t, c, "every server is stopped", 15*time.Second, func(st control.Status) bool {
		for _, s := range st.Steps {
			switch {
			case s.Step == "drain" && drained.IsZero():
				drained = time.Now()
			case s.Step == "stop":
				stopped = time.Now()
			}
		}
		return w.running(t) == 0
	})
	// The agent counts as active for a second after its request arrived,
	// and the quiet period is a second more. Nothing may go before both
	// are over.
	if gone := time.Since(asked); gone < activeFor+quiet {
		t.Errorf("the server was stopped %v after the last request arrived, want no sooner than %v", gone, activeFor+quiet)
	}
	// It is drained first and stopped only then, so that a reply still
	// running would have been left to finish.
	if len(steps) < 2 || steps[0] != "drain fake-1" || steps[len(steps)-1] != "stop fake-1" || count(steps, "start") != 0 {
		t.Errorf("the steps were %v, want fake-1 drained first and stopped last, and nothing started", steps)
	}
	// One look that shows nothing running is not proof that the server
	// is empty, so it is watched for a while before it is stopped.
	if watched := stopped.Sub(drained); watched < emptyFor {
		t.Errorf("the server was stopped %v after it was told to drain, want it seen empty for %v first", watched, emptyFor)
	}
	// And it stays stopped.
	end := time.Now().Add(500 * time.Millisecond)
	if more := until(t, c, "half a second more", 3*time.Second, func(control.Status) bool { return time.Now().After(end) }); len(more) != 0 {
		t.Errorf("after everything was stopped the autoscaler still took the steps %v", more)
	}
}

func TestWhenAGatewayDoesNotAnswerNothingIsChanged(t *testing.T) {
	w := start(t, serverKey)
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)

	// A second autoscaler is told of a gateway that is not there, beside
	// the real one. To it the counts are missing, and missing counts must
	// not look like "nothing is happening".
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	blind := w.autoscaler(t, nil, w.gateway.URL, dead.URL)
	end := time.Now().Add(activeFor + quiet + 2*time.Second)
	var last control.Status
	steps := until(t, blind, "long past the quiet period", 10*time.Second, func(st control.Status) bool { last = st; return time.Now().After(end) })
	if len(steps) != 0 || w.running(t) != 1 {
		t.Fatalf("with one gateway not answering, the steps were %v and %d servers run; want no step and the one server left on", steps, w.running(t))
	}
	if !last.Stale || last.Problem == "" {
		t.Errorf("the operator's view shows stale=%v problem=%q, want stale and the gateway named", last.Stale, last.Problem)
	}
}

func TestAServerThatNeverRegistersIsStoppedAndStartedAgain(t *testing.T) {
	// The servers are given the wrong key, so they run and the gateway
	// never lists them. That stands for a machine that boots and whose
	// model never loads.
	w := start(t, "wrong-key")
	w.opt.StartTimeout = time.Second
	c := w.autoscaler(t, nil)
	w.ask(t, "fix the parser")

	began := time.Now()
	gaveUp := func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Step == "stop a server that did not start" {
				return true
			}
		}
		return false
	}
	steps := until(t, c, "the server that did not start is stopped", 10*time.Second, gaveUp)
	if waited := time.Since(began); waited < time.Second {
		t.Errorf("the server was given up on after %v, want it given the whole second", waited)
	}
	// One start, then nothing until it is given up on. The request is
	// still waiting, so the same look starts a server again.
	want := []string{"start fake-1", "stop a server that did not start fake-1", "start fake-1"}
	if strings.Join(steps, ", ") != strings.Join(want, ", ") {
		t.Errorf("the steps were %v, want %v", steps, want)
	}
	if w.running(t) != 1 {
		t.Errorf("%d servers run after the second start, want 1", w.running(t))
	}
}

func TestAtTheSpendingCapEveryServerIsStoppedThoughAgentsAreActive(t *testing.T) {
	w := start(t, serverKey)
	// One server costs a dollar a second here, and two dollars may be
	// spent.
	w.cfg.PricePerHour, w.cfg.SpendingCap = 3600, 2
	w.opt.ActiveFor = time.Minute
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)

	var last control.Status
	until(t, c, "every server is stopped", 15*time.Second, func(st control.Status) bool { last = st; return w.running(t) == 0 })
	if last.Reason != autoscale.CapReached.String() || last.Agents != 1 {
		t.Errorf("the servers were stopped for %q with %d active agents, want the spending cap with the agent still active", last.Reason, last.Agents)
	}
	// The bill stops where the servers do: two dollars, and what one
	// server cost while it drained.
	if last.Spent < 2 || last.Spent > 5 {
		t.Errorf("$%.2f was spent, want the cap of $2 and no more than the drain on top", last.Spent)
	}
	end := time.Now().Add(500 * time.Millisecond)
	if more := until(t, c, "half a second more", 3*time.Second, func(control.Status) bool { return time.Now().After(end) }); len(more) != 0 {
		t.Errorf("at the cap the autoscaler still took the steps %v", more)
	}
}

func TestAServerBeingDrainedIsPutBackWhenWorkReturns(t *testing.T) {
	w := start(t, serverKey)
	// The drained server is watched for a long time before it would be
	// stopped, so that the next request finds it still draining.
	w.opt.EmptyFor = 30 * time.Second
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)
	until(t, c, "the server is draining", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "draining" })

	// A draining server is given no new request, so this one waits in
	// line until the autoscaler puts the server back.
	reply = w.ask(t, "now fix the lexer")
	steps := until(t, c, "the server is ready again", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)
	if strings.Join(steps, ", ") != "resume fake-1" || w.running(t) != 1 {
		t.Errorf("the steps were %v and %d servers run; want the draining server resumed and nothing started or stopped", steps, w.running(t))
	}
}

func TestOfTwoAutoscalersOnlyOneActsAndTheOtherTakesOverWhenItLetsGo(t *testing.T) {
	rdb := redistest.ClientDB(t, 5)
	w := start(t, serverKey)
	claim := func(name string) *leader.Lease {
		id, err := leader.ParseID(name)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := leader.New(rdb, id, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	one, two := claim("one"), claim("two")
	first := w.autoscaler(t, one)
	// To the second, an agent stays active for a minute, so it removes
	// nothing while it has the claim.
	w.opt.ActiveFor = time.Minute
	second := w.autoscaler(t, two)
	// both makes the two look, one after the other, until ok says so of
	// the one that acts. It returns the steps each of them took.
	both := func(acts, stands *control.Controller, what string, ok func(control.Status) bool) (acted, stood []string) {
		acted = until(t, acts, what, 15*time.Second, func(st control.Status) bool {
			other := stands.Step(context.Background(), time.Now())
			if !st.Acting || other.Acting {
				t.Fatalf("while %s: the one with the claim has acting=%v and the other acting=%v", what, st.Acting, other.Acting)
			}
			for _, s := range other.Steps {
				stood = append(stood, s.Step)
			}
			return ok(st)
		})
		return acted, stood
	}

	// Both see the same request waiting. Only the first may act.
	reply := w.ask(t, "fix the parser")
	acted, stood := both(first, second, "a server is ready", func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)
	if count(acted, "start") != 1 || len(stood) != 0 || w.running(t) != 1 {
		t.Fatalf("the first took the steps %v and the second %v, and %d servers run; want one start by the first and nothing by the second", acted, stood, w.running(t))
	}

	// The first lets go, as it does when it is shut down. The second
	// takes over at its next look, and the server is left running.
	if err := one.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(activeFor + quiet + time.Second)
	acted, stood = both(second, first, "the second has had the claim for a while", func(control.Status) bool { return time.Now().After(end) })
	if len(acted) != 0 || len(stood) != 0 || w.running(t) != 1 {
		t.Fatalf("with the claim handed over, the second took the steps %v and the first %v, and %d servers run; want no step and the server left on", acted, stood, w.running(t))
	}

	// The first gets the claim back. To it the agent went quiet long
	// ago, but it has not been watching, so it removes nothing until it
	// has seen a whole quiet period again.
	if err := two.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	back := time.Now()
	var drained time.Time
	acted, stood = both(first, second, "the first has stopped the idle server", func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Step == "drain" && drained.IsZero() {
				drained = time.Now()
			}
		}
		return w.running(t) == 0
	})
	if waited := drained.Sub(back); waited < quiet {
		t.Errorf("the first drained a server %v after getting the claim back, want no sooner than a quiet period of %v", waited, quiet)
	}
	if count(acted, "start") != 0 || len(stood) != 0 {
		t.Errorf("the first took the steps %v and the second %v, want nothing started and nothing by the second", acted, stood)
	}
}

// canned is a gateway that always gives the same two answers.
func canned(t *testing.T, line admission.Snapshot, servers ...control.ServerView) string {
	t.Helper()
	return scripted(t, func() admission.Snapshot { return line }, servers...)
}

// scripted is a gateway whose waiting line is whatever line returns when
// it is asked.
func scripted(t *testing.T, line func() admission.Snapshot, servers ...control.ServerView) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/admission", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(line()) })
	mux.HandleFunc("GET /debug/servers", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"servers": servers})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s.URL
}

func TestTwoGatewaysAreAddedUp(t *testing.T) {
	// The server is a process that does nothing. What it is doing is
	// whatever the two gateways below say.
	drains := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		drains <- r.Method + " " + r.URL.Path + " " + string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ids := []core.ServerID{"fake-1", "fake-2"}
	p, err := pool.NewLocal(t.TempDir(), ids, func(core.ServerID) *exec.Cmd { return exec.Command("sleep", "60") }, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = p.Stop(id)
		}
	})
	if err := p.Start("fake-1"); err != nil {
		t.Fatal(err)
	}

	listed := func(state registry.State, running int) control.ServerView {
		return control.ServerView{Status: registry.Status{ID: "fake-1", URL: server.URL, Slots: 2, CacheTokens: 10_000, State: state}, Running: running}
	}
	// One gateway has heard that the server is draining and the other
	// has not yet. Each has its own requests and its own agents.
	a := canned(t, admission.Snapshot{
		Waiting: 2, LongestWaitSeconds: 1.5,
		Conversations: []admission.ConversationSeen{{ID: 7, PromptTokens: 1_000, SecondsSinceSeen: 0.1}},
	}, listed(registry.Draining, 1))
	b := canned(t, admission.Snapshot{
		Waiting: 1, LongestWaitSeconds: 4,
		Conversations: []admission.ConversationSeen{{ID: 9, PromptTokens: 2_000, SecondsSinceSeen: 0.2}},
	}, listed(registry.Serving, 2))

	limits, err := autoscale.NewLimits(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	cfg := autoscale.Config{Limits: limits, Setting: autoscale.Balanced, Shape: autoscale.Shape{Slots: 2, Cache: 10_000}, Quiet: quiet, DrainDeadline: time.Minute, PricePerHour: 3.36, ReadSpeed: 7000}
	opt := control.Options{ActiveFor: activeFor, Startup: startupDelay, StartTimeout: 5 * time.Second, Service: time.Second, EmptyFor: emptyFor}
	c, err := control.New(cfg, autoscale.Forecast{}, opt, p, []control.Gateway{{URL: a, Key: gatewayKey}, {URL: b, Key: gatewayKey}}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	st := c.Step(context.Background(), time.Now())
	if st.Stale || st.Waiting != 3 || st.Agents != 2 {
		t.Errorf("stale=%v, %d waiting and %d agents; want the two gateways added up to 3 waiting and 2 agents", st.Stale, st.Waiting, st.Agents)
	}
	if len(st.Servers) != 2 || st.Servers[0].State != "draining" || st.Servers[0].Busy != 3 || st.Servers[1].State != "stopped" {
		t.Errorf("the servers are %+v; want fake-1 draining, as the gateway that heard last says, with 3 requests running, and fake-2 stopped", st.Servers)
	}
	// Three requests wait, so the draining server is put back, by
	// telling the server itself at the address it gave the gateways.
	var steps []string
	for _, s := range st.Steps {
		steps = append(steps, s.Step+" "+string(s.Server)+" "+s.Error)
	}
	if len(steps) == 0 || steps[0] != "resume fake-1 " {
		t.Fatalf("the steps were %q, want fake-1 resumed first", steps)
	}
	select {
	case got := <-drains:
		if got != `PUT /fake/drain {"draining":false}` {
			t.Errorf("the server was sent %q, want PUT /fake/drain with draining false", got)
		}
	case <-time.After(time.Second):
		t.Error("the server was sent nothing")
	}
}

// The gateway reports a conversation's latest request at every look. If
// each report were taken for a new request, a conversation that grew and
// then went quiet would soon look as if it had never grown.
func TestTheSameRequestReportedAtEveryLookIsOneRequest(t *testing.T) {
	ids := []core.ServerID{"fake-1", "fake-2"}
	p, err := pool.NewLocal(t.TempDir(), ids, func(core.ServerID) *exec.Cmd { return exec.Command("sleep", "60") }, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = p.Stop(id)
		}
	})
	// One conversation: 4,000 tokens, and 6,000 a second later.
	var size atomic.Int64
	var asked atomic.Pointer[time.Time]
	say := func(tokens int64) {
		now := time.Now()
		size.Store(tokens)
		asked.Store(&now)
	}
	say(4_000)
	gateway := scripted(t, func() admission.Snapshot {
		return admission.Snapshot{Conversations: []admission.ConversationSeen{
			{ID: 7, PromptTokens: int(size.Load()), SecondsSinceSeen: time.Since(*asked.Load()).Seconds()},
		}}
	})

	limits, err := autoscale.NewLimits(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	cfg := autoscale.Config{Limits: limits, Setting: autoscale.Balanced, Shape: autoscale.Shape{Slots: 2, Cache: 10_000}, Quiet: time.Minute, DrainDeadline: time.Minute, PricePerHour: 3.36, ReadSpeed: 7000}
	// A server takes five seconds to start, so the forecast looks five
	// seconds ahead.
	opt := control.Options{ActiveFor: time.Minute, Startup: 5 * time.Second, StartTimeout: time.Minute, Service: time.Second, EmptyFor: emptyFor}
	c, err := control.New(cfg, autoscale.Forecast{}, opt, p, []control.Gateway{{URL: gateway, Key: gatewayKey}}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	if st := c.Step(context.Background(), time.Now()); st.Need != 1 {
		t.Fatalf("one conversation of 4,000 tokens needs %d servers, want 1 (%s)", st.Need, st.Note)
	}
	time.Sleep(1100 * time.Millisecond)
	say(6_000)
	// Growing by about 1,800 tokens a second, it will pass what one
	// server of 10,000 holds before a second one could start.
	if st := c.Step(context.Background(), time.Now()); st.Need != 2 {
		t.Fatalf("a conversation growing fast needs %d servers, want 2 (%s)", st.Need, st.Note)
	}
	// A hundred more looks see the same request. It is still one request,
	// so the conversation is still known to have grown.
	var last control.Status
	for range 100 {
		last = c.Step(context.Background(), time.Now())
	}
	if last.Need != 2 || last.Agents != 1 {
		t.Errorf("after a hundred more looks at the same request, %d servers are needed for %d agents, want 2 for 1 (%s)", last.Need, last.Agents, last.Note)
	}
}
