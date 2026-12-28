// These tests run the gateway's real handler over real HTTP against model
// servers that fail in chosen ways. Each test states what a client or an
// operator can observe when a model server fails: the HTTP reply, /metrics,
// /debug/admission, the dead letters, and what each server was asked to do.
//
// The happy path and client disconnects are covered in test/e2e.
package gateway_test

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
	"slices"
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
	streamed   = `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	unstreamed = `{"model":"fake-model","messages":[{"role":"user","content":"hello"}]}`

	// What vLLM sends when it fails in the middle of a reply. It then
	// still closes the stream with [DONE].
	engineDied = `{"error":{"message":"engine died","type":"InternalServerError","param":null,"code":500}}`
	// The same shape with a code in the 400s: the server refusing the request.
	badRequest = `{"error":{"message":"bad tool schema","type":"BadRequestError","param":null,"code":400}}`
	// The event that opens every reply. It names the role and has no text.
	opening = `{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`
	// Output of a kind the gateway does not know.
	unknownOutput = `{"choices":[{"index":0,"delta":{"audio":{"data":"AAAA"}},"finish_reason":null}]}`
)

// The first server fails before the client has been sent any reply text.
// The client must get the whole reply from the second server, and must not
// be able to tell that anything went wrong.
func TestFailureBeforeAnyReplyTextIsRetriedOnAnotherServer(t *testing.T) {
	sick := map[string]http.Handler{
		"refuses the connection":             nil, // start() leaves a nil server switched off
		"answers 500":                        http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }),
		"is cut off after the opening event": plays(cut, opening),
		"reports a failure and then [DONE]":  plays(finish, opening, engineDied, openai.Done),
		"goes silent after the opening":      plays(hang, opening),
		"goes silent before answering":       plays(hang),
	}
	for how, first := range sick {
		for kind, body := range map[string]string{"streamed": streamed, "unstreamed": unstreamed} {
			if kind == "unstreamed" && strings.Contains(how, "silent") {
				continue // an unstreamed reply is silent until it is complete
			}
			t.Run(how+", "+kind, func(t *testing.T) {
				h := start(t, retrying, first, healthy(5))

				resp := h.chat(t, context.Background(), body)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("got %s, want 200 from the second server", resp.Status)
				}
				if kind == "streamed" {
					got := readStream(t, resp.Body)
					if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil {
						t.Errorf("got text %q done=%v failure=%+v, want the whole reply and [DONE]", got.text, got.done, got.failure)
					}
					if got.events != 8 { // opening, 5 tokens, finish, [DONE]
						t.Errorf("the client saw %d events, want the 8 of one clean reply and nothing of the failed try", got.events)
					}
				} else if text := readWhole(t, resp); text != fakeserver.Reply(5) {
					t.Errorf("got %q, want the whole reply", text)
				}

				h.wantIdle(t)
				h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
				h.wantMetric(t, `gateway_server_failures_total{server="s1"} 1`)
				if n := h.dead.count(); n != 0 {
					t.Errorf("a request that succeeded on its retry left %d dead letters, want 0", n)
				}
			})
		}
	}
}

func TestRequestThatFailsEveryTryGets502AndOneDeadLetter(t *testing.T) {
	var mu sync.Mutex
	var tries []time.Time
	failing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		tries = append(tries, time.Now())
		mu.Unlock()
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	h := start(t, retrying, failing, failing)

	resp := h.chat(t, context.Background(), streamed)
	failure := readError(t, resp)
	if resp.StatusCode != http.StatusBadGateway || failure.Type != openai.ErrUpstream {
		t.Fatalf("got %s %+v, want 502 upstream_error", resp.Status, failure)
	}
	if len(tries) != retrying.MaxAttempts {
		t.Fatalf("the model servers were tried %d times, want %d", len(tries), retrying.MaxAttempts)
	}
	// Each wait is at least half of a base that doubles: 20ms, then 40ms.
	if first, second := tries[1].Sub(tries[0]), tries[2].Sub(tries[1]); first < retrying.RetryBackoff/2 || second < retrying.RetryBackoff {
		t.Errorf("waits between tries were %s and %s, want at least %s and %s", first, second, retrying.RetryBackoff/2, retrying.RetryBackoff)
	}

	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
	eventually(t, "the request is recorded as one dead letter", func() bool { return h.dead.count() == 1 })
	if got := h.dead.all[0].Request.Attempt; got != retrying.MaxAttempts {
		t.Errorf("the dead letter says %d tries, want %d", got, retrying.MaxAttempts)
	}
}

// With only one server, a retry has nowhere else to go, so it goes back to
// the server that failed. A failure that has passed by then is survived.
func TestRetryGoesBackToTheOnlyServer(t *testing.T) {
	good := healthy(5)
	calls := 0
	once := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			http.Error(w, "loading model", http.StatusServiceUnavailable)
			return
		}
		good.ServeHTTP(w, r)
	})
	h := start(t, retrying, once)

	resp := h.chat(t, context.Background(), streamed)
	if got := readStream(t, resp.Body); resp.StatusCode != http.StatusOK || got.text != fakeserver.Reply(5) || !got.done {
		t.Fatalf("got %s %q done=%v, want the whole reply on the second try", resp.Status, got.text, got.done)
	}
	h.wantIdle(t)
}

// An error event with a code in the 400s is the model server saying the
// request itself is wrong. Another server would say the same, so the answer
// is passed on as it came and nothing is retried.
func TestRequestRefusedInsideTheStreamIsPassedOnAndNotRetried(t *testing.T) {
	h := start(t, retrying, plays(finish, opening, badRequest, openai.Done), healthy(5))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.failure == nil || got.failure.Message != "bad tool schema" || !got.done {
		t.Errorf("got failure %+v done=%v, want the server's own error event and its [DONE]", got.failure, got.done)
	}
	if n := h.tries(1); n != 0 {
		t.Errorf("the second server was tried %d times, want 0", n)
	}
	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="rejected",source="laptop"} 1`)
	if n := h.dead.count(); n != 0 {
		t.Errorf("a refused request produced %d dead letters, want 0", n)
	}
}

// A retry must never run twice: when the gateway gives up on a silent
// server and moves on, that server must stop working on the request.
func TestServerTheGatewayGaveUpOnStopsGenerating(t *testing.T) {
	silent := fakeserver.New(fakeserver.Config{Behavior: fakeserver.Behavior{PromptTokensPerSecond: 0.01}}) // minutes to read any prompt
	h := start(t, retrying, silent.Handler(), healthy(5))

	resp := h.chat(t, context.Background(), streamed)
	if got := readStream(t, resp.Body); got.text != fakeserver.Reply(5) || !got.done {
		t.Fatalf("got %q done=%v, want the whole reply from the second server", got.text, got.done)
	}
	eventually(t, "the silent server stops working on the request", func() bool {
		s := silent.Stats()
		return s.Started == 1 && s.Canceled == 1 && s.InFlight == 0
	})
}

// The limit is on silence, not on the length of a reply. These replies take
// three times the limit and must still arrive whole.
func TestSlowReplyIsNotMistakenForSilence(t *testing.T) {
	for kind, body := range map[string]string{"streamed": streamed, "unstreamed": unstreamed} {
		t.Run(kind, func(t *testing.T) {
			slow := fakeserver.New(fakeserver.Config{Behavior: fakeserver.Behavior{ReplyTokens: 45, TokensPerSecond: 50}}) // 900ms
			h := start(t, retrying, slow.Handler())

			resp := h.chat(t, context.Background(), body)
			if kind == "streamed" {
				if got := readStream(t, resp.Body); got.text != fakeserver.Reply(45) || !got.done {
					t.Errorf("got %q done=%v failure=%+v, want the whole 45-token reply", got.text, got.done, got.failure)
				}
			} else if text := readWhole(t, resp); text != fakeserver.Reply(45) {
				t.Errorf("got %q, want the whole 45-token reply", text)
			}
			if n := slow.Stats().Started; n != 1 {
				t.Errorf("the server was tried %d times, want 1", n)
			}
		})
	}
}

// The limit is on the server's silence. A client that stops reading for a
// while, with a reply too big to sit in the buffers between them, makes the
// gateway stop reading too. That pause must not be held against the server.
func TestSlowClientIsNotMistakenForASilentServer(t *testing.T) {
	const events = 60
	big := token(strings.Repeat("x", 200_000)) // 12 MB in all
	server := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = openai.WriteEvent(w, []byte(opening))
		for range events {
			if openai.WriteEvent(w, []byte(big)) != nil {
				return
			}
		}
		_ = openai.WriteEvent(w, []byte(openai.Done))
	})
	h := start(t, retrying, server)

	resp := h.chat(t, context.Background(), streamed)
	time.Sleep(3 * retrying.IdleTimeout) // the client pauses; the server does not
	got := readStream(t, resp.Body)
	if got.events != events+2 || !got.done || got.failure != nil {
		t.Errorf("got %d events done=%v failure=%+v, want all %d and [DONE]", got.events, got.done, got.failure, events+2)
	}
	h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
}

// Events are held back only while they are known to be empty. Output under
// a name the gateway has never heard of must reach the client as it is
// produced, not wait for the first text.
func TestOutputUnderAnUnknownNameIsPassedOnAtOnce(t *testing.T) {
	answer := make(chan struct{})
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = openai.WriteEvent(w, []byte(opening))
		_ = openai.WriteEvent(w, []byte(unknownOutput))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-answer:
		case <-r.Context().Done():
		}
		_ = openai.WriteEvent(w, []byte(token("answer")))
		_ = openai.WriteEvent(w, []byte(openai.Done))
	})
	h := start(t, knobs{MaxAttempts: 1}, server)

	resp := h.chat(t, context.Background(), streamed)
	events := openai.NewEventReader(resp.Body)
	for range 2 { // the opening and the unknown output, while the server has not answered yet
		if data, err := events.Next(); err != nil || strings.Contains(string(data), "answer") {
			t.Fatalf("got %q (%v), want the unknown output before the server sends its answer", data, err)
		}
	}
	close(answer)
	if got := readEvents(t, events); got.text != "answer" || !got.done {
		t.Errorf("got %q done=%v, want the answer and [DONE]", got.text, got.done)
	}
}

func TestClientLeavingBetweenTriesHoldsNothing(t *testing.T) {
	patient := retrying
	patient.RetryBackoff = time.Minute
	h := start(t, patient, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone := make(chan error, 1)
	go func() {
		resp, err := h.do(ctx, streamed)
		if err == nil {
			resp.Body.Close()
		}
		gone <- err
	}()
	eventually(t, "the first try fails", func() bool { return h.tries(0) == 1 })

	cancel() // the client goes away while the gateway waits to retry

	if err := <-gone; err == nil {
		t.Fatal("the request returned a reply, want it canceled")
	}
	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="canceled",source="laptop"} 1`)
	if n := h.tries(0); n != 1 {
		t.Errorf("the server was tried %d times after the client left, want 1", n)
	}
	if n := h.dead.count(); n != 0 {
		t.Errorf("a client going away produced %d dead letters, want 0", n)
	}
}

// ---- model servers that fail on cue ----

// healthy is a fake model server that answers every request with n tokens.
func healthy(n int) http.Handler {
	return fakeserver.New(fakeserver.Config{Behavior: fakeserver.Behavior{ReplyTokens: n}}).Handler()
}

// token is one event of reply text.
func token(text string) string {
	return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":%q},"finish_reason":null}]}`, text)
}

// plays is a model server that answers every request with the same events
// and then ends the reply in the given way.
func plays(end func(http.ResponseWriter, *http.Request), events ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for _, e := range events {
			_ = openai.WriteEvent(w, []byte(e))
		}
		_ = rc.Flush()
		end(w, r)
	})
}

// Ways for plays to end a reply.
var (
	// finish closes the reply in good order.
	finish = func(http.ResponseWriter, *http.Request) {}
	// cut drops the connection, as a server that dies does.
	cut = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	// hang sends nothing more and keeps the connection open.
	hang = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
)

// ---- harness ----

// knobs are the gateway settings these tests vary.
type knobs struct {
	MaxAttempts  int
	RetryBackoff time.Duration
	IdleTimeout  time.Duration
	// StallTimeout is the limit on silence once a reply has begun. Zero
	// leaves IdleTimeout in force for the whole reply.
	StallTimeout time.Duration
	// Admits, if above 0, is how many tries get a server. The waiting
	// line then says there is none, as it does when the last server has
	// left the list.
	Admits int
}

// retrying is the settings most tests use: short enough to keep tests fast,
// long enough that a healthy server on a busy machine is not called silent.
var retrying = knobs{MaxAttempts: 3, RetryBackoff: 40 * time.Millisecond, IdleTimeout: 300 * time.Millisecond}

type harness struct {
	url  string
	dead *deadLetters
	line *inOrder // the waiting line, which notes what each try asked it for

	mu     sync.Mutex
	asked  []int      // requests each server has received
	bodies [][]string // what each of those requests asked, in order
}

// start runs a gateway in front of the given model servers, named s1, s2
// and so on, each with one slot. A nil server is one that is switched off.
// A request's first try always goes to s1, and each later try to the next
// server that has not failed it (see inOrder).
func start(t *testing.T, k knobs, upstreams ...http.Handler) *harness {
	t.Helper()
	h := &harness{dead: &deadLetters{}, asked: make([]int, len(upstreams)), bodies: make([][]string, len(upstreams))}
	var servers []core.Server
	var running []*httptest.Server
	t.Cleanup(func() {
		// Cut every connection first, so a failing test reports and does
		// not hang on a request stuck between the gateway and a server.
		for _, ts := range running {
			ts.CloseClientConnections()
		}
		for _, ts := range running {
			ts.Close()
		}
	})
	for i, up := range upstreams {
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			h.mu.Lock()
			h.asked[i]++
			h.bodies[i] = append(h.bodies[i], string(body))
			h.mu.Unlock()
			up.ServeHTTP(w, r)
		}))
		ts.Config.ErrorLog = log.New(io.Discard, "", 0)
		ts.Start()
		if up == nil {
			ts.Close() // its address now refuses connections
		} else {
			running = append(running, ts)
		}
		servers = append(servers, core.Server{ID: core.ServerID(fmt.Sprintf("s%d", i+1)), URL: ts.URL, Slots: 1, CacheTokens: 10_000})
	}
	h.line = &inOrder{Admitter: admission.NewMemory(registry.Static(servers), admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1}), servers: servers, limit: k.Admits}
	keys, err := auth.NewKeyring(map[string]core.Source{"key": {Name: "laptop", Priority: core.Interactive}})
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	gw := httptest.NewUnstartedServer(gateway.New(gateway.Deps{
		Keys:         keys,
		Admitter:     h.line,
		DeadLetters:  h.dead,
		Estimator:    tokens.Rough{},
		Metrics:      metrics.New(reg),
		Gatherer:     reg,
		Models:       []string{"fake-model"},
		MaxBodyBytes: 1 << 20,
		Upstream:     &http.Client{},
		MaxAttempts:  k.MaxAttempts,
		RetryBackoff: k.RetryBackoff,
		IdleTimeout:  k.IdleTimeout,
		StallTimeout: k.StallTimeout,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	gw.Config.ErrorLog = log.New(io.Discard, "", 0)
	gw.Start()
	running = append(running, gw)
	h.url = gw.URL
	return h
}

// inOrder makes the waiting line try the servers in the order they are
// listed. These tests are about what the gateway does when a server fails,
// so they need to know which server is tried first, and the routing rule
// would otherwise choose by a hash of the conversation. It works by telling
// the line to avoid every server but the first that has not failed the
// request.
type inOrder struct {
	admission.Admitter
	servers []core.Server

	limit   int // how many tries get a server, if above 0 (knobs.Admits)
	mu      sync.Mutex
	granted int
	asked   []admission.Request // what each try asked the line for, in order
}

// tries is what each try of the requests so far asked the line for.
func (a *inOrder) tries() []admission.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

func (a *inOrder) Admit(ctx context.Context, req admission.Request) (admission.Lease, error) {
	a.mu.Lock()
	a.asked = append(a.asked, req)
	a.granted++
	out := a.limit > 0 && a.granted > a.limit
	a.mu.Unlock()
	if out {
		return nil, admission.ErrNoServers
	}
	next := slices.IndexFunc(a.servers, func(s core.Server) bool { return !slices.Contains(req.Avoid, s.ID) })
	if next >= 0 {
		req.Avoid = nil
		for i, s := range a.servers {
			if i != next {
				req.Avoid = append(req.Avoid, s.ID)
			}
		}
	}
	return a.Admitter.Admit(ctx, req)
}

// asks is the body of each request server i (from 0) has received.
func (h *harness) asks(i int) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bodies[i])
}

// tries is how many requests server i (from 0) has received.
func (h *harness) tries(i int) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked[i]
}

// chat sends one chat request through the gateway.
func (h *harness) chat(t *testing.T, ctx context.Context, body string) *http.Response {
	t.Helper()
	resp, err := h.do(ctx, body)
	if err != nil {
		t.Fatalf("request to the gateway: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// do is chat for use outside the test's own goroutine.
func (h *harness) do(ctx context.Context, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer key")
	return client.Do(req)
}

// client gives up on a reply after a few seconds, so that a gateway which
// hangs makes a test fail and stop instead of hanging with it.
var client = &http.Client{Timeout: 5 * time.Second}

// get reads one of the gateway's own pages, as an operator would.
func (h *harness) get(path string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, h.url+path, nil)
	req.Header.Set("Authorization", "Bearer key")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return string(raw), err
}

// wantIdle checks that no slot or token is held and nobody is waiting.
func (h *harness) wantIdle(t *testing.T) {
	t.Helper()
	eventually(t, "every slot is free again", func() bool {
		page, err := h.get("/debug/admission")
		var snap admission.Snapshot
		if err != nil || json.Unmarshal([]byte(page), &snap) != nil {
			return false
		}
		for _, u := range snap.Servers {
			if u.SlotsInUse != 0 || u.TokensReserved != 0 {
				return false
			}
		}
		return snap.Waiting == 0
	})
}

// wantMetric checks that the gateway's /metrics page has the given line.
func (h *harness) wantMetric(t *testing.T, line string) {
	t.Helper()
	var page string
	deadline := time.Now().Add(2 * time.Second)
	for {
		page, _ = h.get("/metrics")
		if strings.Contains(page, line+"\n") {
			return
		}
		if time.Now().After(deadline) {
			var ours []string
			for _, l := range strings.Split(page, "\n") {
				if strings.HasPrefix(l, "gateway_requests_total") || strings.HasPrefix(l, "gateway_server_failures_total") {
					ours = append(ours, l)
				}
			}
			t.Errorf("/metrics has no line %q; it has:\n%s", line, strings.Join(ours, "\n"))
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type stream struct {
	events    int           // how many events arrived, [DONE] included
	text      string        // all reply text, in order
	reasoning string        // all reasoning, in order
	calls     []toolCall    // the tool calls, put together from their pieces
	ids       []string      // each different reply ID the events carried
	finish    string        // how the reply says it finished
	usage     *openai.Usage // the token counts, if the reply carried them
	done      bool          // the stream ended with [DONE]
	failure   *openai.Error // an error event, if one arrived
}

// toolCall is one tool call as a client puts it together from a stream.
type toolCall struct {
	ids, names []string // every ID and name the pieces carried: one of each in a sound call
	arguments  string   // the argument fragments joined
}

// readStream reads a streamed reply to its end.
func readStream(t *testing.T, body io.Reader) stream {
	t.Helper()
	return readEvents(t, openai.NewEventReader(body))
}

// readEvents reads what is left of a streamed reply.
func readEvents(t *testing.T, events *openai.EventReader) stream {
	t.Helper()
	var s stream
	for {
		data, err := events.Next()
		if err != nil {
			return s // the connection closed
		}
		s.add(t, data)
	}
}

// add takes in one event of a streamed reply.
func (s *stream) add(t *testing.T, data []byte) {
	t.Helper()
	s.events++
	if string(data) == openai.Done {
		s.done = true
		return
	}
	var event struct {
		openai.Chunk
		Error *openai.Error `json:"error"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Errorf("stream event is not JSON: %q", data)
		return
	}
	// Reasoning also arrives under an older name, which clients read too.
	var older struct {
		Choices []struct {
			Delta struct {
				Reasoning string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &older) == nil && len(older.Choices) > 0 {
		s.reasoning += older.Choices[0].Delta.Reasoning
	}
	if event.Error != nil {
		s.failure = event.Error
	}
	if event.ID != "" && !slices.Contains(s.ids, event.ID) {
		s.ids = append(s.ids, event.ID)
	}
	if event.Usage != nil {
		s.usage = event.Usage
	}
	if len(event.Choices) == 0 {
		return
	}
	if reason := event.Choices[0].FinishReason; reason != nil {
		s.finish = *reason
	}
	delta := event.Choices[0].Delta
	if delta == nil {
		return
	}
	s.text += delta.Content
	s.reasoning += delta.Reasoning
	var pieces []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if len(delta.ToolCalls) > 0 && json.Unmarshal(delta.ToolCalls, &pieces) != nil {
		t.Errorf("tool call piece is not readable: %s", delta.ToolCalls)
	}
	for _, p := range pieces {
		for len(s.calls) <= p.Index {
			s.calls = append(s.calls, toolCall{})
		}
		call := &s.calls[p.Index]
		if p.ID != "" {
			call.ids = append(call.ids, p.ID)
		}
		if p.Function.Name != "" {
			call.names = append(call.names, p.Function.Name)
		}
		call.arguments += p.Function.Arguments
	}
}

// readWhole reads the text of an unstreamed reply.
func readWhole(t *testing.T, resp *http.Response) string {
	t.Helper()
	var reply openai.Chunk
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || len(reply.Choices) != 1 || reply.Choices[0].Message == nil {
		t.Fatalf("%s reply is not a whole chat reply (%v): %+v", resp.Status, err, reply)
	}
	return reply.Choices[0].Message.Content
}

// readError reads the error body of a failed request.
func readError(t *testing.T, resp *http.Response) openai.Error {
	t.Helper()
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
