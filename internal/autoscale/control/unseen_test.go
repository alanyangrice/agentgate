package control_test

// What the autoscaler does about what it cannot see: a gateway that does
// not answer or has just been started again, a time when another autoscaler
// was in charge, and a claim that runs out in the middle of a look.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// front stands between the autoscaler and a gateway's two debug pages. A
// test can make the gateway silent, or make it answer as a gateway does
// that has just been started again: up, and not yet told by any server
// that the server exists.
type front struct {
	*httptest.Server
	mode atomic.Int32
}

const (
	passOn int32 = iota
	silent
	justStarted
)

func newFront(t *testing.T, gateway string) *front {
	t.Helper()
	target, err := url.Parse(gateway)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	f := &front{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch f.mode.Load() {
		case silent:
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		case justStarted:
			if r.URL.Path == "/debug/servers" {
				_, _ = io.WriteString(w, `{"servers":[]}`)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// process is the process number of one of the pool's servers, or 0.
func process(t *testing.T, p *pool.Local, id core.ServerID) int {
	t.Helper()
	machines, err := p.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range machines {
		if m.ID == id {
			return m.PID
		}
	}
	return 0
}

func ready(id core.ServerID) func(control.Status) bool {
	return func(st control.Status) bool { return state(st, id) == "ready" }
}

// served starts a world with one agent that stays active, an autoscaler
// that reads the gateway through a front, and fake-1 ready with the
// agent's request answered.
func served(t *testing.T, change func(*world)) (*world, *front, *control.Controller) {
	t.Helper()
	w := start(t, serverKey)
	w.opt.ActiveFor = time.Minute
	if change != nil {
		change(w)
	}
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
	return w, f, c
}

// The gateway is gone for longer than the limit on a start and comes back.
// The first look that reaches it comes before the server's next heartbeat,
// so the gateway does not list the server yet. The server is healthy and
// an agent is active. It must be left on.
func TestAHealthyServerIsLeftOnThroughAGatewayOutageLongerThanTheStartLimit(t *testing.T) {
	w, f, c := served(t, func(w *world) { w.opt.StartTimeout = time.Second })
	before := process(t, w.pool, "fake-1")

	f.mode.Store(silent)
	end := time.Now().Add(w.opt.StartTimeout + 500*time.Millisecond)
	var last control.Status
	during := until(t, c, "the gateway has been silent for longer than the start limit", 5*time.Second, func(st control.Status) bool { last = st; return time.Now().After(end) })
	if state(last, "fake-1") != "ready" {
		t.Errorf("while the gateway is silent the server is shown as %q, want what it was last seen as, ready", state(last, "fake-1"))
	}

	f.mode.Store(justStarted)
	first := c.Step(context.Background(), time.Now())
	f.mode.Store(passOn)
	until(t, c, "the server is ready again", 10*time.Second, ready("fake-1"))

	if now := process(t, w.pool, "fake-1"); now != before || len(first.Steps) != 0 || len(during) != 0 {
		t.Fatalf("the healthy server was process %d before the outage and is process %d after; the steps while the gateway was silent were %v, and at the first look that reached it again %+v; want it left alone", before, now, during, first.Steps)
	}
}

// A server is started, and the gateway goes silent for longer than the
// limit on a start before it has listed the server. When the gateway
// answers again it has just been started itself and lists nothing. The
// time the gateway was away says nothing about the server, so the server
// is given the limit again.
func TestAServerThatWasStartingWhenTheGatewayWentSilentIsGivenTheStartLimitAgain(t *testing.T) {
	w := start(t, serverKey)
	w.opt.ActiveFor, w.opt.StartTimeout = time.Minute, time.Second
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "a server is started", 10*time.Second, func(control.Status) bool { return w.running(t) == 1 })
	before := process(t, w.pool, "fake-1")

	f.mode.Store(silent)
	end := time.Now().Add(w.opt.StartTimeout + 500*time.Millisecond)
	during := until(t, c, "the gateway has been silent for longer than the start limit", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	f.mode.Store(justStarted)
	first := c.Step(context.Background(), time.Now())
	f.mode.Store(passOn)
	until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)

	if now := process(t, w.pool, "fake-1"); now != before || len(first.Steps) != 0 || len(during) != 0 {
		t.Fatalf("the server was process %d and is process %d; the steps while the gateway was silent were %v, and at the first look that reached it again %+v; want it left to start", before, now, during, first.Steps)
	}
}

// A server that was serving, and that no gateway has listed for the limit
// on a start although every gateway answers, is running and of no use. It
// is stopped, and since the agent is still active one is started again.
// The limit is counted from the first look that did not find it listed.
func TestAServerNoGatewayHearsAnyMoreIsStoppedAfterTheStartLimit(t *testing.T) {
	w, f, c := served(t, func(w *world) { w.opt.StartTimeout = time.Second })
	before := process(t, w.pool, "fake-1")

	f.mode.Store(justStarted)
	lost := time.Now()
	steps := until(t, c, "the server nobody hears is replaced", 10*time.Second, func(control.Status) bool {
		now := process(t, w.pool, "fake-1")
		return now != 0 && now != before
	})
	want := []string{"stop a server that did not start fake-1", "start fake-1"}
	if took := time.Since(lost); took < w.opt.StartTimeout || strings.Join(steps, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the steps were %v after %v; want %v, no sooner than the limit of %v", steps, took.Round(time.Millisecond), want, w.opt.StartTimeout)
	}
}

// The startup time handed to the decision must come from servers that
// started. A gateway that is silent for a moment, or is started again,
// does not make a server start, and neither does putting a draining server
// back in service.
func TestTheStartupTimeIsLearnedOnlyFromServersThatStarted(t *testing.T) {
	for name, away := range map[string]struct {
		mode  int32
		looks int
		gap   time.Duration
	}{
		"the gateway is started again five times, each time found up one look before the server's heartbeat": {justStarted, 5, 0},
		"the gateway is silent once for two seconds":                                                         {silent, 1, 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			// The configured guess is far from the truth, so that a
			// start that was timed shows.
			_, f, c := served(t, func(w *world) { w.opt.Startup, w.opt.StartTimeout = 20*time.Second, time.Minute })
			before := c.Status().StartupSeconds
			// The fake server says "not ready" for startupDelay. The
			// time is taken from look to look, and a look reads the
			// gateway some time after its own time, so a start can be
			// timed short of that: by more than a look on a busy
			// machine. Half the delay is far from both zero and the
			// configured guess.
			if before < startupDelay.Seconds()/2 || before > 5 {
				t.Fatalf("after one start the startup time is %.3f s; want what the start took, about %v, and not the configured 20 s", before, startupDelay)
			}
			for range away.looks {
				f.mode.Store(away.mode)
				c.Step(context.Background(), time.Now())
				time.Sleep(away.gap)
				f.mode.Store(passOn)
				until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
			}
			if after := c.Status().StartupSeconds; after != before {
				t.Fatalf("the startup time was %.3f s and is %.3f s after the gateway was away; no server started in between", before, after)
			}
		})
	}

	// A start that a silent gateway hid the end of cannot be timed. It
	// is left out, and the configured guess stands.
	t.Run("the gateway is silent while the server starts", func(t *testing.T) {
		w := start(t, serverKey)
		w.opt.ActiveFor = time.Minute
		f := newFront(t, w.gateway.URL)
		c := w.autoscaler(t, nil, f.URL)
		reply := w.ask(t, "fix the parser")
		until(t, c, "a server is started", 10*time.Second, func(control.Status) bool { return w.running(t) == 1 })
		f.mode.Store(silent)
		end := time.Now().Add(2 * time.Second)
		until(t, c, "the gateway has been silent for two seconds", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
		f.mode.Store(passOn)
		until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
		whole(t, reply, 10*time.Second)
		if got := c.Status().StartupSeconds; got != w.opt.Startup.Seconds() {
			t.Fatalf("the startup time is %.3f s after a start whose end a silent gateway hid; want the configured %.3f s, with that start left out", got, w.opt.Startup.Seconds())
		}
	})

	t.Run("a draining server is put back in service", func(t *testing.T) {
		w := start(t, serverKey)
		w.opt.EmptyFor = 30 * time.Second
		c := w.autoscaler(t, nil)
		reply := w.ask(t, "fix the parser")
		until(t, c, "a server is ready", 10*time.Second, ready("fake-1"))
		whole(t, reply, 10*time.Second)
		before := c.Status().StartupSeconds
		until(t, c, "the server is draining", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "draining" })
		reply = w.ask(t, "now fix the lexer")
		until(t, c, "the server is ready again", 10*time.Second, ready("fake-1"))
		whole(t, reply, 10*time.Second)
		if after := c.Status().StartupSeconds; after != before {
			t.Fatalf("the startup time was %.3f s and is %.3f s after a server was resumed; no server started in between", before, after)
		}
	})
}

// The first autoscaler drains a server and sees it empty once. Then another
// holds the claim for longer than EmptyFor. While it does, the server is
// put back in service and drained again, as the other autoscaler would do
// when work returns and goes. The first gets the claim back and finds the
// server draining with nothing running. That is one reading, so it must
// watch the server for EmptyFor itself before it stops it.
func TestAnAutoscalerBackInChargeWatchesADrainedServerBeforeItStopsIt(t *testing.T) {
	rdb := redistest.ClientDB(t, 5)
	w := start(t, serverKey)
	w.opt.EmptyFor = 2 * time.Second
	w.cfg.DrainDeadline = time.Minute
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

	reply := w.ask(t, "fix the parser")
	until(t, first, "a server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
	until(t, first, "the server is draining and was seen with nothing running", 10*time.Second, func(st control.Status) bool {
		return state(st, "fake-1") == "draining" && len(st.Steps) == 0
	})

	// The other autoscaler takes over for longer than EmptyFor.
	ctx := context.Background()
	if err := one.Release(ctx); err != nil {
		t.Fatal(err)
	}
	away := time.Now().Add(w.opt.EmptyFor + time.Second)
	for time.Now().Before(away) {
		if until, err := two.Hold(ctx); err != nil || until.IsZero() {
			t.Fatalf("the second could not hold the claim: %v", err)
		}
		if st := first.Step(ctx, time.Now()); st.Acting {
			t.Fatal("the first acted while the second held the claim")
		}
		time.Sleep(look)
	}
	// What the other one did meanwhile: work came back, so it put the
	// server in service, and then drained it again a moment ago.
	server := serverURL(t, w, "fake-1")
	setDrain(t, server, false)
	time.Sleep(300 * time.Millisecond)
	setDrain(t, server, true)
	time.Sleep(300 * time.Millisecond)
	if err := two.Release(ctx); err != nil {
		t.Fatal(err)
	}

	back := time.Now()
	var stopped time.Time
	until(t, first, "the first has stopped the server", 15*time.Second, func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Step == "stop" && stopped.IsZero() {
				stopped = time.Now()
			}
		}
		return w.running(t) == 0
	})
	if watched := stopped.Sub(back); watched < w.opt.EmptyFor {
		t.Fatalf("the server was stopped %v after the first got the claim back, on its first readings; want it watched for %v first", watched.Round(time.Millisecond), w.opt.EmptyFor)
	}
}

// serverURL is where a server listens, as the gateway lists it.
func serverURL(t *testing.T, w *world, id string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, w.gateway.URL+"/debug/servers", nil)
	req.Header.Set("Authorization", "Bearer "+gatewayKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var list struct {
		Servers []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Servers {
		if s.ID == id {
			return s.URL
		}
	}
	t.Fatalf("the gateway does not list %s", id)
	return ""
}

func setDrain(t *testing.T, server string, draining bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]bool{"draining": draining})
	req, _ := http.NewRequest(http.MethodPut, server+"/fake/drain", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

// The cap is a promise about money. A gateway that stays silent must not
// keep servers on past it, although nothing else is changed without
// seeing every gateway.
func TestAtTheSpendingCapServersAreStoppedThoughAGatewayIsSilent(t *testing.T) {
	// One server costs a dollar a second here, and two dollars may be
	// spent.
	w, f, c := served(t, func(w *world) { w.cfg.PricePerHour, w.cfg.SpendingCap = 3600, 2 })
	f.mode.Store(silent)

	var last control.Status
	steps := until(t, c, "every server is stopped", 10*time.Second, func(st control.Status) bool { last = st; return w.running(t) == 0 })
	if !last.Stale || last.Reason != autoscale.CapReached.String() || strings.Join(steps, ", ") != "stop fake-1" {
		t.Errorf("stale=%v, reason %q, steps %v; want the one server stopped for the spending cap while the gateway is silent", last.Stale, last.Reason, steps)
	}
	if last.Spent < 2 || last.Spent > 5 {
		t.Errorf("$%.2f was spent, want the cap of $2 and little on top: there is no drain to pay for", last.Spent)
	}
}

// bench is two servers that are processes doing nothing, so that what they
// are doing is whatever the canned gateways say.
type bench struct {
	pool *pool.Local
	dir  string // the pool's directory
	cfg  autoscale.Config
	opt  control.Options
}

func newBench(t *testing.T) *bench {
	t.Helper()
	ids := []core.ServerID{"fake-1", "fake-2"}
	dir := t.TempDir()
	p, err := pool.NewLocal(dir, ids, func(core.ServerID) *exec.Cmd { return exec.Command("sleep", "60") }, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = p.Stop(id)
		}
	})
	limits, err := autoscale.NewLimits(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	return &bench{
		pool: p, dir: dir,
		cfg: autoscale.Config{Limits: limits, Setting: autoscale.Balanced, Shape: autoscale.Shape{Slots: 2, Cache: 10_000}, Quiet: quiet, DrainDeadline: time.Minute, PricePerHour: 3.36, ReadSpeed: 7000},
		opt: control.Options{ActiveFor: time.Minute, Startup: startupDelay, StartTimeout: time.Second, Service: time.Second, EmptyFor: emptyFor},
	}
}

func (b *bench) start(t *testing.T, ids ...core.ServerID) {
	t.Helper()
	for _, id := range ids {
		if err := b.pool.Start(id); err != nil {
			t.Fatal(err)
		}
	}
}

func (b *bench) controller(t *testing.T, lease *leader.Lease, gateways ...string) *control.Controller {
	t.Helper()
	var gs []control.Gateway
	for _, url := range gateways {
		gs = append(gs, control.Gateway{URL: url, Key: gatewayKey})
	}
	c, err := control.New(b.cfg, autoscale.Forecast{}, b.opt, b.pool, gs, lease, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// anyServer answers a drain or a resume with 204, as the fake server does.
func anyServer(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(s.Close)
	return s.URL
}

// listed is one server as a gateway lists it.
func listed(id core.ServerID, url string, state registry.State, running int) control.ServerView {
	return control.ServerView{Status: registry.Status{ID: id, URL: url, Slots: 2, CacheTokens: 10_000, State: state}, Running: running}
}

// oneAgent is a waiting line with one agent that stays active.
func oneAgent() admission.Snapshot {
	return admission.Snapshot{Conversations: []admission.ConversationSeen{{ID: 7, PromptTokens: 1_000, SecondsSinceSeen: 0.1}}}
}

// A server the gateway has set aside for failing is still on. It must not
// be taken for one that never started, and stopped at the start limit.
func TestAServerTheGatewaySetAsideIsLeftOn(t *testing.T) {
	b := newBench(t)
	b.start(t, "fake-1")
	before := process(t, b.pool, "fake-1")
	c := b.controller(t, nil, canned(t, oneAgent(), listed("fake-1", anyServer(t), registry.SetAside, 0)))
	end := time.Now().Add(b.opt.StartTimeout + time.Second)
	steps := until(t, c, "well past the start limit", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if now := process(t, b.pool, "fake-1"); len(steps) != 0 || now != before {
		t.Fatalf("with the server set aside by the gateway and an agent active, the steps were %v and the process went from %d to %d; want no step", steps, before, now)
	}
}

// A draining server whose reply never ends is stopped at the drain
// deadline, and not before. A second server is ready, so the load does not
// ask for the draining one back.
func TestADrainingServerThatStaysBusyIsStoppedAtTheDrainDeadline(t *testing.T) {
	b := newBench(t)
	b.cfg.DrainDeadline = time.Second
	b.start(t, "fake-1", "fake-2")
	c := b.controller(t, nil, canned(t, admission.Snapshot{},
		listed("fake-1", anyServer(t), registry.Draining, 1), listed("fake-2", anyServer(t), registry.Serving, 0)))
	began := time.Now()
	steps := until(t, c, "the draining server is stopped", 5*time.Second, func(control.Status) bool { return process(t, b.pool, "fake-1") == 0 })
	if took := time.Since(began); took < b.cfg.DrainDeadline || strings.Join(steps, ", ") != "stop fake-1" {
		t.Fatalf("a draining server with a reply that never ends: steps %v after %v; want one stop of fake-1, no sooner than the deadline of %v", steps, took.Round(time.Millisecond), b.cfg.DrainDeadline)
	}
}

// The drain deadline passes while the gateway is silent. Nothing is
// changed without seeing every gateway, so the server is stopped at the
// first look that can see again, and not before.
func TestADrainingServerPastTheDeadlineIsStoppedOnlyOnceTheGatewayAnswersAgain(t *testing.T) {
	b := newBench(t)
	b.cfg.DrainDeadline = time.Second
	b.start(t, "fake-1", "fake-2")
	f := newFront(t, canned(t, admission.Snapshot{},
		listed("fake-1", anyServer(t), registry.Draining, 1), listed("fake-2", anyServer(t), registry.Serving, 0)))
	c := b.controller(t, nil, f.URL)
	if st := c.Step(context.Background(), time.Now()); state(st, "fake-1") != "draining" || len(st.Steps) != 0 {
		t.Fatalf("the first look shows fake-1 as %q and takes the steps %+v; want it seen draining and left alone", state(st, "fake-1"), st.Steps)
	}

	f.mode.Store(silent)
	end := time.Now().Add(b.cfg.DrainDeadline + 500*time.Millisecond)
	steps := until(t, c, "the deadline has passed with the gateway silent", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if len(steps) != 0 || process(t, b.pool, "fake-1") == 0 {
		t.Fatalf("with the gateway silent the steps were %v; want none, though the drain deadline passed", steps)
	}
	f.mode.Store(passOn)
	if st := c.Step(context.Background(), time.Now()); len(st.Steps) != 1 || st.Steps[0].Step != "stop" || st.Steps[0].Server != "fake-1" || st.Steps[0].Error != "" {
		t.Fatalf("the first look that sees the gateway again takes the steps %+v; want fake-1, past its deadline, stopped", st.Steps)
	}
}

// A draining server is seen empty once. Then the gateway is silent for
// longer than the time a drained server must be seen empty, and may have
// had a reply on the server meanwhile. When it answers again the server
// is watched for the whole time again before it is stopped.
func TestADrainedServerIsWatchedAgainAfterTheGatewayWasSilent(t *testing.T) {
	b := newBench(t)
	b.start(t, "fake-1")
	f := newFront(t, canned(t, admission.Snapshot{}, listed("fake-1", anyServer(t), registry.Draining, 0)))
	c := b.controller(t, nil, f.URL)
	if st := c.Step(context.Background(), time.Now()); state(st, "fake-1") != "draining" || len(st.Steps) != 0 {
		t.Fatalf("the first look shows fake-1 as %q and takes the steps %+v; want it seen draining and left alone", state(st, "fake-1"), st.Steps)
	}

	f.mode.Store(silent)
	end := time.Now().Add(b.opt.EmptyFor + 500*time.Millisecond)
	if steps := until(t, c, "the gateway has been silent for a while", 5*time.Second, func(control.Status) bool { return time.Now().After(end) }); len(steps) != 0 {
		t.Fatalf("with the gateway silent the steps were %v, want none", steps)
	}
	f.mode.Store(passOn)
	back := time.Now()
	steps := until(t, c, "the drained server is stopped", 5*time.Second, func(control.Status) bool { return process(t, b.pool, "fake-1") == 0 })
	if watched := time.Since(back); watched < b.opt.EmptyFor || strings.Join(steps, ", ") != "stop fake-1" {
		t.Fatalf("the steps were %v, %v after the gateway answered again; want one stop of fake-1, after the server was seen empty for %v again", steps, watched.Round(time.Millisecond), b.opt.EmptyFor)
	}
}

// The usual end of a drain: a reply runs on the draining server for longer
// than the time a drained server must be seen empty, and then ends. The
// server must still be seen empty for that whole time before it is
// stopped. The time it spent draining with a reply running does not count.
func TestADrainingServerThatWasBusyIsSeenEmptyForTheWholeWaitBeforeItIsStopped(t *testing.T) {
	b := newBench(t)
	b.opt.EmptyFor = time.Second
	b.start(t, "fake-1", "fake-2")
	server := anyServer(t)
	var empty atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/admission", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(oneAgent()) })
	mux.HandleFunc("GET /debug/servers", func(w http.ResponseWriter, _ *http.Request) {
		running := 1
		if empty.Load() {
			running = 0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"servers": []control.ServerView{
			listed("fake-1", server, registry.Draining, running), listed("fake-2", server, registry.Serving, 0),
		}})
	})
	gateway := httptest.NewServer(mux)
	t.Cleanup(gateway.Close)
	c := b.controller(t, nil, gateway.URL)

	end := time.Now().Add(2 * b.opt.EmptyFor)
	steps := until(t, c, "the reply has run for twice the wait", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if len(steps) != 0 {
		t.Fatalf("while the draining server had a reply running the steps were %v; want none", steps)
	}

	empty.Store(true)
	emptied := time.Now()
	steps = until(t, c, "the drained server is stopped", 5*time.Second, func(control.Status) bool { return process(t, b.pool, "fake-1") == 0 })
	if took := time.Since(emptied); took < b.opt.EmptyFor || strings.Join(steps, ", ") != "stop fake-1" {
		t.Fatalf("the steps were %v, %v after the reply ended; want one stop of fake-1, no sooner than the wait of %v", steps, took.Round(time.Millisecond), b.opt.EmptyFor)
	}
}

// One gateway says the draining server has nothing running. The other does
// not answer, and may hold a reply on it. That is not a reading of
// "empty", however long it lasts.
func TestADrainingServerIsNotStoppedOnOneGatewaysWordWhileTheOtherIsSilent(t *testing.T) {
	b := newBench(t)
	b.start(t, "fake-1")
	before := process(t, b.pool, "fake-1")
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	c := b.controller(t, nil, canned(t, admission.Snapshot{}, listed("fake-1", anyServer(t), registry.Draining, 0)), dead.URL)
	end := time.Now().Add(b.opt.EmptyFor + time.Second)
	steps := until(t, c, "well past the time a drained server must be seen empty", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if now := process(t, b.pool, "fake-1"); len(steps) != 0 || now != before {
		t.Fatalf("with one gateway silent, the steps were %v and the process went from %d to %d; want no step", steps, before, now)
	}
}

// A gateway that answers slowly takes the look past the end of the claim.
// By then another autoscaler may have taken over, so the start the look
// decided on must not be made.
func TestNoStepIsTakenOnceTheClaimHasRunOut(t *testing.T) {
	rdb := redistest.ClientDB(t, 5)
	id, err := leader.ParseID("one")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := leader.New(rdb, id, time.Second) // the shortest claim there is
	if err != nil {
		t.Fatal(err)
	}
	b := newBench(t)
	slow := scripted(t, func() admission.Snapshot {
		time.Sleep(1200 * time.Millisecond) // longer than the claim
		return admission.Snapshot{Waiting: 1, LongestWaitSeconds: 1}
	})
	st := b.controller(t, lease, slow).Step(context.Background(), time.Now())
	if !st.Acting || st.Want < 1 {
		t.Fatalf("the look has acting=%v and wants %d servers; the test needs it to hold the claim and want one", st.Acting, st.Want)
	}
	if len(st.Steps) != 1 || st.Steps[0].Step != "start" || st.Steps[0].Error == "" || process(t, b.pool, "fake-1") != 0 {
		t.Fatalf("the steps were %+v and fake-1 is process %d; want the start refused because the claim ran out, and no server started", st.Steps, process(t, b.pool, "fake-1"))
	}
}

// A request that has waited too long asks for one more server, whichever
// gateway it waits at.
func TestARequestThatHasWaitedLongCountsAtEitherGateway(t *testing.T) {
	long := admission.Snapshot{Waiting: 1, LongestWaitSeconds: 600, Conversations: oneAgent().Conversations}
	for name, lines := range map[string][2]admission.Snapshot{
		"it waits at the first gateway": {long, {}},
		"it waits at the last gateway":  {{}, long},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			b.start(t, "fake-1")
			server := listed("fake-1", anyServer(t), registry.Serving, 0)
			st := b.controller(t, nil, canned(t, lines[0], server), canned(t, lines[1], server)).Step(context.Background(), time.Now())
			if st.Need != 2 || !strings.Contains(st.Note, "waited") {
				t.Fatalf("with one server on and a request that has waited ten minutes, %d servers are needed (%s); want 2, for the wait", st.Need, st.Note)
			}
		})
	}
}
