package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

func do(t *testing.T, method, url string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// A gateway told to stop turns its sign to "closed" and serves everyone
// already inside: the health check fails, so nobody new is sent; heartbeats
// and requests that still arrive are answered; and it is done only when the
// last chat request is.
func TestAStoppingGatewayFinishesWhatItHas(t *testing.T) {
	release := make(chan struct{})
	stopper := gateway.Stoppable(slowChat(release))
	ts := httptest.NewServer(stopper)
	defer ts.Close()

	if resp := do(t, http.MethodGet, ts.URL+"/healthz"); resp.StatusCode != http.StatusOK {
		t.Fatalf("before stopping, the health check answered %d, want 200", resp.StatusCode)
	}

	running := make(chan int, 1)
	go func() { running <- do(t, http.MethodPost, ts.URL+"/v1/chat/completions").StatusCode }()
	stopped := make(chan struct{})
	go func() {
		// Give the request time to arrive: Stop must wait for it.
		time.Sleep(100 * time.Millisecond)
		stopper.Stop(context.Background())
		close(stopped)
	}()
	time.Sleep(300 * time.Millisecond)

	select {
	case <-stopped:
		t.Fatal("Stop returned while a chat request was still running")
	default:
	}
	if resp := do(t, http.MethodGet, ts.URL+"/healthz"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("while stopping, the health check answered %d, want 503 so that no new requests are sent", resp.StatusCode)
	}
	resp := do(t, http.MethodPut, ts.URL+"/servers/s1")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("while stopping, a heartbeat answered %d, want it taken: the waiting line still needs its servers", resp.StatusCode)
	}
	if !resp.Close {
		t.Error("while stopping, an answer did not close its connection, so the client's next request would come here again")
	}

	close(release)
	if got := <-running; got != http.StatusOK {
		t.Errorf("the chat request that was running answered %d, want 200", got)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the last chat request ended")
	}
}

func TestStopDoesNotWaitWhenNothingRunsAndGivesUpAtItsLimit(t *testing.T) {
	release := make(chan struct{})
	stopper := gateway.Stoppable(slowChat(release))
	ts := httptest.NewServer(stopper)
	defer ts.Close()
	defer close(release) // first, or closing the server waits for the request for ever

	start := time.Now()
	stopper.Stop(context.Background())
	if took := time.Since(start); took > 40*time.Millisecond {
		t.Errorf("with nothing running, Stop took %v, want it to return at once", took)
	}

	go func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	stopper.Stop(ctx)
	if took := time.Since(start); took < 150*time.Millisecond || took > time.Second {
		t.Errorf("with a request that never ends, Stop took %v, want it to give up at its 200 ms limit", took)
	}
}
