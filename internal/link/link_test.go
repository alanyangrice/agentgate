// These tests state what a program on either side of the link sees: how
// much later an answer arrives, and what happens to its connections while
// the link is cut and after it is restored.
package link_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/link"
)

// echo is a server that sends every line it is given straight back.
func echo(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// through returns a link with that delay and the address that reaches the
// echo server through it.
func through(t *testing.T, delay time.Duration) (*link.Link, string) {
	t.Helper()
	l := link.New(delay)
	t.Cleanup(l.Close)
	addr, err := l.Forward("127.0.0.1:0", echo(t))
	if err != nil {
		t.Fatal(err)
	}
	return l, addr
}

// caller is one connection through the link.
type caller struct {
	t    *testing.T
	conn net.Conn
	read *bufio.Reader
}

func call(t *testing.T, addr string) *caller {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &caller{t: t, conn: conn, read: bufio.NewReader(conn)}
}

// ask sends one line and reports how long the same line took to come
// back, or false if it had not within the limit.
func (c *caller) ask(line string, limit time.Duration) (time.Duration, bool) {
	c.t.Helper()
	began := time.Now()
	if _, err := fmt.Fprintln(c.conn, line); err != nil {
		c.t.Fatalf("sending %q: %v", line, err)
	}
	return c.answer(line, began, limit)
}

// answer waits for the line to come back.
func (c *caller) answer(line string, began time.Time, limit time.Duration) (time.Duration, bool) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(limit))
	got, err := c.read.ReadString('\n')
	if err != nil {
		return 0, false
	}
	if strings.TrimSpace(got) != line {
		c.t.Fatalf("sent %q and got back %q", line, got)
	}
	return time.Since(began), true
}

// A question and its answer each cross the link once, so the answer comes
// two delays later than it would next door. A link with no delay adds
// nothing to speak of.
func TestAnAnswerThroughTheLinkArrivesTwoDelaysLater(t *testing.T) {
	const delay = 40 * time.Millisecond
	_, addr := through(t, delay)
	c := call(t, addr)
	c.ask("warm up", 5*time.Second) // the first line also waits for the connection to open
	for i := range 3 {
		took, ok := c.ask(fmt.Sprint("line ", i), 5*time.Second)
		if !ok || took < 2*delay || took > 2*delay+60*time.Millisecond {
			t.Errorf("an answer took %v (arrived: %v), want two delays of %v and little more", took, ok, delay)
		}
	}

	_, near := through(t, 0)
	if took, ok := call(t, near).ask("hello", 5*time.Second); !ok || took > 50*time.Millisecond {
		t.Errorf("with no delay an answer took %v (arrived: %v), want next to nothing", took, ok)
	}
}

// Opening a connection takes a trip there and back before the first
// question can be sent, so the first answer on a new connection comes four
// delays after the call began.
func TestTheFirstAnswerOnANewConnectionAlsoWaitsForItToOpen(t *testing.T) {
	const delay = 40 * time.Millisecond
	_, addr := through(t, delay)
	began := time.Now()
	_, ok := call(t, addr).ask("first", 5*time.Second)
	if took := time.Since(began); !ok || took < 4*delay || took > 4*delay+80*time.Millisecond {
		t.Errorf("the first answer took %v (arrived: %v), want about four delays of %v", took, ok, delay)
	}
}

// Many lines sent at once keep their order, and the delay is added once
// and not once per line: the link is slow to cross, not narrow.
func TestTheLinkDelaysWithoutSlowingTheFlow(t *testing.T) {
	const delay = 30 * time.Millisecond
	_, addr := through(t, delay)
	c := call(t, addr)
	c.ask("warm up", 5*time.Second)
	began := time.Now()
	// The lines are sent a millisecond apart, as the tokens of a reply
	// are. Sent at once they would cross as one piece, and a link that
	// held each piece until the one before it had left would pass.
	for i := range 200 {
		if _, err := fmt.Fprintln(c.conn, "line", i); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	sending := time.Since(began)
	for i := range 200 {
		if _, ok := c.answer(fmt.Sprint("line ", i), began, 5*time.Second); !ok {
			t.Fatalf("line %d did not come back in order", i)
		}
	}
	if took := time.Since(began); took > sending+2*delay+150*time.Millisecond {
		t.Errorf("200 lines sent over %v took %v to come back, want about two delays of %v more", sending, took, delay)
	}
}

// A cut link passes nothing in either direction and tells nobody. The
// connection stays open and a new one can still be made, and neither gets
// an answer. When the link is restored, what was sent arrives.
func TestACutLinkPassesNothingAndClosesNothingUntilItIsRestored(t *testing.T) {
	l, addr := through(t, 0)
	old := call(t, addr)
	if _, ok := old.ask("before", 5*time.Second); !ok {
		t.Fatal("no answer through an uncut link")
	}

	l.Cut()
	sent := time.Now()
	if _, ok := old.ask("during", 300*time.Millisecond); ok {
		t.Error("a question on a connection from before the cut was answered while the link was cut")
	}
	fresh := call(t, addr)
	if _, ok := fresh.ask("new connection", 300*time.Millisecond); ok {
		t.Error("a question on a connection made during the cut was answered while the link was cut")
	}
	// Neither was closed: both are still waiting.
	for name, c := range map[string]*caller{"the old connection": old, "the new connection": fresh} {
		_ = c.conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := c.read.Peek(1); !isTimeout(err) {
			t.Errorf("%s saw %v while the link was cut, want only silence", name, err)
		}
	}

	l.Restore()
	if _, ok := old.answer("during", sent, 5*time.Second); !ok {
		t.Error("what was sent during the cut did not arrive after the link was restored")
	}
	if _, ok := fresh.answer("new connection", sent, 5*time.Second); !ok {
		t.Error("the connection made during the cut did not work after the link was restored")
	}
}

// An answer that is on its way back when the link is cut is held too: the
// cut is in both directions.
func TestACutLinkAlsoHoldsWhatIsOnItsWayBack(t *testing.T) {
	const delay = 100 * time.Millisecond
	l, addr := through(t, delay)
	c := call(t, addr)
	c.ask("warm up", 5*time.Second)

	began := time.Now()
	if _, err := fmt.Fprintln(c.conn, "half way"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(delay + delay/2) // the question has arrived, and its answer is crossing
	l.Cut()
	if _, ok := c.answer("half way", began, 400*time.Millisecond); ok {
		t.Fatal("an answer that was crossing when the link was cut arrived all the same")
	}
	l.Restore()
	if _, ok := c.answer("half way", began, 5*time.Second); !ok {
		t.Error("the answer did not arrive after the link was restored")
	}
}

// The link's switch is an HTTP page, so that a script can cut the link
// between real programs.
func TestTheLinkIsCutAndItsDelaySetOverHTTP(t *testing.T) {
	l, addr := through(t, 0)
	ts := httptest.NewServer(l.Handler())
	defer ts.Close()
	put := func(body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/link", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var page map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&page)
		return resp.StatusCode, page
	}
	c := call(t, addr)
	c.ask("warm up", 5*time.Second)

	if code, page := put(`{"cut": true}`); code != http.StatusOK || page["cut"] != true {
		t.Fatalf(`PUT {"cut": true} answered %d %v`, code, page)
	}
	sent := time.Now()
	if _, ok := c.ask("cut", 200*time.Millisecond); ok {
		t.Error("an answer arrived after the link was cut over HTTP")
	}
	// A change of delay alone leaves the link cut.
	if code, page := put(`{"delay_ms": 50}`); code != http.StatusOK || page["cut"] != true || page["delay_ms"] != 50.0 {
		t.Errorf(`PUT {"delay_ms": 50} answered %d %v, want the link still cut and a delay of 50`, code, page)
	}
	if code, page := put(`{"cut": false}`); code != http.StatusOK || page["cut"] != false || page["delay_ms"] != 50.0 {
		t.Errorf(`PUT {"cut": false} answered %d %v, want the link restored and the delay kept`, code, page)
	}
	if _, ok := c.answer("cut", sent, 5*time.Second); !ok {
		t.Error("no answer after the link was restored over HTTP")
	}
	if took, ok := c.ask("slower now", 5*time.Second); !ok || took < 100*time.Millisecond {
		t.Errorf("with the delay set to 50 ms an answer took %v (arrived: %v), want at least 100 ms", took, ok)
	}

	resp, err := http.Get(ts.URL + "/link")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Forwards []link.Forward `json:"forwards"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&page)
	_ = resp.Body.Close()
	if len(page.Forwards) != 1 || page.Forwards[0].Listen != addr {
		t.Errorf("GET /link lists %v, want the one forward on %s", page.Forwards, addr)
	}
	for _, bad := range []string{`{"cut": "yes"}`, `{"delay_ms": -1}`, `{"cutt": true}`, `nonsense`} {
		if code, _ := put(bad); code != http.StatusBadRequest {
			t.Errorf("PUT %s answered %d, want 400", bad, code)
		}
	}
}

// A server behind a cut link that goes away is not heard going. A dead
// path carries no goodbye, so the caller sees only silence until the link
// is restored, and the end of the connection then.
func TestTheEndOfAConnectionIsHeldWhileTheLinkIsCut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	far := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			far <- c
		}
	}()
	l := link.New(0)
	t.Cleanup(l.Close)
	addr, err := l.Forward("127.0.0.1:0", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := call(t, addr)
	var server net.Conn
	select {
	case server = <-far:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection did not reach the far side")
	}

	l.Cut()
	_ = server.Close()
	_ = c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := c.read.Peek(1); !isTimeout(err) {
		t.Errorf("the far side closed while the link was cut and the caller saw %v, want only silence", err)
	}

	l.Restore()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.read.Peek(1); err == nil || isTimeout(err) {
		t.Errorf("after the link was restored the caller saw %v, want the end of the connection", err)
	}
}

// Closing the link also ends a connection that has nothing on its way.
func TestClosingTheLinkEndsAConnectionThatIsSayingNothing(t *testing.T) {
	l, addr := through(t, 0)
	c := call(t, addr)
	c.ask("warm up", 5*time.Second)
	l.Close()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.read.ReadString('\n'); err == nil || isTimeout(err) {
		t.Errorf("after the link was closed the idle connection gave %v, want it ended", err)
	}
}

// Closing the link ends the connections through it, also while it is cut,
// so that a test that cut a link does not leave its callers hanging.
func TestClosingACutLinkEndsItsConnections(t *testing.T) {
	l, addr := through(t, 0)
	c := call(t, addr)
	c.ask("warm up", 5*time.Second)
	l.Cut()
	if _, err := fmt.Fprintln(c.conn, "into the cut"); err != nil {
		t.Fatal(err)
	}
	l.Close()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.read.ReadString('\n'); err == nil || isTimeout(err) {
		t.Errorf("after the link was closed the connection gave %v, want it ended", err)
	}
}

func isTimeout(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}
