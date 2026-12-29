package registry

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Live is a Registry that model servers join by themselves.
//
// A server says "I exist, here is my address and my size" by sending a
// heartbeat, and it keeps saying so. The first heartbeat registers it, and
// every later one is the same call, so a server does not need to know
// whether the gateway has heard of it before or has just restarted. A
// server that stays silent for longer than the limit is dropped: it is
// given no new requests until it is heard from again.
//
// It works like a roll call that never ends. Nobody has to report a death,
// which matters because a machine that loses power cannot report anything.
// The price is the limit itself: a dead server is still offered requests
// until the limit has passed, and those requests fail and are retried.
//
// Dropping a server only stops new requests going to it. The list never
// cuts a request that is running there. The gateway asks Silent about the
// server of a request it has heard nothing on, and gives up on that one
// request when the server's heartbeats have stopped as well.
//
// Being heard from is not enough to be given requests. A server also says
// what state it is in, and only one that is serving gets work (State). And
// a server whose requests keep failing is set aside for a while, whatever
// it says about itself (health.go).
type Live struct {
	limits Limits
	log    *slog.Logger

	mu      sync.Mutex
	members map[core.ServerID]*member
}

type member struct {
	server core.Server
	heard  time.Time
	// fixed is true for a server listed in the config file. It sends no
	// heartbeats and is never dropped.
	fixed bool
	// state is the server's own word, from its last heartbeat: Starting,
	// Serving or Draining. A fixed server is always Serving.
	state State
	// The rest is what the gateway has seen for itself (health.go).
	// failed is how many tries in a row have failed on the server.
	failed int
	// asideUntil is when the server, set aside for failing, may be tried
	// again. Zero if it is not set aside.
	asideUntil time.Time
	// asideAt is when it was last set aside. A try that began before
	// then says nothing about how the server is now.
	asideAt time.Time
	// rests is how many times in a row it has been set aside without a
	// request working in between.
	rests int
}

// Limits are the numbers the list works from.
type Limits struct {
	// DropAfter is how long a server may send no heartbeat before it is
	// dropped.
	DropAfter time.Duration
	// SetAsideAfter is how many tries in a row must fail on a server
	// before it is set aside. 0 means never.
	SetAsideAfter int
	// SetAsideFor is how long a server is set aside the first time. Each
	// time the request that tries it afterwards fails too, it is set
	// aside for twice as long, up to eight times this.
	SetAsideFor time.Duration
}

// NewLive returns a registry that starts with the fixed servers and drops
// any other server that has sent no heartbeat for limits.DropAfter.
func NewLive(fixed []core.Server, limits Limits, log *slog.Logger) *Live {
	r := &Live{limits: limits, log: log, members: make(map[core.ServerID]*member)}
	for _, s := range fixed {
		r.members[s.ID] = &member{server: s, fixed: true, state: Serving}
	}
	return r
}

// MaxDelay is the longest delay a heartbeat may report. Routing weighs a
// server's delay against the time a request takes to read, so a wrong number
// must not get in. A server this far away could not serve anyone: its
// heartbeats would be late and it would be dropped from the list.
const MaxDelay = time.Minute

var errDelay = fmt.Errorf("delay_ms must be between 0 and %d", MaxDelay/time.Millisecond)

// Heartbeat records that the server is alive now, and what state it says
// it is in. It adds a server that is not known yet, and takes over the
// address and size of one that is, so a server that comes back changed is
// seen as it is now.
func (r *Live) Heartbeat(s core.Server, state State) error {
	if u, err := url.Parse(s.URL); s.ID == "" || err != nil || u.Scheme == "" || u.Host == "" || s.Slots <= 0 || s.CacheTokens <= 0 {
		return errors.New("a model server needs an id, a full url such as http://host:port, and slots and cache_tokens above 0")
	}
	if s.Delay < 0 || s.Delay > MaxDelay {
		return errDelay
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.members[s.ID]
	switch {
	case m == nil:
		r.members[s.ID] = &member{server: s, heard: time.Now(), state: state}
		r.log.Info("model server registered", "server", s.ID, "url", s.URL, "slots", s.Slots, "cache_tokens", s.CacheTokens, "state", state, "cloud", s.Cloud)
	case m.fixed:
		return fmt.Errorf("the id %q belongs to a model server listed in the gateway's config file", s.ID)
	default:
		if m.state != state {
			r.log.Info("model server changed state", "server", s.ID, "was", m.state, "now", state)
		}
		m.server, m.heard, m.state = s, time.Now(), state
	}
	return nil
}

// Servers implements Registry: the servers that may be given a request
// now. A server that is starting or draining is left out, and so is one
// set aside for failing (health.go).
func (r *Live) Servers(context.Context) ([]core.Server, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.dropSilent(now)
	var out, aside []core.Server
	for _, m := range r.members {
		if m.state != Serving {
			continue
		}
		switch {
		case m.asideUntil.IsZero():
			out = append(out, m.server)
		case now.Before(m.asideUntil):
			aside = append(aside, m.server)
		default:
			// Its time aside is over. Whether it works again is not
			// known, so it is offered with a single slot: one request
			// finds out, and not as many as the server has slots.
			trial := m.server
			trial.Slots = 1
			out = append(out, trial)
		}
	}
	if len(out) == 0 {
		// Every server is failing. Setting them all aside would refuse
		// every request for certain, and trying one may still work.
		out = aside
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// dropSilent takes servers that have stopped sending heartbeats off the
// list. It runs whenever the list is read, which happens every time a
// request is placed, so it needs no clock of its own. The caller holds
// r.mu.
func (r *Live) dropSilent(now time.Time) {
	for id, m := range r.members {
		if silent := now.Sub(m.heard); !m.fixed && silent > r.limits.DropAfter {
			delete(r.members, id)
			r.log.Warn("model server dropped: no heartbeat", "server", id, "silent_seconds", silent.Seconds())
		}
	}
}

// Silent reports whether the server's heartbeats have stopped: it is not on
// the list, or it sent its last one more than DropAfter ago. A server from
// the config file sends none and is never silent.
func (r *Live) Silent(id core.ServerID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.members[id]
	return m == nil || !m.fixed && time.Since(m.heard) > r.limits.DropAfter
}

// DropAfter is how long a server may send no heartbeat before it is
// dropped.
func (r *Live) DropAfter() time.Duration { return r.limits.DropAfter }

// heartbeat is the body of a heartbeat. The server's ID is in the address:
// PUT /servers/{id}.
type heartbeat struct {
	URL         string `json:"url"`
	Slots       int    `json:"slots"`
	CacheTokens int    `json:"cache_tokens"`
	// State is "starting", "serving" or "draining". Left out, it means
	// serving.
	State string `json:"state,omitempty"`
	// Cloud is the place the server runs in, such as "aws" or "azure".
	// Left out, the server did not say.
	Cloud string `json:"cloud,omitempty"`
	// DelayMS is how many milliseconds a message takes to reach this
	// gateway from the server and come back, as the server's last
	// heartbeats measured it. Left out, it has not been measured.
	DelayMS float64 `json:"delay_ms,omitempty"`
}

// Handler serves PUT /servers/{id}, the address model servers send their
// heartbeats to. Each one must carry key, because whoever registers a
// server is sent prompts.
func (r *Live) Handler(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			http.Error(w, "missing or wrong server key; send it as \"Authorization: Bearer <key>\"", http.StatusUnauthorized)
			return
		}
		// Fields this gateway does not know are ignored, so that a newer
		// model server can say more without being refused.
		var hb heartbeat
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&hb); err != nil {
			http.Error(w, "the body must be JSON with url, slots and cache_tokens, and may have state, cloud and delay_ms", http.StatusBadRequest)
			return
		}
		id, err := core.ParseServerID(req.PathValue("id"))
		var state State
		if err == nil {
			state, err = ParseState(hb.State)
		}
		var cloud core.CloudName
		if err == nil && hb.Cloud != "" {
			cloud, err = core.ParseCloudName(hb.Cloud)
		}
		if err == nil {
			delay := time.Duration(hb.DelayMS * float64(time.Millisecond))
			err = r.Heartbeat(core.Server{ID: id, URL: hb.URL, Slots: hb.Slots, CacheTokens: hb.CacheTokens, Cloud: cloud, Delay: delay}, state)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// Announce is the model server's side: it sends a heartbeat for self to the
// gateway every interval until ctx ends. A gateway that cannot be reached
// is simply tried again, so the two can start in either order and either
// can restart.
//
// A heartbeat means "I am running", not "send me requests". Each one
// carries what state reports at that moment, and the gateway sends requests
// only to a server that says Serving. So a server that is still loading its
// model says Starting, and one that has been told to wind down says
// Draining.
//
// The gateway's name may stand for several gateways: on Kubernetes one name
// lists every gateway pod, and while the gateway is being replaced there
// are two. Each gateway keeps its own list, so each must hear the
// heartbeat. Announce looks the name up again every interval and keeps one
// sender going for each address it finds. A gateway that has just started
// is on the list before it takes its first request, and one that is
// finishing its last replies still knows the servers it needs for them.
//
// Each sender still asks for the gateway by its name. Only the connection
// is made to that sender's address. So a gateway reached over https is
// checked against the name on its certificate, and a proxy in front of the
// gateways that tells sites apart by name sees the name.
//
// Each heartbeat also says how long the last ones took to go to the gateway
// and come back. The gateway cannot time that itself, because it is the
// server that calls. It is the shortest of the last few round trips: the
// network's delay is the part no heartbeat can go under, and a slow one
// only shows that something else was busy for a moment.
// Each gateway is told the delay to itself: every sender keeps its own
// round trips, so a gateway far away is not told the delay to a near one.
//
// vLLM does not do this by itself. On a real GPU machine a small program
// beside vLLM would call Announce. The fake model server calls it directly.
//
// taken, if not nil, is called each time a gateway has taken a heartbeat.
// It is how a server knows it is still in touch with a gateway, and so when
// it is not: a machine that no gateway has heard for a long while serves
// nobody and still costs money, and can turn itself off.
func Announce(ctx context.Context, gatewayURL, key string, self core.Server, state func() State, interval time.Duration, log *slog.Logger, taken func()) {
	senders := map[string]context.CancelFunc{} // by the address each one connects to
	tick := time.NewTicker(interval)
	defer tick.Stop()
	lost := false
	for {
		found, err := resolve(ctx, gatewayURL)
		// A name that cannot be looked up for a moment changes nothing:
		// the senders there are carry on. Otherwise a hiccup of the name
		// service would take every model server off every gateway's list.
		if (err != nil) != lost && ctx.Err() == nil {
			lost = err != nil
			if lost {
				log.Warn("cannot look up the gateway's name; trying again", "gateway", gatewayURL, "error", err)
			}
		}
		if err == nil {
			for addr, stop := range senders {
				if !slices.Contains(found, addr) {
					stop()
					delete(senders, addr)
				}
			}
			for _, addr := range found {
				if _, ok := senders[addr]; !ok {
					one, stop := context.WithCancel(ctx)
					senders[addr] = stop
					go announceTo(one, gatewayURL, addr, key, self, state, interval, log, taken)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// resolve says where to connect for every gateway the name in gatewayURL
// stands for: one "ip:port" each. Tests replace it.
var resolve = func(ctx context.Context, gatewayURL string) ([]string, error) {
	u, err := url.Parse(gatewayURL)
	if err != nil || u.Hostname() == "" {
		// Not an address this can take apart. Send to it as it is, and
		// let the sender report what is wrong with it.
		return []string{""}, nil
	}
	ips, err := net.DefaultResolver.LookupHost(ctx, u.Hostname())
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.JoinHostPort(ip, port(u)))
	}
	return out, nil
}

// port is the port a connection to u goes to: the one written in it, or the
// usual one for http or https.
func port(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "https":
		return "443"
	default:
		return "80"
	}
}

// newTransport makes the connections of one sender. Each sender has its
// own, so that the connections to one gateway are never reused for
// another. Tests replace it.
var newTransport = func() *http.Transport { return http.DefaultTransport.(*http.Transport).Clone() }

// announceTo sends heartbeats to one gateway until ctx ends. The requests
// are for gatewayURL, and the connection is made to connectTo, one of the
// addresses its name stands for. An empty connectTo leaves the connection
// to gatewayURL as well.
func announceTo(ctx context.Context, gatewayURL, connectTo, key string, self core.Server, state func() State, interval time.Duration, log *slog.Logger, taken func()) {
	transport := newTransport()
	defer transport.CloseIdleConnections()
	if u, err := url.Parse(gatewayURL); err == nil && connectTo != "" {
		byName, dial := net.JoinHostPort(u.Hostname(), port(u)), transport.DialContext
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Only the connection to the gateway is redirected. One to
			// a proxy named in the environment goes where it says.
			if addr == byName {
				addr = connectTo
			}
			return dial(ctx, network, addr)
		}
	}
	client := &http.Client{Timeout: interval, Transport: transport}
	var trips roundTrips
	beat := func() error {
		body, _ := json.Marshal(heartbeat{
			URL: self.URL, Slots: self.Slots, CacheTokens: self.CacheTokens, State: string(state()),
			Cloud: string(self.Cloud), DelayMS: float64(trips.shortest()) / float64(time.Millisecond),
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, gatewayURL+"/servers/"+url.PathEscape(string(self.ID)), bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		sent := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			why, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("the gateway answered %s: %s", resp.Status, bytes.TrimSpace(why))
		}
		trips.add(time.Since(sent))
		if taken != nil {
			taken()
		}
		return nil
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	refused := false
	for {
		// Only a change is logged, or a gateway that is down for an hour
		// would fill the log with one line a second.
		if err := beat(); (err != nil) != refused && ctx.Err() == nil {
			refused = err != nil
			if refused {
				log.Warn("heartbeat to the gateway failed; trying again", "gateway", gatewayURL, "address", connectTo, "error", err)
			} else {
				log.Info("the gateway has this model server on its list", "gateway", gatewayURL, "address", connectTo, "server", self.ID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// roundTrips keeps how long the last few heartbeats took.
type roundTrips struct {
	last [8]time.Duration
	n    int // how many have been added in all
}

func (r *roundTrips) add(d time.Duration) {
	r.last[r.n%len(r.last)] = d
	r.n++
}

// shortest is the quickest of the round trips kept, or 0 before the first.
// The first heartbeat also opens the connection, which takes one more trip
// across the network, and it drops out of the count once quicker ones
// have followed.
func (r *roundTrips) shortest() time.Duration {
	if r.n == 0 {
		return 0
	}
	return slices.Min(r.last[:min(r.n, len(r.last))])
}
