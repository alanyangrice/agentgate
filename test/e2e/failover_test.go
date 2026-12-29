package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests are about a model server that fails or is taken out of
// service, seen through the whole gateway: the real waiting line, the real
// list of servers and its heartbeats. internal/gateway has the tests for
// each way a reply can be cut off.

// known is one server as GET /debug/servers shows it.
type known struct {
	ID          core.ServerID  `json:"id"`
	URL         string         `json:"url"`
	Slots       int            `json:"slots"`
	CacheTokens int            `json:"cache_tokens"`
	DelayMS     float64        `json:"delay_ms"`
	State       registry.State `json:"state"`
	Running     int            `json:"running"`
}

// servers reads GET /debug/servers, as an operator or an autoscaler would.
func (c *cluster) servers(t *testing.T) map[core.ServerID]known {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/servers", nil)
	req.Header.Set("Authorization", "Bearer "+laptopKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Servers []known `json:"servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); resp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("GET /debug/servers answered %s (%v)", resp.Status, err)
	}
	out := make(map[core.ServerID]known)
	for _, s := range page.Servers {
		out[s.ID] = s
	}
	return out
}

// drain tells a fake model server to drain, or calls the drain off, the way
// an autoscaler would: over the server's own HTTP API.
func drain(t *testing.T, fake *fakeserver.Server, on bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	fake.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/fake/drain", strings.NewReader(fmt.Sprintf(`{"draining":%v}`, on))))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT /fake/drain answered %d, want 204", rec.Code)
	}
}

// question is a request that opens a conversation of its own, so that the
// router does not keep sending it where the last one went.
func question(i int) string {
	return fmt.Sprintf(`{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"question %d"}]}`, i)
}

// Every server dies three tokens into its part of the reply, whichever
// server the router picks. The client must still hold one whole reply, each
// token once.
func TestReplyIsCarriedAcrossServersThatDieInTurn(t *testing.T) {
	c := startCluster(t, setup{servers: 3, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 8, DropAfterTokens: 3}})

	resp := c.chat(t, context.Background(), laptopKey, hello)
	defer resp.Body.Close()
	got := readStream(t, resp.Body)
	if resp.StatusCode != http.StatusOK || got.text != fakeserver.Reply(8) || !got.done || got.failure != nil {
		t.Fatalf("got %s %q done=%v failure=%+v, want the whole 8-token reply and [DONE]", resp.Status, got.text, got.done, got.failure)
	}
	eventually(t, "the three servers have run one try each, two of them asked to write on", func() bool {
		started, continued := 0, 0
		for _, f := range c.fakes {
			started, continued = started+f.Stats().Started, continued+f.Stats().Continued
		}
		return started == 3 && continued == 2
	})
	for i, f := range c.fakes {
		if n := f.Stats().Started; n != 1 {
			t.Errorf("server %d ran %d tries, want 1: a try that failed must go to a server that has not failed it", i+1, n)
		}
	}
	c.wantIdle(t)
	c.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
	c.wantMetric(t, `gateway_reply_resumes_total{source="laptop"} 2`)
	if n := c.dead.count(); n != 0 {
		t.Errorf("a reply that arrived whole left %d dead letters, want 0", n)
	}
}

// Draining is how a server is taken out of service without anyone noticing:
// it gets no new requests, the reply it is writing finishes, and then it is
// idle and can be stopped. GET /debug/servers shows all of that, which is
// what an autoscaler waits on.
func TestDrainingServerGetsNoNewRequestsAndFinishesTheReplyItIsWriting(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 30, TokensPerSecond: 60}) // each reply takes half a second
	a, _ := c.join(t, "fake-a")
	b, _ := c.join(t, "fake-b")
	fakes := map[core.ServerID]*fakeserver.Server{"fake-a": a, "fake-b": b}

	// A reply is running on one of the two. That one is drained.
	running := c.chat(t, context.Background(), laptopKey, hello)
	defer running.Body.Close()
	var draining, other core.ServerID
	eventually(t, "GET /debug/servers shows the reply running on one server", func() bool {
		for id, s := range c.servers(t) {
			if s.Running == 1 {
				draining = id
			}
		}
		return draining != ""
	})
	other = "fake-a"
	if draining == "fake-a" {
		other = "fake-b"
	}
	drain(t, fakes[draining], true)
	eventually(t, "the gateway shows the server as draining, with its reply still running", func() bool {
		s := c.servers(t)[draining]
		return s.State == registry.Draining && s.Running == 1
	})
	if c.lists(t, draining) {
		t.Error("/debug/admission still lists the draining server among those that take requests")
	}

	// New requests, each a conversation of its own, all go to the other one.
	for i := range 4 {
		resp := c.chat(t, context.Background(), laptopKey, question(i))
		if got := readStream(t, resp.Body); !got.done {
			t.Errorf("request %d during the drain got done=%v failure=%+v, want a whole reply", i, got.done, got.failure)
		}
		resp.Body.Close()
	}
	if n := fakes[draining].Stats().Started; n != 1 {
		t.Errorf("the draining server was sent %d requests, want only the 1 that was running", n)
	}
	if n := fakes[other].Stats().Started; n != 4 {
		t.Errorf("the other server was sent %d requests, want all 4 new ones", n)
	}

	// The reply that was running is not cut short.
	if got := readStream(t, running.Body); got.text != fakeserver.Reply(30) || !got.done || got.failure != nil {
		t.Errorf("the reply on the draining server ended with %d bytes done=%v failure=%+v, want it whole", len(got.text), got.done, got.failure)
	}
	eventually(t, "the draining server is shown idle, so it can be stopped", func() bool {
		s := c.servers(t)[draining]
		return s.State == registry.Draining && s.Running == 0
	})

	// The drain is called off, and the other server is drained in turn:
	// the first must take requests again.
	drain(t, fakes[draining], false)
	drain(t, fakes[other], true)
	eventually(t, "the two servers have swapped states", func() bool {
		s := c.servers(t)
		return s[draining].State == registry.Serving && s[other].State == registry.Draining
	})
	resp := c.chat(t, context.Background(), laptopKey, question(99))
	defer resp.Body.Close()
	if got := readStream(t, resp.Body); !got.done {
		t.Fatalf("after the drain was called off a request got done=%v failure=%+v, want a whole reply", got.done, got.failure)
	}
	if n := fakes[draining].Stats().Started; n != 2 {
		t.Errorf("the server whose drain was called off has been sent %d requests, want 2", n)
	}
}

// With its only server draining, the gateway has nowhere to send a new
// request. It answers as it does when no server is listed at all.
func TestRequestIsRefusedWhileTheOnlyServerDrains(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 5})
	fake, _ := c.join(t, "fake-1")

	drain(t, fake, true)
	eventually(t, "the gateway shows the server as draining", func() bool { return c.servers(t)["fake-1"].State == registry.Draining })
	if status, _ := c.ask(t); status != http.StatusServiceUnavailable {
		t.Errorf("with its only server draining the gateway answered %d, want 503", status)
	}
	if n := fake.Stats().Started; n != 0 {
		t.Errorf("the draining server was sent %d requests, want 0", n)
	}

	drain(t, fake, false)
	eventually(t, "the gateway shows the server as serving again", func() bool { return c.servers(t)["fake-1"].State == registry.Serving })
	if status, got := c.ask(t); status != http.StatusOK || !got.done {
		t.Errorf("after the drain was called off a request got %d done=%v, want a whole reply", status, got.done)
	}
}

// GET /debug/servers shows a server from its first heartbeat, with the
// state it reports and the size it gave. It needs a gateway key, like the
// other debug page.
func TestDebugServersShowsEveryServerAndItsState(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 5})
	c.announce(t, "fake-new", 400*time.Millisecond)

	eventually(t, "the starting server is shown", func() bool { return c.servers(t)["fake-new"].State == registry.Starting })
	got := c.servers(t)
	if s := got["fake-1"]; s.State != registry.Serving || s.Slots != serverSlots || s.CacheTokens != serverCacheTokens || s.URL == "" || s.Running != 0 {
		t.Errorf("the server from the config file is shown as %+v, want it serving with its address and size and nothing running", s)
	}
	if c.lists(t, "fake-new") {
		t.Error("/debug/admission lists the starting server among those that take requests")
	}
	eventually(t, "the new server is shown as serving once it is ready", func() bool { return c.servers(t)["fake-new"].State == registry.Serving })

	resp, err := http.Get(c.gateway.URL + "/debug/servers")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /debug/servers without a key answered %s, want 401", resp.Status)
	}
}

// One of two servers sends heartbeats and fails every request. Clients must
// not notice: each request is retried on the good server. After three
// failures the gateway stops sending requests there, and when the server is
// well again it comes back by itself.
func TestServerThatFailsEveryRequestIsSetAsideAndComesBackWhenItIsWell(t *testing.T) {
	c := startCluster(t, setup{
		servers: 2, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 5},
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: time.Second},
	})
	sick, well := c.fakes[0], c.fakes[1]
	sick.SetBehavior(fakeserver.Behavior{FailStatus: http.StatusInternalServerError})
	asked := 0
	ask := func() {
		t.Helper()
		resp := c.chat(t, context.Background(), laptopKey, question(asked))
		defer resp.Body.Close()
		asked++
		if got := readStream(t, resp.Body); resp.StatusCode != http.StatusOK || got.text != fakeserver.Reply(5) || !got.done {
			t.Fatalf("request %d got %s %q done=%v, want a whole reply whatever the sick server does", asked, resp.Status, got.text, got.done)
		}
	}

	for sick.Stats().Refused < 3 {
		if asked == 200 {
			t.Fatalf("after 200 requests the sick server has been tried only %d times", sick.Stats().Refused)
		}
		ask()
	}
	if s := c.servers(t)["fake-1"]; s.State != registry.SetAside {
		t.Errorf("after three failures in a row the server is shown as %q, want set_aside", s.State)
	}
	if c.lists(t, "fake-1") {
		t.Error("/debug/admission still lists the server that was set aside")
	}
	for range 10 {
		ask()
	}
	if n := sick.Stats().Refused; n != 3 {
		t.Errorf("the sick server was tried %d times, want it left alone after the 3 that failed", n)
	}

	// The server is mended. Nobody tells the gateway: it finds out by
	// trying one request there once the time aside is over.
	sick.SetBehavior(fakeserver.Behavior{ReplyTokens: 5})
	deadline := time.Now().Add(5 * time.Second)
	for sick.Stats().Completed == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the mended server was not given a request again within 5 seconds")
		}
		ask()
		time.Sleep(20 * time.Millisecond)
	}
	eventually(t, "the mended server is shown as serving", func() bool { return c.servers(t)["fake-1"].State == registry.Serving })
	if n := sick.Stats().Refused; n != 3 {
		t.Errorf("the server refused %d requests in all, want 3", n)
	}
	if n := well.Stats().Completed + sick.Stats().Completed; n != asked {
		t.Errorf("the servers completed %d of %d requests", n, asked)
	}
	c.wantMetric(t, fmt.Sprintf(`gateway_requests_total{outcome="completed",source="laptop"} %d`, asked))
}

// A reply can take minutes. A server that is being tried again must not
// wait that long with one slot: as soon as it begins a reply it is shown as
// serving again, while that reply is still being written.
func TestServerOnTrialIsBackInServiceWhenItBeginsAReply(t *testing.T) {
	c := startCluster(t, setup{
		servers: 2, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 5},
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: 200 * time.Millisecond},
	})
	sick := c.fakes[0]
	sick.SetBehavior(fakeserver.Behavior{FailStatus: http.StatusInternalServerError})
	for i := 0; sick.Stats().Refused < 3; i++ {
		if i == 200 {
			t.Fatalf("after 200 requests the sick server has been tried only %d times", sick.Stats().Refused)
		}
		resp := c.chat(t, context.Background(), laptopKey, question(i))
		readStream(t, resp.Body)
		resp.Body.Close()
	}
	if s := c.servers(t)["fake-1"]; s.State != registry.SetAside {
		t.Fatalf("after three failures in a row the server is shown as %q, want set_aside", s.State)
	}

	// The server is mended, and slow: a reply takes four seconds.
	sick.SetBehavior(fakeserver.Behavior{ReplyTokens: 80, TokensPerSecond: 20})
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	sent := time.Now()
	for i := 1000; sick.Stats().InFlight == 0; i++ {
		if time.Since(sent) > 5*time.Second {
			t.Fatal("the mended server was not given a request again within 5 seconds")
		}
		go func() {
			if resp, err := c.do(ctx, laptopKey, question(i)); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
		time.Sleep(50 * time.Millisecond)
	}
	// Well inside the four seconds the first reply takes.
	began := time.Now()
	for {
		s := c.servers(t)["fake-1"]
		if s.State == registry.Serving && s.Running >= 1 {
			break
		}
		if time.Since(began) > 1500*time.Millisecond {
			t.Fatalf("1.5 seconds into a reply of four seconds the server on trial is shown as %q with %d running, want serving", s.State, s.Running)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := sick.Stats().Completed; n != 0 {
		t.Errorf("the server had completed %d replies by then, so this did not show it back in service during one", n)
	}
}

// A server breaks while it is writing a long reply: every new request fails
// there, and the reply that was already running still ends well. That old
// reply says nothing about how the server is now, so when it ends the
// server must stay set aside.
func TestReplyThatWasAlreadyRunningDoesNotPutABrokenServerBack(t *testing.T) {
	c := startCluster(t, setup{
		servers: 2, slots: 2, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 40, TokensPerSecond: 20}, // two seconds a reply
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: time.Minute},
	})
	old := make(chan stream, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, question(0))
		if err != nil {
			old <- stream{}
			return
		}
		defer resp.Body.Close()
		old <- readStream(t, resp.Body)
	}()
	eventually(t, "the long reply is running", func() bool { return c.fakes[0].Stats().InFlight+c.fakes[1].Stats().InFlight == 1 })
	sick, well, id := c.fakes[0], c.fakes[1], core.ServerID("fake-1")
	if well.Stats().InFlight == 1 {
		sick, well, id = well, sick, "fake-2"
	}

	// It breaks for new requests. The other server answers them quickly.
	sick.SetBehavior(fakeserver.Behavior{FailStatus: http.StatusInternalServerError})
	well.SetBehavior(fakeserver.Behavior{ReplyTokens: 5})
	for i := 1; sick.Stats().Refused < 3; i++ {
		if i == 200 {
			t.Fatalf("after 200 requests the broken server has been tried only %d times", sick.Stats().Refused)
		}
		resp := c.chat(t, context.Background(), laptopKey, question(i))
		if got := readStream(t, resp.Body); got.text != fakeserver.Reply(5) || !got.done {
			t.Fatalf("request %d got %q done=%v, want a whole reply from the other server", i, got.text, got.done)
		}
		resp.Body.Close()
	}
	if s := c.servers(t)[id]; s.State != registry.SetAside || s.Running != 1 {
		t.Fatalf("the broken server is shown as %q with %d running, want set_aside with its old reply still running", s.State, s.Running)
	}

	if got := <-old; got.text != fakeserver.Reply(40) || !got.done {
		t.Fatalf("the reply that was already running got %q done=%v, want it whole", got.text, got.done)
	}
	eventually(t, "the old reply is no longer counted as running", func() bool { return c.servers(t)[id].Running == 0 })
	if s := c.servers(t)[id]; s.State != registry.SetAside {
		t.Errorf("after its old reply ended well the broken server is shown as %q, want it still set_aside", s.State)
	}
}

// What counts is when a try began on the server, not when the request
// reached the gateway. A request that stood in line while the server was
// set aside, and is tried on it afterwards, is new evidence: its first
// token and its good ending put the server back. On a real model a wait in
// line that is longer than the time aside is the usual case.
func TestRequestThatWaitedInLineWhileTheServerWasSetAsideIsNewEvidence(t *testing.T) {
	failing := fakeserver.Behavior{ReplyTokens: 10, TokensPerSecond: 20, ErrorAfterTokens: 5} // fails after a quarter second
	c := startCluster(t, setup{
		servers: 1, slots: 1, tries: 1, behavior: failing,
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: time.Minute},
	})
	id := core.ServerID("fake-1")
	replies := make([]chan stream, 4)
	for i := range replies {
		replies[i] = make(chan stream, 1)
		go func() {
			resp, err := c.do(context.Background(), laptopKey, question(i))
			if err != nil {
				replies[i] <- stream{}
				return
			}
			defer resp.Body.Close()
			replies[i] <- readStream(t, resp.Body)
		}()
		// One runs, the rest wait in line in the order sent.
		eventually(t, "the request is running or in line", func() bool {
			return c.fakes[0].Stats().InFlight == 1 && c.snapshot(t).Waiting == i
		})
	}
	// While the third failing try runs, the server gets well for new requests.
	eventually(t, "the third try is running", func() bool { return c.fakes[0].Stats().Started == 3 })
	c.fakes[0].SetBehavior(fakeserver.Behavior{ReplyTokens: 20, TokensPerSecond: 20}) // one second
	for i := range 3 {
		if got := <-replies[i]; got.done {
			t.Fatalf("request %d got a whole reply %q, want it to fail", i, got.text)
		}
	}

	// The fourth request arrived before the server was set aside, and is
	// tried on it after. With only one server, a server set aside is
	// still offered.
	eventually(t, "the request that waited is running", func() bool { return c.fakes[0].Stats().Started == 4 })
	time.Sleep(300 * time.Millisecond) // its first tokens have come by now
	if s := c.servers(t)[id]; s.State != registry.Serving {
		t.Errorf("while the reply to the request that waited is running the server is shown as %q, want serving: that reply began after the server was set aside", s.State)
	}
	if got := <-replies[3]; got.text != fakeserver.Reply(20) || !got.done {
		t.Fatalf("the request that waited got %q done=%v, want a whole reply", got.text, got.done)
	}
	eventually(t, "nothing is running", func() bool { return c.servers(t)[id].Running == 0 })

	// Its good ending wiped the failures out: one more is one, not three
	// in a row.
	c.fakes[0].SetBehavior(fakeserver.Behavior{FailStatus: http.StatusInternalServerError})
	if resp, err := c.do(context.Background(), laptopKey, question(9)); err == nil {
		resp.Body.Close()
	}
	eventually(t, "the failed request is over", func() bool { return c.fakes[0].Stats().Refused == 1 && c.servers(t)[id].Running == 0 })
	if s := c.servers(t)[id]; s.State != registry.Serving {
		t.Errorf("after a good reply and then one failure the server is shown as %q, want serving", s.State)
	}
}

// A client that hangs up says nothing about the server. Clients leaving in
// the middle of their replies must not get a healthy server set aside.
func TestClientsLeavingDoNotGetAServerSetAside(t *testing.T) {
	c := startCluster(t, setup{
		servers: 1, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 50, TokensPerSecond: 20},
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: time.Minute},
	})
	for i := range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		resp := c.chat(t, ctx, laptopKey, hello)
		cancel() // the reply has begun: the headers are here
		resp.Body.Close()
		eventually(t, "the server has stopped that reply", func() bool {
			s := c.fakes[0].Stats()
			return s.Canceled == i+1 && s.InFlight == 0
		})
	}
	c.wantIdle(t)
	if s := c.servers(t)["fake-1"]; s.State != registry.Serving {
		t.Errorf("after five clients left the server is shown as %q, want serving", s.State)
	}
}

// poisoned fails every request whose body holds the word "poison", on
// whichever model server it is sent to, and passes the rest on. It stands
// for a request that breaks any server that tries it.
type poisoned struct{}

func (poisoned) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	if bytes.Contains(body, []byte("poison")) {
		return &http.Response{
			StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error",
			Header: http.Header{}, Body: io.NopCloser(strings.NewReader("engine crashed")), Request: req,
		}, nil
	}
	return http.DefaultTransport.RoundTrip(req)
}

// One request that fails wherever it is sent says something about the
// request, not about the servers. Its three tries must not get a server set
// aside, or one bad request would take healthy servers away from everyone
// else. That is why it takes three failures in a row and not fewer: three
// tries over two servers put at most two on the same one.
func TestOneRequestThatFailsOnEveryServerGetsNoServerSetAside(t *testing.T) {
	c := startCluster(t, setup{
		servers: 2, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 5},
		upstream: &http.Client{Transport: poisoned{}},
		setAside: registry.Limits{SetAsideAfter: 3, SetAsideFor: time.Minute},
	})

	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"poison"}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("the request that fails everywhere got %s, want 502", resp.Status)
	}
	c.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
	for id, s := range c.servers(t) {
		if s.State != registry.Serving {
			t.Errorf("after one request failed everywhere, %s is shown as %q, want serving", id, s.State)
		}
	}
	for i := range 6 {
		resp := c.chat(t, context.Background(), laptopKey, question(i))
		got := readStream(t, resp.Body)
		resp.Body.Close()
		if !got.done {
			t.Errorf("request %d after it got done=%v failure=%+v, want a whole reply", i, got.done, got.failure)
		}
	}
	if a, b := c.fakes[0].Stats().Completed, c.fakes[1].Stats().Completed; a == 0 || b == 0 {
		t.Errorf("the servers completed %d and %d of the requests that followed, want both still in use", a, b)
	}
}
