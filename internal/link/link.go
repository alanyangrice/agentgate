// Package link stands in for the network between two clouds.
//
// With model servers in two clouds, the gateway reaches the far ones over a
// private link, and their heartbeats come back over it. Two things about
// that link matter to the gateway and the autoscaler, and neither can be
// had from two programs on one machine: it takes time to cross, and it can
// break while the machines on both sides keep running.
//
// A Link forwards TCP connections. Everything that passes is held for the
// delay, in each direction, so one question and its answer take twice the
// delay longer. When the link is cut, nothing passes in either direction
// until it is restored. Connections are not closed and new ones are still
// taken, and what was sent sits where it is. That is what a tunnel that
// went down looks like from both ends: nobody is told, and everybody waits.
// It is the harder case of the two. A link that refused connections would
// tell the caller at once.
//
// One thing a network does that this does not: when either side ends its
// half of a connection, the link ends both. A caller that says "that was
// all" and then waits for an answer loses it here. Nothing in this
// repository does that.
//
// It is for tests and for scripts/local.sh. Nothing in the gateway uses it.
package link

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// Link is a set of forwarded addresses that share one delay and are cut and
// restored together.
type Link struct {
	mu        sync.Mutex
	delay     time.Duration
	open      chan struct{} // closed while the link passes traffic
	listeners []net.Listener
	conns     map[net.Conn]struct{}
	forwards  []Forward
	closed    bool
}

// Forward is one address the link listens on and where it sends what
// arrives there.
type Forward struct {
	Listen string `json:"listen"`
	Target string `json:"target"`
}

// New returns a link that holds everything for delay in each direction.
func New(delay time.Duration) *Link {
	open := make(chan struct{})
	close(open)
	return &Link{delay: delay, open: open, conns: map[net.Conn]struct{}{}}
}

// Forward starts listening on listen and passes every connection on to
// target. It returns the address it listens on, which is useful when listen
// asked for any free port.
func (l *Link) Forward(listen, target string) (string, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return "", fmt.Errorf("link: %w", err)
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = ln.Close()
		return "", errors.New("link: closed")
	}
	l.listeners = append(l.listeners, ln)
	l.forwards = append(l.forwards, Forward{Listen: ln.Addr().String(), Target: target})
	l.mu.Unlock()
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go l.carry(in, target)
		}
	}()
	return ln.Addr().String(), nil
}

// carry joins one connection that arrived to a new one to the target.
func (l *Link) carry(in net.Conn, target string) {
	// Opening a connection takes one trip across the link and back
	// before anything can be sent on it. While the link is cut, the far
	// side never hears of the connection at all.
	if !l.wait(time.Now().Add(2 * l.Delay())) {
		_ = in.Close()
		return
	}
	out, err := net.Dial("tcp", target)
	if err != nil {
		_ = in.Close()
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = in.Close()
		_ = out.Close()
		return
	}
	l.conns[in], l.conns[out] = struct{}{}, struct{}{}
	l.mu.Unlock()
	go l.pass(out, in)
	l.pass(in, out)
	l.mu.Lock()
	delete(l.conns, in)
	delete(l.conns, out)
	l.mu.Unlock()
}

// piece is some bytes on their way across, and when they may arrive.
type piece struct {
	data []byte
	due  time.Time
}

// pass copies what arrives on from to to, each piece one delay later, and
// holds everything while the link is cut. The pieces keep their order.
func (l *Link) pass(to, from net.Conn) {
	// A sender that gets far ahead of a cut link is slowed down by this
	// limit, as a full network buffer would slow it.
	crossing := make(chan piece, 256)
	go func() {
		defer close(crossing)
		for {
			buf := make([]byte, 32<<10)
			n, err := from.Read(buf)
			if n > 0 {
				crossing <- piece{buf[:n], time.Now().Add(l.Delay())}
			}
			if err != nil {
				return
			}
		}
	}()
	ok := true
	for p := range crossing {
		if !ok {
			continue // only emptying what the reader still hands over
		}
		if ok = l.wait(p.due); ok {
			_, err := to.Write(p.data)
			ok = err == nil
		}
		if !ok {
			// Nothing more can be delivered, so stop reading too.
			_ = from.Close()
		}
	}
	// The sender has closed, or the far side has gone. Either way the
	// other end is told, after the delay.
	if ok {
		l.wait(time.Now().Add(l.Delay()))
	}
	_ = to.Close()
	_ = from.Close()
}

// wait returns once the time is due and the link is not cut. It reports
// false if the link was closed for good meanwhile.
func (l *Link) wait(due time.Time) bool {
	time.Sleep(time.Until(due))
	for {
		l.mu.Lock()
		open, closed := l.open, l.closed
		l.mu.Unlock()
		if closed {
			return false
		}
		select {
		case <-open:
			return true
		case <-time.After(50 * time.Millisecond):
			// Look again, in case the link was closed while cut.
		}
	}
}

// Delay is how long the link holds what passes, in each direction.
func (l *Link) Delay() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.delay
}

// SetDelay changes the delay for everything sent from now on.
func (l *Link) SetDelay(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delay = max(d, 0)
}

// Cut stops everything from passing, in both directions, until Restore.
func (l *Link) Cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.open:
		l.open = make(chan struct{})
	default: // already cut
	}
}

// Restore lets traffic pass again. What was held while the link was cut
// goes through, as packets sent again would.
func (l *Link) Restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.open:
	default:
		close(l.open)
	}
}

// IsCut reports whether the link is cut now.
func (l *Link) IsCut() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.open:
		return false
	default:
		return true
	}
}

// Close stops listening and closes every connection.
func (l *Link) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for _, ln := range l.listeners {
		_ = ln.Close()
	}
	for c := range l.conns {
		_ = c.Close()
	}
}

// status is what GET /link answers and what PUT /link takes. In a PUT,
// a field that is left out is left as it is.
type status struct {
	Cut      *bool     `json:"cut,omitempty"`
	DelayMS  *float64  `json:"delay_ms,omitempty"`
	Forwards []Forward `json:"forwards,omitempty"`
}

// Handler serves the link's switch: GET /link shows whether it is cut, its
// delay and what it forwards, and PUT /link with {"cut": true} or
// {"delay_ms": 30} changes it.
func (l *Link) Handler() http.Handler {
	mux := http.NewServeMux()
	show := func(w http.ResponseWriter) {
		cut, ms := l.IsCut(), float64(l.Delay())/float64(time.Millisecond)
		l.mu.Lock()
		forwards := append([]Forward(nil), l.forwards...)
		l.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status{Cut: &cut, DelayMS: &ms, Forwards: forwards})
	}
	mux.HandleFunc("GET /link", func(w http.ResponseWriter, _ *http.Request) { show(w) })
	mux.HandleFunc("PUT /link", func(w http.ResponseWriter, r *http.Request) {
		var want status
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&want); err != nil || (want.DelayMS != nil && *want.DelayMS < 0) {
			http.Error(w, `the body must be JSON such as {"cut": true} or {"delay_ms": 30}`, http.StatusBadRequest)
			return
		}
		if want.DelayMS != nil {
			l.SetDelay(time.Duration(*want.DelayMS * float64(time.Millisecond)))
		}
		if want.Cut != nil {
			if *want.Cut {
				l.Cut()
			} else {
				l.Restore()
			}
		}
		show(w)
	})
	return mux
}
