package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests are about the list of model servers: how a server gets on it,
// and how it falls off.

const (
	serverKey = "test-server-key"
	// A server sends 20 heartbeats in the time it would take to be dropped,
	// so a slow test machine does not drop a live server by accident.
	heartbeat = 25 * time.Millisecond
	dropAfter = 500 * time.Millisecond
)

const hello = `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`

// join runs one more fake model server, which registers itself with the
// gateway and sends heartbeats as the real program does. The returned
// function stops the heartbeats and nothing else: the server still answers,
// as a server would that is alive and cut off from the gateway.
func (c *cluster) join(t *testing.T, id core.ServerID) (fake *fakeserver.Server, silence func()) {
	t.Helper()
	fake, silence = c.announce(t, id, 0)
	eventually(t, "the gateway lists "+string(id), func() bool { return c.lists(t, id) })
	return fake, silence
}

// announce is join for a server that takes loading to become ready, and it
// does not wait for the server to be listed.
func (c *cluster) announce(t *testing.T, id core.ServerID, loading time.Duration) (fake *fakeserver.Server, silence func()) {
	t.Helper()
	fake = fakeserver.New(fakeserver.Config{Model: model, Behavior: c.behavior, StartupDelay: loading})
	ts := httptest.NewServer(fake.Handler())
	c.running = append(c.running, ts)
	ctx, silence := context.WithCancel(context.Background())
	t.Cleanup(silence)
	self := core.Server{ID: id, URL: ts.URL, Slots: serverSlots, CacheTokens: serverCacheTokens}
	state := func() registry.State {
		switch {
		case !fake.Ready():
			return registry.Starting
		case fake.Draining():
			return registry.Draining
		default:
			return registry.Serving
		}
	}
	go registry.Announce(ctx, c.gateway.URL, serverKey, self, state, heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	return fake, silence
}

// lists reports whether the gateway's list of model servers has id on it.
func (c *cluster) lists(t *testing.T, id core.ServerID) bool {
	t.Helper()
	for _, u := range c.snapshot(t).Servers {
		if u.ID == id {
			return true
		}
	}
	return false
}

// ask sends the hello request and returns the HTTP status and the reply.
func (c *cluster) ask(t *testing.T) (int, stream) {
	t.Helper()
	resp := c.chat(t, context.Background(), laptopKey, hello)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, stream{}
	}
	return resp.StatusCode, readStream(t, resp.Body)
}

func TestModelServerThatRegistersIsGivenRequests(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 5})

	if status, _ := c.ask(t); status != http.StatusServiceUnavailable {
		t.Fatalf("with no model server on the list a request got %d, want 503", status)
	}
	fake, _ := c.join(t, "fake-1")
	status, got := c.ask(t)
	if status != http.StatusOK || got.text != fakeserver.Reply(5) || !got.done {
		t.Fatalf("after a server registered a request got %d %q done=%v, want the whole reply", status, got.text, got.done)
	}
	// The server counts a reply as completed a moment after its last byte.
	eventually(t, "the registered server has completed one request", func() bool { return fake.Stats().Completed == 1 })
}

// A server's process is up long before it can answer: a real one loads its
// model for minutes. Until then it must not be sent requests.
func TestModelServerThatIsStillLoadingIsNotListedUntilItIsReady(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 5})
	c.announce(t, "fake-1", 400*time.Millisecond)

	for range 10 { // 200 ms, many heartbeats' worth
		if c.lists(t, "fake-1") {
			t.Fatal("a server that is still loading is on the gateway's list")
		}
		time.Sleep(20 * time.Millisecond)
	}
	eventually(t, "the server is listed once it is ready", func() bool { return c.lists(t, "fake-1") })
	if status, got := c.ask(t); status != http.StatusOK || !got.done {
		t.Fatalf("a request to the server that became ready got %d done=%v, want a whole reply", status, got.done)
	}
}

func TestModelServerThatGoesSilentIsDroppedUntilItIsHeardFromAgain(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 5})
	fake, silence := c.join(t, "fake-1")

	silence()
	eventually(t, "the silent server is off the list", func() bool { return !c.lists(t, "fake-1") })
	if status, _ := c.ask(t); status != http.StatusServiceUnavailable {
		t.Errorf("with its only server dropped the gateway answered %d, want 503", status)
	}
	if n := fake.Stats().Started; n != 0 {
		t.Errorf("the dropped server was sent %d requests, want 0", n)
	}

	// The same name registering again is how a restarted server looks.
	back, _ := c.join(t, "fake-1")
	if status, got := c.ask(t); status != http.StatusOK || !got.done {
		t.Fatalf("after the server came back a request got %d done=%v, want a whole reply", status, got.done)
	}
	// The server counts a reply as completed a moment after its last byte.
	eventually(t, "the server that came back has completed one request", func() bool { return back.Stats().Completed == 1 })
}

// Being dropped means "no new requests". It must not cut a reply that is
// already running, because a server can lose its way to the gateway's
// registration address and still be answering.
func TestReplyRunningOnADroppedServerStillFinishes(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 60, TokensPerSecond: 50}) // 1.2 s, longer than dropAfter
	_, silence := c.join(t, "fake-1")

	resp := c.chat(t, context.Background(), laptopKey, hello)
	defer resp.Body.Close()
	silence()
	got := readStream(t, resp.Body)
	if c.lists(t, "fake-1") {
		t.Fatal("the server was still listed when its reply ended, so this test showed nothing")
	}
	if got.text != fakeserver.Reply(60) || !got.done || got.failure != nil {
		t.Errorf("the reply ended with %d bytes, done=%v, failure=%+v; want it whole", len(got.text), got.done, got.failure)
	}
	c.wantIdle(t)
}

func TestWaitingRequestIsServedByAServerThatRegistersWhileItWaits(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200})

	busyCtx, endBusy := context.WithCancel(context.Background())
	defer endBusy()
	busy := c.chat(t, busyCtx, laptopKey, hello)
	defer busy.Body.Close()
	eventually(t, "the only server's one slot is taken", func() bool { return c.fakes[0].Stats().InFlight == 1 })

	waiting := make(chan int, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, strings.Replace(hello, `"stream":true`, `"stream":true,"max_tokens":3`, 1))
		if err != nil {
			waiting <- 0
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		waiting <- resp.StatusCode
	}()
	eventually(t, "the second request is waiting in line", func() bool { return c.snapshot(t).Waiting == 1 })

	joined, _ := c.join(t, "fake-2")
	select {
	case status := <-waiting:
		if status != http.StatusOK {
			t.Fatalf("the waiting request got %d, want 200", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the waiting request was not served by the server that registered")
	}
	// The server counts a reply as completed a moment after its last byte.
	eventually(t, "the server that registered has completed one request", func() bool { return joined.Stats().Completed == 1 })
}

func TestHeartbeatIsRefusedWithoutTheServerKeyOrWithABadBody(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{})
	put := func(key, body string) int {
		req, _ := http.NewRequest(http.MethodPut, c.gateway.URL+"/servers/rogue", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	good := `{"url":"http://127.0.0.1:1","slots":1,"cache_tokens":1000}`
	for name, try := range map[string]struct {
		key, body string
		want      int
	}{
		"no server key":           {"", good, http.StatusUnauthorized},
		"a source's key":          {laptopKey, good, http.StatusUnauthorized},
		"no address":              {serverKey, `{"slots":1,"cache_tokens":1000}`, http.StatusBadRequest},
		"no slots":                {serverKey, `{"url":"http://127.0.0.1:1","cache_tokens":1000}`, http.StatusBadRequest},
		"a body that is not JSON": {serverKey, `slots=1`, http.StatusBadRequest},
	} {
		if got := put(try.key, try.body); got != try.want {
			t.Errorf("a heartbeat with %s got %d, want %d", name, got, try.want)
		}
	}
	if c.lists(t, "rogue") {
		t.Error("a refused heartbeat put its server on the list")
	}
	if got := put(serverKey, good); got != http.StatusNoContent || !c.lists(t, "rogue") {
		t.Errorf("a good heartbeat got %d and listed=%v, want 204 and listed", got, c.lists(t, "rogue"))
	}
}

// A gateway that has just started has an empty list until the first
// heartbeats arrive. What a client gets in that moment is a placeholder
// (docs/open-questions.md, question 10): a 503 that says when to try again.
func TestRequestIsRefusedWhileNoServerIsListedAndServedOnceOneRegisters(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{})
	resp := c.chat(t, context.Background(), laptopKey, hello)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("with no server listed the request got %d and Retry-After %q, want 503 and a time to try again",
			resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	c.join(t, "fake-1")
	if status, reply := c.ask(t); status != http.StatusOK || !reply.done {
		t.Fatalf("after a server registered the request got %d and a whole reply = %v, want 200 and whole", status, reply.done)
	}
}

func TestHeartbeatMayNotTakeTheNameOfAServerInTheConfigFile(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{}) // fake-1 is listed in the config
	req, _ := http.NewRequest(http.MethodPut, c.gateway.URL+"/servers/fake-1",
		strings.NewReader(`{"url":"http://127.0.0.1:1","slots":1,"cache_tokens":1000}`))
	req.Header.Set("Authorization", "Bearer "+serverKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a heartbeat under a configured server's name got %d, want 400", resp.StatusCode)
	}
	// Had it been accepted, requests would now go to the dead address.
	if status, reply := c.ask(t); status != http.StatusOK || !reply.done {
		t.Fatalf("the request got %d and a whole reply = %v, want 200 and whole from the configured server", status, reply.done)
	}
}

func TestModelServerThatReportsANewSizeIsListedWithIt(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{})
	report := func(slots int) {
		req, _ := http.NewRequest(http.MethodPut, c.gateway.URL+"/servers/grows",
			strings.NewReader(fmt.Sprintf(`{"url":"http://127.0.0.1:1","slots":%d,"cache_tokens":1000}`, slots)))
		req.Header.Set("Authorization", "Bearer "+serverKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	slots := func() int {
		for _, u := range c.snapshot(t).Servers {
			if u.ID == "grows" {
				return u.Slots
			}
		}
		return 0
	}
	report(1)
	if got := slots(); got != 1 {
		t.Fatalf("listed with %d slots, want the 1 it reported", got)
	}
	report(3)
	if got := slots(); got != 3 {
		t.Fatalf("listed with %d slots after it reported 3", got)
	}
}

// With every server stopped, the first request is what makes an autoscaler
// start one. The request has to wait for that server and then be answered,
// as if it had arrived a little later.
func TestRequestSentBeforeAnyServerIsUpIsAnsweredOnceOneIsReady(t *testing.T) {
	c := startCluster(t, setup{
		behavior: fakeserver.Behavior{ReplyTokens: 5},
		policy:   admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 10 * time.Second},
	})

	type answer struct {
		status int
		got    stream
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, hello)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		a := answer{status: resp.StatusCode}
		if resp.StatusCode == http.StatusOK {
			a.got = readStream(t, resp.Body)
		}
		answered <- a
	}()
	eventually(t, "the request is waiting in line", func() bool { return c.snapshot(t).Waiting == 1 })

	// The server takes a while to load, as a real one does.
	fake, _ := c.announce(t, "fake-1", 300*time.Millisecond)
	select {
	case a := <-answered:
		if a.err != nil || a.status != http.StatusOK || a.got.text != fakeserver.Reply(5) || !a.got.done {
			t.Fatalf("got %d %q done=%v err=%v, want the whole reply", a.status, a.got.text, a.got.done, a.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request was not answered after a server became ready")
	}
	eventually(t, "the server has completed one request", func() bool { return fake.Stats().Completed == 1 })
	c.wantIdle(t)
}

func TestRequestIsRefusedWhenNoServerComesInTime(t *testing.T) {
	c := startCluster(t, setup{
		behavior: fakeserver.Behavior{ReplyTokens: 5},
		policy:   admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 300 * time.Millisecond},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	resp := c.chat(t, ctx, laptopKey, hello)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("got %d with Retry-After %q, want 503 and a time to retry after", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Errorf("refused after %v, want the request to have waited 300ms for a server", waited)
	}
	if got := c.snapshot(t).Waiting; got != 0 {
		t.Errorf("%d requests still waiting after the refusal, want 0", got)
	}
}

// The first server of the day registers, takes one request and is lost.
// An agent whose request was behind it in line must be told to try again,
// not left until its own client gives up.
func TestRequestWaitingWhenTheOnlyServerIsLostIsRefusedNotLeftHanging(t *testing.T) {
	c := startCluster(t, setup{
		behavior: fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200},
		policy:   admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, WaitForServer: 300 * time.Millisecond},
	})
	_, silence := c.join(t, "fake-1")

	// One long reply takes the server's only slot.
	firstCtx, endFirst := context.WithCancel(context.Background())
	defer endFirst()
	first := c.chat(t, firstCtx, laptopKey, hello)
	defer first.Body.Close()
	if _, err := openai.NewEventReader(first.Body).Next(); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		status int
		retry  string
		err    error
	}
	second := make(chan reply, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := c.do(ctx, laptopKey, hello)
		if err != nil {
			second <- reply{err: err}
			return
		}
		defer resp.Body.Close()
		second <- reply{status: resp.StatusCode, retry: resp.Header.Get("Retry-After")}
	}()
	eventually(t, "the second request is waiting in line", func() bool { return c.snapshot(t).Waiting == 1 })

	// It waits for the slot as long as the server is listed, however
	// long the wait for a server is set to.
	select {
	case got := <-second:
		t.Fatalf("the waiting request was answered with %+v while its server was still listed", got)
	case <-time.After(500 * time.Millisecond):
	}

	silence()
	eventually(t, "the silent server is dropped", func() bool { return !c.lists(t, "fake-1") })
	select {
	case got := <-second:
		if got.err != nil || got.status != http.StatusServiceUnavailable || got.retry == "" {
			t.Fatalf("the waiting request got %+v, want 503 and a time to try again", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("3 s after the only server was dropped the waiting request has no answer")
	}
	if got := c.snapshot(t).Waiting; got != 0 {
		t.Errorf("%d requests still waiting after the refusal, want 0", got)
	}
}
