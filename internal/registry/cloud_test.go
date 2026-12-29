// These tests state what a model server tells the gateway about where it
// is: the cloud it runs in, and how long a message takes to get there and
// back. Both travel in the heartbeat and are shown for every server.
package registry_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// whereabouts is every server the list knows of, as "id:cloud:delay".
func whereabouts(live *registry.Live) string {
	var out []string
	for _, s := range live.Known() {
		out = append(out, fmt.Sprintf("%s:%s:%gms", s.ID, s.Cloud, s.DelayMS))
	}
	return strings.Join(out, " ")
}

// A heartbeat may say which cloud the server is in and how far away it is.
// The gateway shows both for every server, and hands both to whoever
// places a request. A server that says neither still joins, so servers
// from before this existed keep working.
func TestHeartbeatSaysWhichCloudTheServerIsInAndHowFarAwayItIs(t *testing.T) {
	live := list(t, limits, 0)
	mux := http.NewServeMux()
	mux.Handle("PUT /servers/{id}", live.Handler("server-key"))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	put := func(id, more string) int {
		t.Helper()
		body := `{"url":"http://` + id + `:8000","slots":4,"cache_tokens":1000` + more + `}`
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/servers/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer server-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for id, more := range map[string]string{
		"a": ``,
		"b": `,"cloud":"aws"`,
		"c": `,"cloud":"azure-eastus","delay_ms":31.5`,
		"d": `,"delay_ms":2`,
	} {
		if got := put(id, more); got != http.StatusNoContent {
			t.Errorf("a heartbeat with %q answered %d, want 204", more, got)
		}
	}
	if got, want := whereabouts(live), "a::0ms b:aws:0ms c:azure-eastus:31.5ms d::2ms"; got != want {
		t.Errorf("the list shows %q, want %q", got, want)
	}
	servers, err := live.Servers(context.Background())
	if err != nil || len(servers) != 4 {
		t.Fatalf("offered %v (%v), want all four servers", servers, err)
	}
	if c := servers[2]; c.Cloud != "azure-eastus" || c.Delay != 31500*time.Microsecond {
		t.Errorf("the server offered for requests has cloud %q and delay %v, want azure-eastus and 31.5ms", c.Cloud, c.Delay)
	}

	// A later heartbeat replaces what the earlier one said, as it does
	// for the address and the size.
	if got := put("c", `,"cloud":"azure-eastus","delay_ms":40`); got != http.StatusNoContent {
		t.Fatalf("the second heartbeat answered %d, want 204", got)
	}
	if got := whereabouts(live); !strings.Contains(got, "c:azure-eastus:40ms") {
		t.Errorf("after a heartbeat with a new delay the list shows %q, want c at 40ms", got)
	}

	// A name that could not be a file name or a metric label is refused,
	// and so is a delay below zero or above a minute. Routing weighs the
	// delay against reading time, so a number that cannot be right must
	// not reach it. The server is not put on the list.
	if got := put("d", `,"delay_ms":60000`); got != http.StatusNoContent {
		t.Errorf("a heartbeat with a delay of one minute answered %d, want 204", got)
	}
	for _, more := range []string{`,"cloud":"Azure East"`, `,"cloud":"a/b"`, `,"cloud":7`, `,"delay_ms":-1`, `,"delay_ms":"soon"`, `,"delay_ms":60001`, `,"delay_ms":1e300`} {
		if got := put("e", more); got != http.StatusBadRequest {
			t.Errorf("a heartbeat with %q answered %d, want 400", more, got)
		}
	}
	if got := whereabouts(live); strings.Contains(got, "e:") {
		t.Errorf("the list shows %q, want nothing of the server whose heartbeats were refused", got)
	}
}

// gatewayStub answers heartbeats after a set delay and keeps every body it
// was sent.
type gatewayStub struct {
	mu     sync.Mutex
	delays []time.Duration // the delay before each answer; the last one repeats
	bodies []map[string]any
}

func (g *gatewayStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	g.mu.Lock()
	wait := g.delays[min(len(g.bodies), len(g.delays)-1)]
	g.bodies = append(g.bodies, body)
	g.mu.Unlock()
	time.Sleep(wait)
	w.WriteHeader(http.StatusNoContent)
}

// delaysSent is the delay_ms of every heartbeat so far, 0 where it was
// left out.
func (g *gatewayStub) delaysSent() []float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]float64, len(g.bodies))
	for i, b := range g.bodies {
		out[i], _ = b["delay_ms"].(float64)
	}
	return out
}

func announce(t *testing.T, g *gatewayStub, self core.Server) {
	t.Helper()
	ts := httptest.NewServer(g)
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serving := func() registry.State { return registry.Serving }
	go registry.Announce(ctx, ts.URL, "server-key", self, serving, 20*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
}

// The server times its own heartbeats and reports how long they take. The
// first one has nothing to report. After that the delay is at least what
// the path to the gateway adds, and each heartbeat also names the cloud.
func TestServerMeasuresItsDelayToTheGatewayWithItsHeartbeats(t *testing.T) {
	const added = 60 * time.Millisecond
	// A heartbeat is given one interval to be answered, so the interval
	// here is well above the delay.
	g := &gatewayStub{delays: []time.Duration{added}}
	ts := httptest.NewServer(g)
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	self := server("far")
	self.Cloud = "azure"
	serving := func() registry.State { return registry.Serving }
	go registry.Announce(ctx, ts.URL, "server-key", self, serving, 150*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)

	deadline := time.Now().Add(5 * time.Second)
	for len(g.delaysSent()) < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	sent := g.delaysSent()
	if len(sent) < 4 {
		t.Fatalf("only %d heartbeats arrived in 5 s", len(sent))
	}
	if sent[0] != 0 {
		t.Errorf("the first heartbeat reports a delay of %g ms, want none: nothing has been timed yet", sent[0])
	}
	for i, ms := range sent[1:4] {
		if ms < float64(added.Milliseconds()) || ms > 140 {
			t.Errorf("heartbeat %d reports a delay of %g ms, want at least the %v the gateway took and under the 150 ms limit of one heartbeat", i+2, ms, added)
		}
	}
	g.mu.Lock()
	cloud := g.bodies[0]["cloud"]
	g.mu.Unlock()
	if cloud != "azure" {
		t.Errorf("the heartbeat names the cloud %v, want azure", cloud)
	}
}

// One slow heartbeat says that something was busy for a moment, not that
// the gateway moved further away. The delay reported is the shortest of
// the last few, so it does not jump for one of them.
func TestOneSlowHeartbeatDoesNotChangeTheDelayReported(t *testing.T) {
	quick := time.Duration(0)
	g := &gatewayStub{delays: []time.Duration{quick, quick, quick, 15 * time.Millisecond, quick}}
	announce(t, g, server("near"))

	deadline := time.Now().Add(5 * time.Second)
	for len(g.delaysSent()) < 7 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sent := g.delaysSent()
	if len(sent) < 7 {
		t.Fatalf("only %d heartbeats arrived in 5 s", len(sent))
	}
	// Heartbeats 5, 6 and 7 are sent after the slow one was timed.
	for i, ms := range sent[4:7] {
		if ms <= 0 || ms >= 15 {
			t.Errorf("heartbeat %d, sent after one that took 15 ms, reports a delay of %g ms; want the quick ones' few milliseconds", i+5, ms)
		}
	}
}

// When the path gets longer for good, the delay reported follows once the
// quick heartbeats have dropped out of the last few.
func TestTheDelayReportedFollowsAPathThatGetsLonger(t *testing.T) {
	const added = 12 * time.Millisecond
	g := &gatewayStub{delays: []time.Duration{0, 0, added}}
	announce(t, g, server("moved"))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sent := g.delaysSent(); len(sent) > 0 && sent[len(sent)-1] >= float64(added.Milliseconds()) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("after 5 s of heartbeats that each take %v the delay reported is still %v ms", added, g.delaysSent())
}

// A server is told each time a gateway took its heartbeat, and not when the
// gateway refused one. That is how it knows it is still in touch.
func TestTheServerIsToldOfEachHeartbeatTheGatewayTook(t *testing.T) {
	var refuse, sent atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		if refuse.Load() == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var taken atomic.Int64
	serving := func() registry.State { return registry.Serving }
	go registry.Announce(ctx, ts.URL, "server-key", server("s1"), serving, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), func() { taken.Add(1) })

	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %s", what)
			}
		}
	}
	wait("the server is told of three heartbeats taken", func() bool { return taken.Load() >= 3 })

	refuse.Store(1)
	// One heartbeat may have been on its way when the gateway began to
	// refuse. After the next one arrives, every one is refused.
	at := sent.Load()
	wait("a heartbeat has been refused", func() bool { return sent.Load() >= at+2 })
	before := taken.Load()
	wait("five more heartbeats have been refused", func() bool { return sent.Load() >= at+7 })
	if got := taken.Load(); got != before {
		t.Errorf("the server was told of %d heartbeats taken while the gateway refused every one", got-before)
	}
}
