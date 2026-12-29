// Package e2e runs the real gateway handler against real fake model servers
// over real HTTP, all inside the test process. Each test states something a
// client or an operator can observe from outside.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/auth"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/gateway"
	"github.com/alanyangrice/agentgate/internal/metrics"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/registry"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

const (
	laptopKey = "test-laptop-key"
	model     = "fake-model"
)

func TestStreamedReplyArrivesWholeAndInOrder(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 40})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","stream":true,
		"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("got %s %q, want a 200 event stream", resp.Status, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Request-Id") == "" {
		t.Error("the reply has no X-Request-Id")
	}
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(40) {
		t.Errorf("reply text is %q, want %q", got.text, fakeserver.Reply(40))
	}
	if !got.done || got.failure != nil {
		t.Errorf("stream ended with done=%v failure=%+v, want a clean [DONE]", got.done, got.failure)
	}
	if got.usage == nil || got.usage.CompletionTokens != 40 {
		t.Errorf("usage is %+v, want 40 completion tokens", got.usage)
	}

	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
	c.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 40`)
	c.wantMetric(t, `gateway_queue_wait_seconds_count{priority="interactive"} 1`)
	c.wantMetric(t, `gateway_time_to_first_token_seconds_count{source="laptop"} 1`)
}

func TestUnstreamedReplyPassesThrough(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 5})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","messages":[{"role":"user","content":"hello"}]}`)
	defer resp.Body.Close()
	var reply openai.Chunk
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != fakeserver.Reply(5) {
		t.Fatalf("got %s %+v, want the 5-token reply", resp.Status, reply)
	}
	c.wantIdle(t)
	c.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 5`)
}

func TestRequestWithoutAKnownKeyNeverReachesAServer(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})
	for _, key := range []string{"", "wrong-key"} {
		resp := c.chat(t, context.Background(), key, `{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`)
		failure := readError(t, resp)
		if resp.StatusCode != http.StatusUnauthorized || failure.Type != openai.ErrAuthentication {
			t.Errorf("key %q: got %s %+v, want 401 authentication_error", key, resp.Status, failure)
		}
	}
	if n := c.fakes[0].Stats().Started; n != 0 {
		t.Errorf("the model server saw %d requests, want 0", n)
	}
}

// A reply long enough to take minutes is cut by the client after a few
// tokens. Getting those tokens at all shows the reply is streamed and not
// held back until it is complete.
func TestClientDisconnectStopsGenerationAndFreesTheSlot(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := c.chat(t, ctx, laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	defer resp.Body.Close()
	events := openai.NewEventReader(resp.Body)
	for range 4 { // the opening event and three tokens
		if _, err := events.Next(); err != nil {
			t.Fatalf("reading the start of the stream: %v", err)
		}
	}
	if u := c.snapshot(t).Servers[0]; u.SlotsInUse != 1 {
		t.Fatalf("slots in use while streaming: %d, want 1", u.SlotsInUse)
	}

	cancel() // the client goes away

	eventually(t, "the model server stops generating", func() bool {
		s := c.fakes[0].Stats()
		return s.Canceled == 1 && s.InFlight == 0
	})
	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="canceled",source="laptop"} 1`)
	if n := c.dead.count(); n != 0 {
		t.Errorf("a client going away produced %d dead letters, want 0", n)
	}
}

// The server is still reading the prompt, so the gateway has nothing to
// write and can only learn that the client left from the connection itself.
func TestClientDisconnectBeforeTheFirstTokenStopsTheServer(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{PromptTokensPerSecond: 0.01}) // minutes to read any prompt

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone := make(chan error, 1)
	go func() {
		resp, err := c.do(ctx, laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		if err == nil {
			resp.Body.Close()
		}
		gone <- err
	}()
	eventually(t, "the model server starts on the request", func() bool { return c.fakes[0].Stats().InFlight == 1 })

	cancel() // the client goes away

	if err := <-gone; err == nil {
		t.Fatal("the request returned a reply, want it canceled")
	}
	eventually(t, "the model server stops working on it", func() bool {
		s := c.fakes[0].Stats()
		return s.Canceled == 1 && s.InFlight == 0
	})
	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="canceled",source="laptop"} 1`)
}

func TestServerDyingMidReplyEndsTheStreamWithAnError(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 50, DropAfterTokens: 3})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	defer resp.Body.Close()
	got := readStream(t, resp.Body) // returning at all means the request did not hang
	if got.text != fakeserver.Reply(3) {
		t.Errorf("text before the failure is %q, want %q", got.text, fakeserver.Reply(3))
	}
	if got.done {
		t.Error("a cut-off stream ended with [DONE], so a client would take it as complete")
	}
	if got.failure == nil || got.failure.Type != openai.ErrUpstream {
		t.Errorf("stream failure is %+v, want an upstream_error event", got.failure)
	}

	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
	eventually(t, "the failure is recorded as a dead letter", func() bool { return c.dead.count() == 1 })
}

func TestServerFailingBeforeTheReplyGivesACleanError(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{FailStatus: http.StatusInternalServerError})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	failure := readError(t, resp)
	if resp.StatusCode != http.StatusBadGateway || failure.Type != openai.ErrUpstream {
		t.Fatalf("got %s %+v, want 502 upstream_error", resp.Status, failure)
	}
	c.wantIdle(t)
	eventually(t, "the failure is recorded as a dead letter", func() bool { return c.dead.count() == 1 })
}

// A bug that makes the gateway's own code panic in the middle of a request
// must not cost a slot. Go's HTTP server survives the panic, so a slot lost
// here would stay lost until the gateway restarts.
func TestPanicInsideARequestStillFreesTheSlot(t *testing.T) {
	c := startWith(t, 1, fakeserver.Behavior{}, &http.Client{Transport: panicking{}})

	resp, err := c.do(context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("got %s, want the connection dropped by the panic", resp.Status)
	}
	c.wantIdle(t)
	c.wantMetric(t, `gateway_inflight_requests{server="fake-1"} 0`)
}

type panicking struct{}

func (panicking) RoundTrip(*http.Request) (*http.Response, error) { panic("bug in the request path") }

func TestRequestTheServerRefusesIsPassedBackUnchanged(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"no-such-model","messages":[{"role":"user","content":"hello"}]}`)
	failure := readError(t, resp)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(failure.Message, "no-such-model") {
		t.Fatalf("got %s %+v, want the model server's own 404", resp.Status, failure)
	}
	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="rejected",source="laptop"} 1`)
	if n := c.dead.count(); n != 0 {
		t.Errorf("a refused request produced %d dead letters, want 0", n)
	}
}

func TestPromptNoServerCanHoldIsRefused(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})

	huge := strings.Repeat("word ", serverCacheTokens) // about 1.25 tokens a word
	resp := c.chat(t, context.Background(), laptopKey, fmt.Sprintf(`{"model":"fake-model","messages":[{"role":"user","content":%q}]}`, huge))
	failure := readError(t, resp)
	if resp.StatusCode != http.StatusBadRequest || failure.Type != openai.ErrInvalidRequest {
		t.Fatalf("got %s %+v, want 400 invalid_request_error", resp.Status, failure)
	}
	if n := c.fakes[0].Stats().Started; n != 0 {
		t.Errorf("the model server saw %d requests, want 0", n)
	}
}

func TestMalformedRequestIsRefused(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})
	for _, body := range []string{`not json`, `{"messages":[{"role":"user","content":"hi"}]}`, `{"model":"fake-model"}`} {
		resp := c.chat(t, context.Background(), laptopKey, body)
		failure := readError(t, resp)
		if resp.StatusCode != http.StatusBadRequest || failure.Type != openai.ErrInvalidRequest {
			t.Errorf("body %q: got %s %+v, want 400 invalid_request_error", body, resp.Status, failure)
		}
	}
}

// One server with one slot. The second request must wait, and must start
// once the first one ends.
func TestRequestBeyondCapacityWaitsItsTurn(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200})

	firstCtx, endFirst := context.WithCancel(context.Background())
	defer endFirst()
	first := c.chat(t, firstCtx, laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"first"}]}`)
	defer first.Body.Close()
	if _, err := openai.NewEventReader(first.Body).Next(); err != nil {
		t.Fatal(err)
	}

	second := make(chan stream, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, `{"model":"fake-model","stream":true,"max_tokens":3,"messages":[{"role":"user","content":"second"}]}`)
		if err != nil {
			t.Error(err)
			second <- stream{}
			return
		}
		defer resp.Body.Close()
		second <- readStream(t, resp.Body)
	}()
	eventually(t, "the second request is waiting in line", func() bool { return c.snapshot(t).Waiting == 1 })
	if n := c.fakes[0].Stats().Started; n != 1 {
		t.Fatalf("the model server has %d requests while its one slot is taken, want 1", n)
	}

	endFirst()

	select {
	case got := <-second:
		if got.text != fakeserver.Reply(3) || !got.done {
			t.Errorf("second reply is %q done=%v, want the 3-token reply", got.text, got.done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting request never started after the slot was freed")
	}
	c.wantIdle(t)
}

// The promise behind every slot count: while no client leaves, a model
// server is never working on more requests than it has slots, however many
// clients ask at once. The server's own count is the witness, not the
// gateway's.
func TestModelServerIsNeverSentMoreRequestsAtOnceThanItHasSlots(t *testing.T) {
	const slots, clients = 2, 12
	c := startCluster(t, setup{servers: 1, slots: slots, behavior: fakeserver.Behavior{ReplyTokens: 20, TokensPerSecond: 400}})

	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			resp, err := c.do(context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			if got := readStream(t, resp.Body); got.text != fakeserver.Reply(20) || !got.done {
				t.Errorf("reply is %q done=%v, want the whole 20-token reply", got.text, got.done)
			}
		})
	}
	wg.Wait()

	c.wantIdle(t)
	if s := c.fakes[0].Stats(); s.Completed != clients || s.PeakInFlight != slots {
		t.Fatalf("the model server completed %d replies and worked on at most %d at once, want %d and exactly its %d slots: fewer wastes a slot, more breaks the promise (%+v)", s.Completed, s.PeakInFlight, clients, slots, s)
	}
}

func TestModelsListsConfiguredModels(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})
	req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+laptopKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []struct{ ID string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list.Data) != 1 || list.Data[0].ID != model {
		t.Fatalf("got %+v (%v), want one model named %q", list, err, model)
	}
}

// ---- harness ----

const (
	serverSlots       = 1
	serverCacheTokens = 10_000
)

type cluster struct {
	gateway  *httptest.Server
	fakes    []*fakeserver.Server
	admitter admission.Admitter
	dead     *deadLetters
	behavior fakeserver.Behavior
	running  []*httptest.Server
}

// setup says what cluster a test runs on.
type setup struct {
	servers  int                 // model servers listed in the gateway's config
	slots    int                 // requests each one runs at once; 0 means serverSlots
	behavior fakeserver.Behavior // how they behave
	policy   admission.Policy    // the waiting line's numbers; the zero value means the usual ones
	upstream *http.Client        // between the gateway and the model servers; nil means a plain one
	tries    int                 // tries per request; 0 means one
	setAside registry.Limits     // when a failing server is set aside; the zero value means never
}

// start runs n fake model servers and a gateway in front of them.
func start(t *testing.T, n int, b fakeserver.Behavior) *cluster {
	t.Helper()
	return startCluster(t, setup{servers: n, behavior: b})
}

// startWith is start with a chosen HTTP client between the gateway and the
// model servers.
func startWith(t *testing.T, n int, b fakeserver.Behavior, upstream *http.Client) *cluster {
	t.Helper()
	return startCluster(t, setup{servers: n, behavior: b, upstream: upstream})
}

func startCluster(t *testing.T, s setup) *cluster {
	t.Helper()
	if s.slots == 0 {
		s.slots = serverSlots
	}
	if s.policy == (admission.Policy{}) {
		s.policy = admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1}
	}
	if s.upstream == nil {
		s.upstream = &http.Client{}
	}
	c := &cluster{dead: &deadLetters{}, behavior: s.behavior}
	var servers []core.Server
	t.Cleanup(func() {
		// Cut every connection before waiting for any server to stop, so
		// a failing test reports its failure and does not hang on a
		// request that is stuck between the gateway and a model server.
		for _, ts := range c.running {
			ts.CloseClientConnections()
		}
		for _, ts := range c.running {
			ts.Close()
		}
	})
	for i := range s.servers {
		fake, url := c.fake()
		c.fakes = append(c.fakes, fake)
		servers = append(servers, core.Server{ID: core.ServerID(fmt.Sprintf("fake-%d", i+1)), URL: url, Slots: s.slots, CacheTokens: serverCacheTokens})
	}
	keys, err := auth.NewKeyring(map[string]core.Source{laptopKey: {Name: "laptop", Priority: core.Interactive}})
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	// The servers above are on the list for good, as servers in the config
	// file are. A test adds others with join.
	if s.setAside.DropAfter == 0 {
		s.setAside.DropAfter = dropAfter
	}
	live := registry.NewLive(servers, s.setAside, quiet)
	c.admitter = admission.NewMemory(live, s.policy)
	reg.MustRegister(metrics.State{Line: c.admitter.Snapshot, Servers: live.Known})
	c.gateway = httptest.NewUnstartedServer(gateway.New(gateway.Deps{
		Keys:         keys,
		Admitter:     c.admitter,
		DeadLetters:  c.dead,
		Estimator:    tokens.Rough{},
		Metrics:      metrics.New(reg),
		Gatherer:     reg,
		Heartbeats:   live.Handler(serverKey),
		Servers:      live,
		Models:       []string{model},
		MaxBodyBytes: 1 << 20,
		Upstream:     s.upstream,
		MaxAttempts:  s.tries,
		RetryBackoff: 10 * time.Millisecond,
		Log:          quiet,
	}))
	c.gateway.Config.ErrorLog = log.New(io.Discard, "", 0)
	c.gateway.Start()
	c.running = append(c.running, c.gateway)
	return c
}

// fake runs one more fake model server and returns it with its address.
func (c *cluster) fake() (*fakeserver.Server, string) {
	fake := fakeserver.New(fakeserver.Config{Model: model, Behavior: c.behavior})
	ts := httptest.NewServer(fake.Handler())
	c.running = append(c.running, ts)
	return fake, ts.URL
}

// chat sends one chat request through the gateway.
func (c *cluster) chat(t *testing.T, ctx context.Context, key, body string) *http.Response {
	t.Helper()
	resp, err := c.do(ctx, key, body)
	if err != nil {
		t.Fatalf("request to the gateway: %v", err)
	}
	return resp
}

// do is chat for use outside the test's own goroutine.
func (c *cluster) do(ctx context.Context, key, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.gateway.URL+"/v1/chat/completions", bytes.NewBufferString(body))
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return http.DefaultClient.Do(req)
}

// snapshot reads the waiting line's state through the gateway's own debug
// endpoint, as an operator would.
func (c *cluster) snapshot(t *testing.T) admission.Snapshot {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/admission", nil)
	req.Header.Set("Authorization", "Bearer "+laptopKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var snap admission.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

// wantIdle checks that no slot or token is held and nobody is waiting.
func (c *cluster) wantIdle(t *testing.T) {
	t.Helper()
	eventually(t, "every slot is free again", func() bool {
		snap := c.snapshot(t)
		for _, u := range snap.Servers {
			if u.SlotsInUse != 0 || u.TokensReserved != 0 {
				return false
			}
		}
		return snap.Waiting == 0
	})
}

// wantMetric checks that the gateway's /metrics page has the given line.
func (c *cluster) wantMetric(t *testing.T, line string) {
	t.Helper()
	var page string
	ok := func() bool {
		resp, err := http.Get(c.gateway.URL + "/metrics")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		page = string(raw)
		return strings.Contains(page, line+"\n")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Errorf("/metrics has no line %q; gateway lines:\n%s", line, grep(page, "gateway_requests_total", "tokens_total"))
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func grep(page string, needles ...string) string {
	var out []string
	for _, l := range strings.Split(page, "\n") {
		for _, n := range needles {
			if strings.Contains(l, n) && !strings.HasPrefix(l, "#") {
				out = append(out, l)
			}
		}
	}
	return strings.Join(out, "\n")
}

type stream struct {
	text    string        // all reply text, in order
	done    bool          // the stream ended with [DONE]
	usage   *openai.Usage // the server's token count, if it sent one
	failure *openai.Error // an error event, if one arrived
}

// readStream reads a streamed reply to its end.
func readStream(t *testing.T, body io.Reader) stream {
	t.Helper()
	var s stream
	events := openai.NewEventReader(body)
	for {
		data, err := events.Next()
		if err != nil {
			return s // the connection closed
		}
		if string(data) == openai.Done {
			s.done = true
			continue
		}
		var failed openai.ErrorBody
		if json.Unmarshal(data, &failed) == nil && failed.Error.Type != "" {
			s.failure = &failed.Error
			continue
		}
		var chunk openai.Chunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			t.Errorf("stream event is not JSON: %q", data)
			return s
		}
		if chunk.Usage != nil {
			s.usage = chunk.Usage
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta != nil {
			s.text += chunk.Choices[0].Delta.Content
		}
	}
}

// readError reads the error body of a failed request.
func readError(t *testing.T, resp *http.Response) openai.Error {
	t.Helper()
	defer resp.Body.Close()
	var body openai.ErrorBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("%s reply has no JSON error body: %v", resp.Status, err)
	}
	return body.Error
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type deadLetters struct {
	mu  sync.Mutex
	all []admission.DeadLetter
}

func (d *deadLetters) Add(_ context.Context, dl admission.DeadLetter) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.all = append(d.all, dl)
	return nil
}

func (d *deadLetters) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.all)
}
