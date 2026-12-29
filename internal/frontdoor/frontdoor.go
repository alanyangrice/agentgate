// Package frontdoor is the one address a client is given when there are two
// gateways.
//
// A client such as OpenCode takes a single address. With two gateways,
// something has to stand at that address and pass each request on to a
// gateway that is alive. That something must not become the new single
// point of failure, so it is a small program that runs on the client's own
// machine: if it dies, only that one client is affected, and it would have
// been affected anyway.
//
// It keeps to three rules.
//
//  1. One gateway is used at a time. The gateways are listed in order, and
//     every request goes to the first one that is healthy. The other
//     stands by. A gateway is a scheduler: it holds the waiting line, the
//     slot counts and the record of what each model server has cached, all
//     in its own memory. With one gateway in use there is one line and one
//     record, and nothing has to be kept in step (docs/design.md, "Two
//     gateways").
//
//  2. A gateway that fails before it has answered is not the client's
//     problem. The gateway sends nothing, not even the status, until the
//     first text of a reply exists. Until then the request can be sent to
//     the other gateway and the client never learns of it.
//
//  3. A gateway that fails after a reply has started cannot be hidden. The
//     reply then ends the way the gateway ends one it cannot finish: with
//     an error event and no closing [DONE], so that the client can tell a
//     cut-off reply from a whole one and send the request again. A reply
//     that already has its [DONE] is whole, and gets nothing more.
//
// A gateway that answers no health check for a short while is not sent new
// requests, and its replies are left running: it may only have paused. They
// are ended once it has been silent for much longer (Config.GiveUp).
//
// A gateway that was down is used again once it has answered a few health
// checks in a row. Replies already running through the other one finish
// there.
//
// A gateway that is told to stop (SIGTERM) answers its health check with
// 503 and finishes what it has. The front door sends it nothing new and
// leaves its replies alone, so a planned restart costs no client an error.
package frontdoor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alanyangrice/agentgate/internal/openai"
)

// Config says which gateways there are and how they are watched.
type Config struct {
	// Gateways are the gateways' addresses, the preferred one first.
	Gateways []*url.URL
	// CheckEvery is the time between health checks of each gateway, and
	// how long one check may take.
	CheckEvery time.Duration
	// Fall is how many checks in a row must fail before a gateway is
	// taken to be down. A failed request takes it down at once.
	Fall int
	// GiveUp is how many checks in a row must get no answer at all before
	// the replies running through the gateway are ended. It is larger
	// than Fall on purpose. A gateway that pauses for a moment, because
	// its machine was busy or the network changed, goes on with its
	// replies when it wakes, and ending them early would cost each client
	// a reply it was about to get whole. New refuses one below Fall.
	GiveUp int
	// Rise is how many checks in a row must pass before a gateway that
	// was down is used again. It keeps a gateway that crashes and
	// restarts in a loop out of use, and gives one that has just started
	// time to hear from the model servers.
	Rise int
	// MaxBodyBytes is the largest request body passed on.
	MaxBodyBytes int64
	Log          *slog.Logger
}

// Door passes requests on to the first healthy gateway.
type Door struct {
	cfg    Config
	client *http.Client

	mu       sync.Mutex
	gateways []*gateway // in order of preference
}

// gateway is what the door knows about one gateway. Its fields are guarded
// by Door.mu.
type gateway struct {
	url *url.URL
	up  bool
	// run counts the health checks in a row that disagreed with up.
	run int
	// silent counts the health checks in a row that got no answer at all.
	silent int
	// open ends when the gateway is taken out of use. Every request the
	// gateway has not begun to answer is tied to it, so that it moves to
	// the next gateway at once and its client never knows.
	open context.Context
	shut context.CancelFunc
	// alive ends when the gateway has been silent for GiveUp checks.
	// Every request in flight through the gateway is tied to it, also
	// the replies that have begun, so that none waits for ever on a
	// gateway that will never answer.
	alive  context.Context
	giveUp context.CancelFunc
}

// answer is how a gateway took one health check.
type answer int

const (
	// healthy: it answered that it is up.
	healthy answer = iota
	// closed: it answered, or its machine did, that it takes no requests.
	// The gateway has stopped, and its connections broke with it, or it
	// is shutting down and finishing the replies it has.
	closed
	// silent: nothing came back. The gateway is frozen, or its machine
	// or the network between is gone, and the requests in flight through
	// it would wait for ever.
	silent
)

// New returns a door. Every gateway starts as healthy, so the first request
// does not have to wait for the first health check.
//
// It refuses limits that cannot be meant. The one that matters most is
// GiveUp below Fall: left at zero, it would end every running reply at the
// first health check that got no answer.
func New(cfg Config) (*Door, error) {
	switch {
	case len(cfg.Gateways) == 0:
		return nil, errors.New("the front door needs at least one gateway")
	case cfg.CheckEvery <= 0:
		return nil, fmt.Errorf("the time between health checks is %v, and must be more than zero", cfg.CheckEvery)
	case cfg.Fall < 1 || cfg.Rise < 1:
		return nil, fmt.Errorf("fall is %d and rise is %d, and each must be at least 1", cfg.Fall, cfg.Rise)
	case cfg.GiveUp < cfg.Fall:
		return nil, fmt.Errorf("give-up is %d and fall is %d: replies that are running would be ended before new requests stop being sent, so give-up must be at least fall", cfg.GiveUp, cfg.Fall)
	}
	d := &Door{cfg: cfg, client: &http.Client{
		// No overall timeout: a request may wait in line and then stream
		// for minutes. Only connecting is limited, so that a gateway
		// whose machine has vanished costs one request a short wait.
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 64,
		},
	}}
	for _, u := range cfg.Gateways {
		g := &gateway{url: u, up: true}
		g.open, g.shut = context.WithCancel(context.Background())
		g.alive, g.giveUp = context.WithCancel(context.Background())
		d.gateways = append(d.gateways, g)
	}
	return d, nil
}

// Watch checks every gateway's health until ctx ends.
func (d *Door) Watch(ctx context.Context) {
	tick := time.NewTicker(d.cfg.CheckEvery)
	defer tick.Stop()
	for {
		var checks sync.WaitGroup
		for _, g := range d.gateways {
			checks.Go(func() { d.heard(g, d.check(ctx, g)) })
		}
		checks.Wait()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// check asks one gateway whether it is up.
func (d *Door) check(ctx context.Context, g *gateway) answer {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.CheckEvery)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.url.JoinPath("healthz").String(), nil)
	if err != nil {
		return closed
	}
	resp, err := d.client.Do(req)
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return closed
	case err != nil:
		return silent
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return closed
	}
	return healthy
}

// heard records the result of one health check.
func (d *Door) heard(g *gateway, a answer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// A gateway that says nothing for long enough is given up on, with
	// the replies running through it. One that is closed is not: a
	// gateway that was told to stop is finishing its replies, and cutting
	// them would turn a planned restart into errors for every client.
	if a != silent {
		g.silent = 0
	} else if g.silent++; g.silent >= d.cfg.GiveUp && g.alive.Err() == nil {
		g.giveUp()
		d.cfg.Log.Warn("gateway does not answer: gave up on the requests in flight through it", "gateway", g.url.String())
	}
	if (a == healthy) == g.up {
		g.run = 0
		return
	}
	g.run++
	switch {
	case g.up && g.run >= d.cfg.Fall:
		d.takeDown(g, "it failed its health checks")
	case !g.up && g.run >= d.cfg.Rise:
		g.up, g.run = true, 0
		g.open, g.shut = context.WithCancel(context.Background())
		if g.alive.Err() != nil {
			g.alive, g.giveUp = context.WithCancel(context.Background())
		}
		d.cfg.Log.Info("gateway is healthy again and back in use", "gateway", g.url.String())
	}
}

// failed records that a request to the gateway got no answer. One is
// enough to stop using it: the next request should not pay for finding out
// again.
func (d *Door) failed(g *gateway, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if g.up {
		d.takeDown(g, err.Error())
	}
}

// takeDown stops sending new requests to a gateway, and moves the requests
// it has not begun to answer to the next one. The replies that have begun
// are left alone: if the gateway is gone, each of them finds out on its own
// connection. The caller holds d.mu.
func (d *Door) takeDown(g *gateway, why string) {
	g.up, g.run = false, 0
	g.shut()
	d.cfg.Log.Warn("gateway taken out of use", "gateway", g.url.String(), "reason", why)
}

// order is the gateways to try for one request: the healthy ones in order
// of preference, and after them the others. A gateway believed to be down
// is still better than no answer at all, and the belief may be out of date.
func (d *Door) order() []*gateway {
	d.mu.Lock()
	defer d.mu.Unlock()
	order := make([]*gateway, 0, len(d.gateways))
	for _, up := range []bool{true, false} {
		for _, g := range d.gateways {
			if g.up == up {
				order = append(order, g)
			}
		}
	}
	return order
}

// Status is what the door believes about the gateways.
type Status struct {
	// InUse is the gateway new requests go to now.
	InUse    string          `json:"in_use"`
	Gateways []GatewayStatus `json:"gateways"`
}

// GatewayStatus is the door's view of one gateway.
type GatewayStatus struct {
	URL string `json:"url"`
	Up  bool   `json:"up"`
}

func (d *Door) status() Status {
	s := Status{InUse: d.order()[0].url.String()}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, g := range d.gateways {
		s.Gateways = append(s.Gateways, GatewayStatus{URL: g.url.String(), Up: g.up})
	}
	return s
}

// hopHeaders describe one connection and are not passed on to the next.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// ServeHTTP passes one request on. GET /frontdoor/status is answered by
// the door itself.
func (d *Door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/frontdoor/status" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(d.status())
		return
	}
	// The whole body is read first, so that it can be sent a second time.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, d.cfg.MaxBodyBytes))
	if err != nil {
		openai.WriteError(w, http.StatusRequestEntityTooLarge, openai.ErrInvalidRequest, "the request body is too large or could not be read")
		return
	}
	for _, g := range d.order() {
		resp, release, err := d.send(r, g, body)
		if r.Context().Err() != nil {
			return // the client left; nobody is listening
		}
		if err != nil {
			// Nothing has been sent to the client, so the next gateway
			// can take the request and the client never knows.
			d.failed(g, err)
			continue
		}
		defer release()
		d.relay(w, r, g, resp)
		return
	}
	openai.WriteError(w, http.StatusBadGateway, openai.ErrUpstream, "no gateway could be reached")
}

// send passes the request to one gateway and waits for the start of its
// answer. The caller calls release when it is done with the answer.
func (d *Door) send(r *http.Request, g *gateway, body []byte) (*http.Response, func(), error) {
	ctx, cancel := context.WithCancel(r.Context())
	d.mu.Lock()
	open, alive := g.open, g.alive
	d.mu.Unlock()
	// Give up on this try once the gateway has been silent for too long,
	// and, until it has begun to answer, the moment it is taken out of
	// use. A
	// gateway that is out of use already is tried as a last resort, and
	// then there is nothing to tie the try to.
	waiting, release := func() bool { return true }, func() bool { return true }
	if open.Err() == nil {
		waiting = context.AfterFunc(open, cancel)
	}
	if alive.Err() == nil {
		release = context.AfterFunc(alive, cancel)
	}
	out, err := http.NewRequestWithContext(ctx, r.Method, g.url.JoinPath(r.URL.Path).String(), bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	out.URL.RawQuery = r.URL.RawQuery
	out.Header = r.Header.Clone()
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := d.client.Do(out)
	if err == nil && !waiting() {
		// The gateway was taken out of use in the moment its answer
		// began. None of it has reached the client, so it is dropped.
		_ = resp.Body.Close()
		err = errors.New("the gateway was taken out of use")
	}
	if err != nil {
		waiting()
		release()
		cancel()
		return nil, nil, err
	}
	return resp, func() { release(); cancel(); _ = resp.Body.Close() }, nil
}

// relay copies a gateway's answer to the client as it arrives.
func (d *Door) relay(w http.ResponseWriter, r *http.Request, g *gateway, resp *http.Response) {
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	for _, h := range hopHeaders {
		w.Header().Del(h)
	}
	// Says which gateway answered, for anyone looking into a request.
	w.Header().Set("X-Gateway", g.url.String())
	w.WriteHeader(resp.StatusCode)
	flush := http.NewResponseController(w).Flush

	streamed := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	// held is the start of an event whose end has not arrived yet. Only
	// whole events are passed on, so that a reply cut in the middle of
	// one never reaches the client as half a line.
	var held []byte
	// done is set once the closing [DONE] has been passed on. The client
	// then holds a whole reply, whatever happens to the gateway next.
	done := false
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		chunk := buf[:n]
		if streamed {
			// An event ends with a blank line. Pass on everything up
			// to the last one and keep the rest for the next read.
			held = append(held, chunk...)
			whole := bytes.LastIndex(held, []byte("\n\n")) + 2
			if whole < 2 {
				whole = 0
			}
			chunk, held = held[:whole], held[whole:]
			done = done || bytes.Contains(chunk, []byte("data: "+openai.Done+"\n\n"))
		}
		if len(chunk) > 0 {
			if _, werr := w.Write(chunk); werr != nil {
				return // the client left
			}
			_ = flush()
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) && len(held) == 0 {
			return // the whole answer has been passed on
		}
		if r.Context().Err() != nil {
			return // the client left
		}
		d.failed(g, err)
		if done {
			// The gateway died after the last event and before it
			// closed the reply. An error event here would follow
			// [DONE], and the client could no longer tell this whole
			// reply from a cut one.
			return
		}
		if !streamed {
			// An unstreamed answer cut short cannot be marked as such
			// from inside. Dropping the connection is the one signal
			// left: the client sees a body shorter than promised.
			panic(http.ErrAbortHandler)
		}
		fail, _ := json.Marshal(openai.ErrorBody{Error: openai.Error{
			Message: "the gateway stopped answering in the middle of the reply",
			Type:    openai.ErrUpstream,
			Code:    http.StatusBadGateway,
		}})
		_ = openai.WriteEvent(w, fail)
		_ = flush()
		return
	}
}
