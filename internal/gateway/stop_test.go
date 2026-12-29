package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/gateway"
)

// slowChat stands in for the gateway: a chat request that ends when release
// is closed, and everything else answered at once.
func slowChat(release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			<-release
		}
		_, _ = io.WriteString(w, "ok")
	})
}

// serve runs a stoppable gateway the way cmd/gateway does.
func serve(t *testing.T, stopper *gateway.Stopper) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(stopper)
	ts.Config.ConnContext = stopper.Connection
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

// anew is a client that opens a new connection for every request.
var anew = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

func do(t *testing.T, client *http.Client, method, url string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// A gateway told to stop turns its sign to "closed": the health check fails,
// so nobody new is sent. During the handover a request that still arrives
// is served. After it a chat request on a new connection is refused and
// told to come back, while heartbeats are still taken. A connection that
// was open before the gateway was told to stop may bring one last request:
// its client was never asked to close it. The gateway is done only when
// the last chat request it let in is.
func TestAStoppingGatewayFinishesWhatItHas(t *testing.T) {
	const handover = time.Second
	release := make(chan struct{})
	stopper := gateway.Stoppable(slowChat(release))
	url := serve(t, stopper)
	// Also when the test fails, or closing the server waits for the
	// requests for ever. Registered last, so it runs first.
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	health := func() int { return do(t, anew, http.MethodGet, url+"/healthz").StatusCode }

	// A client that keeps its connection, opened before the stop.
	kept := &http.Client{Transport: &http.Transport{}}
	if got := do(t, kept, http.MethodGet, url+"/healthz").StatusCode; got != http.StatusOK {
		t.Fatalf("before stopping, the health check answered %d, want 200", got)
	}

	let := make(chan int, 2) // the answers to the chat requests that were let in
	go func() { let <- do(t, anew, http.MethodPost, url+"/v1/chat/completions").StatusCode }()
	// Give the request time to arrive: Stop must wait for it.
	time.Sleep(100 * time.Millisecond)
	stopped := make(chan struct{})
	go func() { stopper.Stop(context.Background(), handover); close(stopped) }()

	for deadline := time.Now().Add(handover / 2); health() != http.StatusServiceUnavailable; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("while stopping, the health check still answers 200, want 503 so that no new requests are sent")
		}
	}
	go func() { let <- do(t, anew, http.MethodPost, url+"/v1/chat/completions").StatusCode }() // arrives in the handover
	heartbeat := do(t, anew, http.MethodPut, url+"/servers/s1")
	if heartbeat.StatusCode != http.StatusOK {
		t.Errorf("while stopping, a heartbeat answered %d, want it taken: the waiting line still needs its servers", heartbeat.StatusCode)
	}
	if !heartbeat.Close {
		t.Error("while stopping, an answer did not close its connection, so the client's next request would come here again")
	}

	time.Sleep(handover + 100*time.Millisecond)
	// A request that is let in would wait for ever, so it is given a
	// second to be refused.
	refused, giveUp := context.WithTimeout(context.Background(), time.Second)
	defer giveUp()
	req, _ := http.NewRequestWithContext(refused, http.MethodPost, url+"/v1/chat/completions", nil)
	late, err := anew.Do(req)
	if err != nil {
		t.Fatalf("after the handover a chat request on a new connection was let in and not answered within a second (%v), want it refused with 503", err)
	}
	late.Body.Close()
	if late.StatusCode != http.StatusServiceUnavailable || late.Header.Get("Retry-After") == "" {
		t.Errorf("after the handover a chat request on a new connection answered %d with Retry-After %q, want 503 and a time to come back", late.StatusCode, late.Header.Get("Retry-After"))
	}
	if got := do(t, anew, http.MethodPut, url+"/servers/s1").StatusCode; got != http.StatusOK {
		t.Errorf("after the handover a heartbeat answered %d, want it taken until the gateway is done", got)
	}

	// The kept connection brings its one last request, also this late.
	reused := false
	trace := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused }})
	last := make(chan *http.Response, 1)
	go func() {
		req, _ := http.NewRequestWithContext(trace, http.MethodPost, url+"/v1/chat/completions", nil)
		resp, err := kept.Do(req)
		if err != nil {
			t.Error(err)
			last <- nil
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		last <- resp
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("Stop returned while chat requests were still running")
	default:
	}

	letGo()
	for range 2 {
		if got := <-let; got != http.StatusOK {
			t.Errorf("a chat request that was let in answered %d, want 200", got)
		}
	}
	if resp := <-last; resp != nil {
		if !reused {
			t.Fatal("the test's kept connection was not used again, so it shows nothing about one")
		}
		if resp.StatusCode != http.StatusOK || !resp.Close {
			t.Errorf("after the handover a request on a connection opened before the stop answered %d (asked to close: %v), want 200 and to be asked to close", resp.StatusCode, resp.Close)
		}
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the last chat request ended")
	}
}

// Clients that check no health keep sending straight to a gateway that was
// told to stop, so that some request is always running. The gateway must
// still empty: once the handover is over it lets nobody new in, and it is
// done as soon as the last request it let in is.
func TestAStoppingGatewayEmptiesWhileClientsKeepSending(t *testing.T) {
	const handover, reply = 300 * time.Millisecond, 100 * time.Millisecond
	stopper := gateway.Stoppable(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(reply)
		_, _ = io.WriteString(w, "ok")
	}))
	url := serve(t, stopper)

	var mu sync.Mutex
	answers := map[int]int{} // how many requests got each status
	over := make(chan struct{})
	var clients sync.WaitGroup
	for i := range 4 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			time.Sleep(time.Duration(i) * reply / 4) // out of step
			for {
				select {
				case <-over:
					return
				default:
				}
				// Connections are kept where the gateway allows it, as
				// most clients do.
				resp := do(t, http.DefaultClient, http.MethodPost, url+"/v1/chat/completions")
				mu.Lock()
				answers[resp.StatusCode]++
				mu.Unlock()
				if resp.StatusCode != http.StatusOK {
					time.Sleep(10 * time.Millisecond) // a refused client comes back, but not in a tight loop
				}
			}
		}()
	}
	time.Sleep(2 * reply)

	limit, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	stopper.Stop(limit, handover)
	took := time.Since(start)
	close(over)
	clients.Wait()

	if took > handover+reply+time.Second {
		t.Errorf("with clients that keep sending, Stop took %v, want it done soon after the %v handover and one %v reply", took, handover, reply)
	}
	if took < handover {
		t.Errorf("Stop took %v, want it to serve new requests for the whole %v handover", took, handover)
	}
	mu.Lock()
	defer mu.Unlock()
	if answers[http.StatusOK] == 0 || answers[http.StatusServiceUnavailable] == 0 || len(answers) != 2 {
		t.Errorf("the clients' requests were answered %v (status: how many), want only 200 for the ones let in and 503 for the ones after the handover", answers)
	}
}

func TestStopGivesUpAtItsLimit(t *testing.T) {
	const handover = 100 * time.Millisecond
	release := make(chan struct{})
	stopper := gateway.Stoppable(slowChat(release))
	url := serve(t, stopper)
	t.Cleanup(func() { close(release) }) // first, or closing the server waits for the request for ever

	go func() {
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", nil)
		if resp, err := anew.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond)
	// stop is how long Stop takes with that limit. A Stop that ignores its
	// limit would never return, so the test gives up on it after 5 s.
	stop := func(limit, handover time.Duration) time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		start, done := time.Now(), make(chan struct{})
		go func() { stopper.Stop(ctx, handover); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("5 s after it was called with a limit of %v, Stop has not returned", limit)
		}
		return time.Since(start)
	}
	if took := stop(300*time.Millisecond, handover); took < 250*time.Millisecond || took > time.Second {
		t.Errorf("with a request that never ends, Stop took %v, want it to give up at its 300 ms limit", took)
	}
	// The limit also holds while the handover is still running.
	if took := stop(50*time.Millisecond, time.Minute); took > time.Second {
		t.Errorf("with a limit shorter than the handover, Stop took %v, want it to give up at its 50 ms limit", took)
	}
}

// With nothing running, a gateway told to stop still serves for the whole
// handover: requests may be on their way to it.
func TestStopWithNothingRunningLastsTheHandover(t *testing.T) {
	const handover = 200 * time.Millisecond
	stopper := gateway.Stoppable(slowChat(nil))
	start := time.Now()
	stopper.Stop(context.Background(), handover)
	if took := time.Since(start); took < handover || took > handover+500*time.Millisecond {
		t.Errorf("with nothing running, Stop took %v, want the %v handover and no more", took, handover)
	}
}
