package frontdoor_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/frontdoor"
	"github.com/alanyangrice/agentgate/internal/openai"
)

// Health checks run every 10 ms in these tests. A gateway is taken out of
// use after 2 failed checks and used again after 3 good ones.
const checkEvery = 10 * time.Millisecond

// stub stands in for a gateway. A test sets how it answers chat requests
// and whether it passes its health check.
type stub struct {
	*httptest.Server
	healthy atomic.Bool
	chat    atomic.Pointer[http.HandlerFunc]

	mu     sync.Mutex
	bodies []string // the body of every chat request it was sent
}

func newStub(t *testing.T, chat http.HandlerFunc) *stub {
	t.Helper()
	s := &stub{}
	s.healthy.Store(true)
	s.chat.Store(&chat)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if !s.healthy.Load() {
				<-r.Context().Done() // a gateway that hangs says nothing
				return
			}
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(body))
		s.mu.Unlock()
		(*s.chat.Load())(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// asked is how many chat requests the stub has been sent.
func (s *stub) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// says answers every request with a short unstreamed reply.
func says(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, text) }
}

// dies closes the connection without answering, as a gateway killed while
// the request waits in its line does.
func dies(w http.ResponseWriter, _ *http.Request) {
	conn, _, _ := http.NewResponseController(w).Hijack()
	_ = conn.Close()
}

// hangs never answers, as a gateway whose process is frozen does.
func hangs(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// streamsThen sends the events as a streamed reply and then runs after
// with the connection still open.
func streamsThen(after func(w http.ResponseWriter, r *http.Request), events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			_, _ = io.WriteString(w, "data: "+e+"\n\n")
		}
		_ = http.NewResponseController(w).Flush()
		after(w, r)
	}
}

// open starts a front door before the gateways, the first one preferred,
// and returns its address.
func open(t *testing.T, gateways ...*stub) string {
	t.Helper()
	cfg := frontdoor.Config{CheckEvery: checkEvery, Fall: 2, Rise: 3, MaxBodyBytes: 1 << 20, Log: slog.New(slog.DiscardHandler)}
	for _, g := range gateways {
		u, err := url.Parse(g.URL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Gateways = append(cfg.Gateways, u)
	}
	door := frontdoor.New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go door.Watch(ctx)
	front := httptest.NewServer(door)
	t.Cleanup(front.Close)
	return front.URL
}

// answer is what a client saw of one request.
type answer struct {
	status  int
	body    string
	gateway string // which gateway answered, from the X-Gateway header
	err     error  // why reading the answer failed, if it did
}

func ask(t *testing.T, front, body string) answer {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, front+"/v1/chat/completions?trace=1", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer some-key")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return answer{err: err}
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, body: string(got), gateway: resp.Header.Get("X-Gateway"), err: err}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func inUse(t *testing.T, front string) string {
	t.Helper()
	resp, err := http.Get(front + "/frontdoor/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s frontdoor.Status
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s.InUse
}

func TestRequestsGoToTheFirstGatewayWhileItIsHealthy(t *testing.T) {
	first, second := newStub(t, says("from the first")), newStub(t, says("from the second"))
	front := open(t, first, second)
	for range 5 {
		if got := ask(t, front, "{}"); got.status != 200 || got.body != "from the first" || got.gateway != first.URL {
			t.Fatalf("got %+v, want an answer from the first gateway", got)
		}
	}
	if second.asked() != 0 {
		t.Fatalf("the standby gateway was sent %d requests, want none", second.asked())
	}
	if got := inUse(t, front); got != first.URL {
		t.Fatalf("status says %s is in use, want the first gateway %s", got, first.URL)
	}
}

func TestRequestAndAnswerPassThroughUnchanged(t *testing.T) {
	var got *http.Request
	first := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Header().Set("X-Request-Id", "req-7")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"type":"overloaded_error"}}`)
	})
	second := newStub(t, says("from the second"))
	front := open(t, first, second)

	req, _ := http.NewRequest(http.MethodPost, front+"/v1/chat/completions?trace=1", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer some-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if got.Method != http.MethodPost || got.URL.Path != "/v1/chat/completions" || got.URL.RawQuery != "trace=1" || got.Header.Get("Authorization") != "Bearer some-key" {
		t.Errorf("the gateway was sent %s %s with key %q", got.Method, got.URL, got.Header.Get("Authorization"))
	}
	if first.bodies[0] != `{"model":"m"}` {
		t.Errorf("the gateway was sent the body %q", first.bodies[0])
	}
	// A gateway that answers with an error has answered. Its error is the
	// client's to see, and the other gateway is not asked.
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "5" || resp.Header.Get("X-Request-Id") != "req-7" || string(body) != `{"error":{"type":"overloaded_error"}}` {
		t.Errorf("the client got %d %v %q, want the gateway's own 503 unchanged", resp.StatusCode, resp.Header, body)
	}
	if second.asked() != 0 {
		t.Errorf("a request the first gateway refused was tried on the second")
	}
}

func TestGatewayThatCannotBeReachedIsSkippedAndTheClientSeesNothing(t *testing.T) {
	first, second := newStub(t, says("from the first")), newStub(t, says("from the second"))
	front := open(t, first, second)
	first.Close()
	if got := ask(t, front, "{}"); got.status != 200 || got.body != "from the second" || got.gateway != second.URL {
		t.Fatalf("got %+v, want a normal answer from the second gateway", got)
	}
}

func TestGatewayThatDiesBeforeAnsweringIsRetriedOnTheOtherWithTheWholeRequest(t *testing.T) {
	first, second := newStub(t, dies), newStub(t, says("from the second"))
	front := open(t, first, second)
	body := `{"messages":"` + strings.Repeat("long prompt ", 5000) + `"}`
	if got := ask(t, front, body); got.status != 200 || got.body != "from the second" {
		t.Fatalf("got %+v, want a normal answer from the second gateway", got)
	}
	if first.asked() != 1 || second.asked() != 1 || second.bodies[0] != body {
		t.Fatalf("the first gateway was sent %d requests and the second %d; want one each, and the second to get the whole body", first.asked(), second.asked())
	}
}

func TestFailedGatewayIsNotTriedAgainUntilItPassesItsHealthChecks(t *testing.T) {
	first, second := newStub(t, dies), newStub(t, says("from the second"))
	front := open(t, first, second)
	first.healthy.Store(false)
	ask(t, front, "{}") // finds out that the first gateway is down
	for range 5 {
		ask(t, front, "{}")
	}
	if first.asked() != 1 {
		t.Fatalf("the failed gateway was sent %d requests, want only the one that found it down", first.asked())
	}
	if got := inUse(t, front); got != second.URL {
		t.Fatalf("status says %s is in use, want the second gateway", got)
	}

	// It comes back. It is used again, but only after three good checks.
	answers := says("from the first")
	first.chat.Store(&answers)
	back := time.Now()
	first.healthy.Store(true)
	eventually(t, "the first gateway is in use again", func() bool { return inUse(t, front) == first.URL })
	if waited := time.Since(back); waited < 2*checkEvery {
		t.Fatalf("the gateway was used again %v after it came back, before three checks %v apart could pass", waited, checkEvery)
	}
	if got := ask(t, front, "{}"); got.body != "from the first" {
		t.Fatalf("got %+v, want the first gateway to answer again", got)
	}
}

func TestNoGatewayReachableIsAPlain502(t *testing.T) {
	first, second := newStub(t, dies), newStub(t, dies)
	front := open(t, first, second)
	got := ask(t, front, "{}")
	var failed openai.ErrorBody
	if got.status != 502 || json.Unmarshal([]byte(got.body), &failed) != nil || failed.Error.Type != openai.ErrUpstream {
		t.Fatalf("got %+v, want 502 with an upstream_error body", got)
	}
	// Gateways believed to be down are still tried, the preferred first.
	recovered := says("from the first")
	first.chat.Store(&recovered)
	if got := ask(t, front, "{}"); got.body != "from the first" {
		t.Fatalf("got %+v, want the first gateway tried again though it is marked down", got)
	}
}

func TestGatewayThatDiesMidReplyEndsTheStreamWithAnErrorEventAndNoHalfEvent(t *testing.T) {
	first := newStub(t, streamsThen(func(w http.ResponseWriter, _ *http.Request) {
		// Half an event, then the gateway is gone.
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"cut he`)
		_ = http.NewResponseController(w).Flush()
		conn, _, _ := http.NewResponseController(w).Hijack()
		_ = conn.Close()
	}, `{"n":1}`, `{"n":2}`))
	second := newStub(t, says("from the second"))
	front := open(t, first, second)

	got := ask(t, front, "{}")
	var events []string
	reader := openai.NewEventReader(strings.NewReader(got.body))
	for {
		data, err := reader.Next()
		if err != nil {
			if err != io.EOF {
				t.Fatalf("the stream the client got does not end between events: %v\n%s", err, got.body)
			}
			break
		}
		events = append(events, string(data))
	}
	if got.status != 200 || len(events) != 3 || events[0] != `{"n":1}` || events[1] != `{"n":2}` {
		t.Fatalf("the client got status %d and events %q, want the two whole events and then an error event", got.status, events)
	}
	var failed openai.ErrorBody
	if json.Unmarshal([]byte(events[2]), &failed) != nil || failed.Error.Type != openai.ErrUpstream {
		t.Fatalf("the last event is %q, want an upstream_error", events[2])
	}
	if strings.Contains(got.body, "cut he") || strings.Contains(got.body, openai.Done) {
		t.Fatalf("the client was sent half an event, or [DONE] after a cut-off reply:\n%s", got.body)
	}
	if second.asked() != 0 {
		t.Fatal("a reply that had started was sent again to the other gateway")
	}
}

func TestUnstreamedAnswerCutShortIsNotPassedOffAsWhole(t *testing.T) {
	first := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"half":`)
		_ = http.NewResponseController(w).Flush()
		conn, _, _ := http.NewResponseController(w).Hijack()
		_ = conn.Close()
	})
	front := open(t, first, newStub(t, says("from the second")))
	if got := ask(t, front, "{}"); got.err == nil {
		t.Fatalf("the client read %q with no error, want the read to fail because the answer was cut short", got.body)
	}
}

func TestGatewayThatStopsAnsweringLosesItsWaitingRequestsToTheOther(t *testing.T) {
	first, second := newStub(t, hangs), newStub(t, says("from the second"))
	front := open(t, first, second)
	answered := make(chan answer, 1)
	go func() { answered <- ask(t, front, "{}") }()
	eventually(t, "the request is waiting at the first gateway", func() bool { return first.asked() == 1 })
	select {
	case got := <-answered:
		t.Fatalf("the request was answered while its gateway still passed health checks: %+v", got)
	case <-time.After(5 * checkEvery):
		// Waiting is not failing: a healthy gateway may keep a request
		// in line for minutes.
	}
	first.healthy.Store(false)
	if got := <-answered; got.status != 200 || got.body != "from the second" {
		t.Fatalf("got %+v, want the request moved to the second gateway once the first failed its checks", got)
	}
}

func TestGatewayThatStopsAnsweringMidReplyEndsTheStream(t *testing.T) {
	first := newStub(t, streamsThen(hangs, `{"n":1}`))
	front := open(t, first, newStub(t, says("from the second")))
	answered := make(chan answer, 1)
	go func() { answered <- ask(t, front, "{}") }()
	eventually(t, "the reply has started", func() bool { return first.asked() == 1 })
	first.healthy.Store(false)
	got := <-answered
	if !strings.HasPrefix(got.body, "data: {\"n\":1}\n\n") || !strings.Contains(got.body, openai.ErrUpstream) || strings.Contains(got.body, openai.Done) {
		t.Fatalf("got %+v, want the first event, then an error event and no [DONE]", got)
	}
}

// A gateway that is told to stop closes its door to new connections and
// finishes the replies it has. That is how a planned restart looks. The
// requests it has not begun to answer cannot stay: it will be gone soon.
func TestGatewayThatIsShuttingDownFinishesItsRepliesAndHandsOnWhatItHasNotBegun(t *testing.T) {
	finish := make(chan struct{})
	end := "data: {\"n\":2}\n\ndata: " + openai.Done + "\n\n"
	begun := streamsThen(func(w http.ResponseWriter, _ *http.Request) {
		<-finish
		_, _ = io.WriteString(w, end)
	}, `{"n":1}`)
	var asked atomic.Int32
	first := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 1 {
			begun(w, r)
			return
		}
		hangs(w, r) // every later request waits in line
	})
	letFinish := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(letFinish) // so that a failure here does not leave the stub waiting
	second := newStub(t, says("from the second"))
	front := open(t, first, second)
	running, waiting := make(chan answer, 1), make(chan answer, 1)
	go func() { running <- ask(t, front, "{}") }()
	eventually(t, "the reply has started", func() bool { return first.asked() == 1 })
	go func() { waiting <- ask(t, front, "{}") }()
	eventually(t, "a second request waits at the first gateway", func() bool { return first.asked() == 2 })

	// Shutdown is what a gateway does on SIGTERM: it takes no new
	// connections and waits for the requests it has.
	go func() { _ = first.Config.Shutdown(context.Background()) }()
	if got := <-waiting; got.status != http.StatusOK || got.body != "from the second" {
		t.Fatalf("the request that was waiting at the first gateway: got %+v, want it answered by the second with no sign of the move", got)
	}
	if got := ask(t, front, "{}"); got.body != "from the second" {
		t.Fatalf("a request sent while the first gateway shuts down: got %+v, want it answered by the second", got)
	}
	time.Sleep(10 * checkEvery) // many more failed checks than take a gateway out of use
	letFinish()
	got := <-running
	if got.err != nil || got.body != "data: {\"n\":1}\n\n"+end || got.gateway != first.URL {
		t.Fatalf("the reply that was running: got %+v, want it whole from the first gateway", got)
	}
}

func TestReplyIsPassedOnAsItArrives(t *testing.T) {
	finish := make(chan struct{})
	first := newStub(t, streamsThen(func(w http.ResponseWriter, _ *http.Request) {
		<-finish
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}, `{"n":1}`))
	front := open(t, first)
	resp, err := http.Post(front+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// The first event must arrive while the gateway is still holding the
	// rest back.
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: {\"n\":1}\n" {
		t.Fatalf("read %q, %v; want the first event before the reply has ended", line, err)
	}
	close(finish)
}

func TestClientThatLeavesStopsTheRequestAtTheGateway(t *testing.T) {
	stopped := make(chan struct{})
	first := newStub(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(stopped)
	})
	second := newStub(t, says("from the second"))
	front := open(t, first, second)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, front+"/v1/chat/completions", strings.NewReader("{}"))
	go func() { _, _ = http.DefaultClient.Do(req) }()
	eventually(t, "the request is at the gateway", func() bool { return first.asked() == 1 })
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway was not told that the client left")
	}
	// The client leaving says nothing about the gateway's health.
	time.Sleep(5 * checkEvery)
	if got := inUse(t, front); got != first.URL || second.asked() != 0 {
		t.Fatalf("after a client left, %s is in use and the second gateway was sent %d requests; want the first still in use", got, second.asked())
	}
}

func TestRequestBodyOverTheLimitIsRefused(t *testing.T) {
	first := newStub(t, says("from the first"))
	front := open(t, first)
	if got := ask(t, front, strings.Repeat("x", 2<<20)); got.status != http.StatusRequestEntityTooLarge || first.asked() != 0 {
		t.Fatalf("got status %d and the gateway was sent %d requests; want 413 and none", got.status, first.asked())
	}
}
