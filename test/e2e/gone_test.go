package e2e

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/link"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// away is a model server in another cloud. The gateway's requests reach it
// over one link and its heartbeats reach the gateway over another, so that
// a test can cut either. Cutting a link closes nothing: both ends keep
// their connection and nothing arrives on it, which is what a network
// between two clouds does when it breaks.
type away struct {
	fake     *fakeserver.Server
	requests *link.Link
	beats    *link.Link
}

// cutOff breaks both ways at once, as a broken network does.
func (a away) cutOff() {
	a.requests.Cut()
	a.beats.Cut()
}

// far runs a server behind two links and waits until the gateway lists it.
func (c *cluster) far(t *testing.T, id core.ServerID, b fakeserver.Behavior) away {
	t.Helper()
	a := away{fake: fakeserver.New(fakeserver.Config{Model: model, Behavior: b}), requests: link.New(0), beats: link.New(0)}
	ts := httptest.NewServer(a.fake.Handler())
	c.running = append(c.running, ts)
	t.Cleanup(a.requests.Close)
	t.Cleanup(a.beats.Close)
	toServer, err := a.requests.Forward("127.0.0.1:0", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	toGateway, err := a.beats.Forward("127.0.0.1:0", strings.TrimPrefix(c.gateway.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	self := core.Server{ID: id, URL: "http://" + toServer, Slots: serverSlots, CacheTokens: serverCacheTokens, Cloud: "azure"}
	serving := func() registry.State { return registry.Serving }
	go registry.Announce(ctx, "http://"+toGateway, serverKey, self, serving, heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eventually(t, "the gateway lists "+string(id), func() bool { return c.lists(t, id) })
	return a
}

// answer is what a client got for one request and how long it took.
type answer struct {
	status int
	text   string
	done   bool
	took   time.Duration
}

// asking sends a streamed request and reports the reply when it has ended.
// arrived, if not nil, is told of every piece of the reply as it comes in.
func (c *cluster) asking(t *testing.T, body string, arrived func([]byte)) <-chan answer {
	t.Helper()
	out := make(chan answer, 1)
	begin := time.Now()
	go func() {
		resp, err := c.do(context.Background(), laptopKey, body)
		if err != nil {
			out <- answer{}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var from io.Reader = resp.Body
		if arrived != nil {
			from = io.TeeReader(resp.Body, writerFunc(arrived))
		}
		got := readStream(t, from)
		out <- answer{status: resp.StatusCode, text: got.text, done: got.done && got.failure == nil, took: time.Since(begin)}
	}()
	return out
}

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// The gateway here has no limit at all on a server's silence. So a request
// that is moved was moved because its server's heartbeats stopped, and one
// that is not moved hangs until the test gives up.
const hung = 10 * time.Second

func reply(t *testing.T, from <-chan answer) answer {
	t.Helper()
	select {
	case got := <-from:
		return got
	case <-time.After(hung):
		t.Fatalf("no reply after %s: the request is still held by the server that was cut off", hung)
		return answer{}
	}
}

// The link to the other cloud breaks while a server there is still reading
// a request. Nothing is closed and nothing arrives. The gateway must not
// wait out its long limit on silence: the server's heartbeats have stopped
// as well, and that is enough to give the request to another server.
func TestARequestOnAServerThatIsCutOffIsGivenToAnotherServer(t *testing.T) {
	c := startCluster(t, setup{tries: 3})
	// Over a minute of reading, if it were ever left to finish.
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 0.1})
	got := c.asking(t, hello, nil)
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	far.cutOff()
	c.behavior = fakeserver.Behavior{ReplyTokens: 5}
	near, _ := c.join(t, "near-1")

	a := reply(t, got)
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(5) {
		t.Fatalf("the client got %d, done=%v, %q; want a whole reply", a.status, a.done, a.text)
	}
	if n := near.Stats().Completed; n != 1 {
		t.Errorf("the server beside the gateway completed %d requests, want the 1 that was moved to it", n)
	}
	// Two looks at the list, one every dropAfter, after the heartbeats
	// were found stopped.
	if a.took > 6*dropAfter {
		t.Errorf("the reply took %s, want it within a few times the %s after which a silent server is dropped", a.took, dropAfter)
	}
	if c.lists(t, "far-1") {
		t.Error("the server that was cut off is still on the gateway's list")
	}
}

// The link breaks in the middle of a reply. The part the client has is
// kept, and another server writes the rest.
func TestAReplyCutOffInTheMiddleByABrokenLinkIsCarriedOnElsewhere(t *testing.T) {
	c := startCluster(t, setup{tries: 3})
	// The far server would take 12 s over the reply, and it stays up.
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 12, TokensPerSecond: 1})
	var seen atomic.Int64
	got := c.asking(t, hello, func(p []byte) { seen.Add(int64(bytes.Count(p, []byte(`"content":"tok`)))) })
	eventually(t, "the client has the start of the reply", func() bool { return seen.Load() >= 1 })
	far.cutOff()
	c.behavior = fakeserver.Behavior{ReplyTokens: 12}
	near, _ := c.join(t, "near-1")

	a := reply(t, got)
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(12) {
		t.Fatalf("the client got %d, done=%v, %q; want the whole reply %q, each token once", a.status, a.done, a.text, fakeserver.Reply(12))
	}
	if n := near.Stats().Continued; n != 1 {
		t.Errorf("the server beside the gateway carried on %d replies, want 1", n)
	}
}

// An unstreamed reply is silent until it is whole, so the gateway has no
// limit on its silence at all. Stopped heartbeats still move it.
func TestAnUnstreamedRequestOnAServerThatIsCutOffIsGivenToAnotherServer(t *testing.T) {
	c := startCluster(t, setup{tries: 3})
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 0.1})
	type whole struct {
		status int
		body   string
	}
	got := make(chan whole, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, strings.Replace(hello, `"stream":true`, `"stream":false`, 1))
		if err != nil {
			got <- whole{}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		got <- whole{resp.StatusCode, string(body)}
	}()
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	far.cutOff()
	c.behavior = fakeserver.Behavior{ReplyTokens: 5}
	c.join(t, "near-1")
	select {
	case a := <-got:
		if a.status != http.StatusOK || !strings.Contains(a.body, `"content":"`+fakeserver.Reply(5)+`"`) {
			t.Fatalf("the client got %d %q, want the whole reply", a.status, a.body)
		}
	case <-time.After(hung):
		t.Fatalf("no reply after %s: the request is still held by the server that was cut off", hung)
	}
}

// Silence alone is not a sign of anything: a server reads a long prompt
// without a word. While its heartbeats arrive, the request stays where it
// is, however many times the gateway looks.
func TestASilentServerWhoseHeartbeatsArriveKeepsItsRequest(t *testing.T) {
	c := startCluster(t, setup{tries: 3})
	// The request is about 9 tokens: 2 s of reading, four times dropAfter.
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 4.5})
	got := c.asking(t, hello, nil)
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	near, _ := c.join(t, "near-1")

	a := reply(t, got)
	if a.took < 3*dropAfter {
		t.Fatalf("the reply took %s, so the server was not silent for long enough to show anything", a.took)
	}
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(5) {
		t.Fatalf("the client got %d, done=%v, %q; want a whole reply", a.status, a.done, a.text)
	}
	if f, n := far.fake.Stats().Completed, near.Stats().Started; f != 1 || n != 0 {
		t.Errorf("the far server completed %d requests and the near one was given %d, want 1 and 0", f, n)
	}
}

// A server can lose its way to the gateway's registration address and still
// be answering. A reply that keeps arriving is left to finish, however long
// the heartbeats have been gone.
func TestAReplyThatKeepsArrivingIsLeftToFinishWhenHeartbeatsStop(t *testing.T) {
	c := startCluster(t, setup{tries: 3})
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 60, TokensPerSecond: 20}) // 3 s, six times dropAfter
	got := c.asking(t, hello, nil)
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	far.beats.Cut()
	c.behavior = fakeserver.Behavior{ReplyTokens: 60}
	near, _ := c.join(t, "near-1")

	a := reply(t, got)
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(60) {
		t.Fatalf("the client got %d, done=%v, %d bytes; want the whole reply", a.status, a.done, len(a.text))
	}
	if !c.silent(t, "far-1") {
		t.Fatal("the far server was still listed when its reply ended, so this test showed nothing")
	}
	if f, n := far.fake.Stats().Completed, near.Stats().Started; f != 1 || n != 0 {
		t.Errorf("the far server completed %d requests and the near one was given %d, want 1 and 0", f, n)
	}
}

// Only the heartbeats are cut, and for a moment: long enough for the
// gateway to find them stopped once, and not twice. A gateway that was
// itself held up for a few seconds sees the same thing when it runs on.
// That is not a reason to throw away what a server has read.
func TestHeartbeatsFoundStoppedOnceDoNotMoveARequest(t *testing.T) {
	const drop = time.Second
	c := startCluster(t, setup{tries: 3, setAside: registry.Limits{DropAfter: drop}})
	// The gateway looks at the list 1, 2, 3 and 4 seconds after it sent
	// the request. Heartbeats stop at 0.5 s, so they are found stopped
	// at 2 s, and they are back before the look at 3 s.
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 2.25}) // 4 s of reading
	got := c.asking(t, hello, nil)
	sent := time.Now()
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	near, _ := c.join(t, "near-1")
	time.Sleep(time.Until(sent.Add(drop / 2)))
	far.beats.Cut()
	time.Sleep(time.Until(sent.Add(2*drop + drop/5)))
	if !c.silent(t, "far-1") {
		t.Fatal("the far server's heartbeats were not found stopped, so this test showed nothing")
	}
	far.beats.Restore()

	a := reply(t, got)
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(5) {
		t.Fatalf("the client got %d, done=%v, %q; want a whole reply", a.status, a.done, a.text)
	}
	if f, n := far.fake.Stats().Completed, near.Stats().Started; f != 1 || n != 0 {
		t.Errorf("the far server completed %d requests and the near one was given %d, want 1 and 0", f, n)
	}
}

// A server named in the config file sends no heartbeats, so none can be
// missed. Its silence is judged by the limits on silence alone.
func TestASilentServerFromTheConfigFileKeepsItsRequest(t *testing.T) {
	// About 9 tokens of request: 2 s of reading, four times dropAfter.
	c := startCluster(t, setup{servers: 1, tries: 3, behavior: fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 4.5}})
	a := reply(t, c.asking(t, hello, nil))
	if a.took < 3*dropAfter {
		t.Fatalf("the reply took %s, so the server was not silent for long enough to show anything", a.took)
	}
	if a.status != http.StatusOK || !a.done || a.text != fakeserver.Reply(5) {
		t.Fatalf("the client got %d, done=%v, %q; want a whole reply", a.status, a.done, a.text)
	}
	if n := c.fakes[0].Stats().Started; n != 1 {
		t.Errorf("the server was given the request %d times, want once", n)
	}
}

// With nowhere else to go the request fails, and the client and the record
// of failed requests both say why: not that the server was slow, but that
// its heartbeats stopped.
func TestTheClientIsToldThatTheServersHeartbeatsStopped(t *testing.T) {
	c := startCluster(t, setup{tries: 1})
	far := c.far(t, "far-1", fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 0.1})
	type failed struct {
		status int
		body   string
	}
	got := make(chan failed, 1)
	go func() {
		resp, err := c.do(context.Background(), laptopKey, hello)
		if err != nil {
			got <- failed{}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		got <- failed{resp.StatusCode, string(body)}
	}()
	eventually(t, "the far server has the request", func() bool { return far.fake.Stats().InFlight == 1 })
	far.cutOff()
	select {
	case f := <-got:
		if f.status != http.StatusBadGateway || !strings.Contains(f.body, "its heartbeats stopped") {
			t.Fatalf("the client got %d %q, want 502 and a message that says the server's heartbeats stopped", f.status, f.body)
		}
	case <-time.After(hung):
		t.Fatalf("no reply after %s: the request is still held by the server that was cut off", hung)
	}
	eventually(t, "the failure is recorded as a dead letter", func() bool { return c.dead.count() == 1 })
	c.dead.mu.Lock()
	reason := c.dead.all[0].Reason
	c.dead.mu.Unlock()
	if !strings.Contains(reason, "its heartbeats stopped") {
		t.Errorf("the record of the failed request gives the reason %q, want it to say the server's heartbeats stopped", reason)
	}
}

// silent reports whether the gateway has dropped the server from its list.
func (c *cluster) silent(t *testing.T, id core.ServerID) bool {
	t.Helper()
	_, listed := c.servers(t)[id]
	return !listed
}
