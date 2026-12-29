package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
)

// Options are the numbers the loop needs beyond the decision's own.
type Options struct {
	// ActiveFor is how long a quiet agent still counts as active.
	ActiveFor time.Duration
	// Startup is how long a server is taken to need to start, until some
	// starts have been timed.
	Startup time.Duration
	// StartTimeout is how long a server may stay starting before it is
	// stopped as failed. It must be well over Startup.
	StartTimeout time.Duration
	// Service is how long a request is taken to hold its slot. Only the
	// what-if rule reads it.
	Service time.Duration
	// EmptyFor is how long a draining server must have shown nothing
	// running, at every gateway, before it is stopped. One reading is
	// not enough: a request handed to the server just before the drain
	// is counted as running only once its try starts.
	EmptyFor time.Duration
	// LostAfter is how long a server that was serving may go unlisted by
	// every gateway, while every gateway answers, before it is stopped as
	// lost. It should be several times the gateways' own limit on missed
	// heartbeats: a gateway that was just started lists no server for a
	// moment. Zero, or a time longer than the limit on a start, means the
	// limit on a start is used.
	LostAfter time.Duration
	// Retry is how long a cloud is left alone after it failed to give a
	// server: the first time, and twice as long after each failure that
	// follows (autoscale.Closures). Zero tries again at the next look.
	Retry time.Duration
	// BillFile is where the money spent is written at every look, so that
	// the spending cap holds across a restart of the autoscaler and across
	// a handover between two of them. Two autoscalers must be given the
	// same file. With no file the bill is kept in memory, and is lost with
	// the process.
	BillFile string
}

// Check reports the first thing wrong with the options.
func (o Options) Check() error {
	switch {
	case o.ActiveFor <= 0:
		return errors.New("the time a quiet agent counts for must be above zero")
	case o.Startup <= 0:
		return errors.New("the expected startup time must be above zero")
	case o.StartTimeout <= o.Startup:
		return errors.New("the limit on a start must be longer than the expected startup time")
	case o.EmptyFor < 0:
		return errors.New("the time a draining server must be seen empty cannot be below zero")
	case o.LostAfter < 0 || o.Retry < 0:
		return errors.New("the time before a lost server is stopped, and the time a failed cloud is left alone, cannot be below zero")
	}
	return nil
}

// Controller makes one look at a time. It is used from one goroutine, and
// Status may be read from any.
type Controller struct {
	cfg      autoscale.Config
	rule     autoscale.Rule
	opt      Options
	pool     *pool.Local
	gateways []Gateway
	lease    *leader.Lease // nil for an autoscaler that is the only one
	client   *http.Client
	log      *slog.Logger

	tracker autoscale.Tracker
	known   map[autoscale.ConversationID]sighting
	mem     autoscale.Memory
	// What is remembered about each server between looks. A look that
	// could not see every gateway learns nothing about what a running
	// server is doing, so it changes none of this except to note a
	// process the pool says has gone or has appeared. All of it is
	// dropped while another autoscaler is in charge: what this one last
	// saw is then out of date, and acting on it could stop a healthy
	// server.
	since   map[core.ServerID]stamp     // the state it was last seen in
	watch   map[core.ServerID]stamp     // see watched
	started map[core.ServerID]time.Time // when this autoscaler started it, until it is seen ready
	served  map[core.ServerID]bool      // seen serving since it was last stopped
	// closed are the clouds that failed to give a server lately.
	closed autoscale.Closures
	// startups are how long the last starts took in each cloud, from the
	// step that started the server to the look that first saw it ready.
	startups map[core.CloudName][]time.Duration
	// bill is the money spent, when there is no file to keep it in.
	bill bill

	mu     sync.Mutex
	status Status
	// looks counts the looks made since this program started, by the
	// reason each one's decision gave. A reason such as "grow" holds for
	// one look, a second, which whoever reads the status every few
	// seconds would mostly miss. A count misses none.
	looks map[string]int
}

// stamp is the state a server was last seen in, and since when.
type stamp struct {
	state autoscale.State
	at    time.Time
}

// New returns a controller. lease may be nil, and then this autoscaler
// always acts.
func New(cfg autoscale.Config, rule autoscale.Rule, opt Options, p *pool.Local, gateways []Gateway, lease *leader.Lease, log *slog.Logger) (*Controller, error) {
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	if err := opt.Check(); err != nil {
		return nil, err
	}
	if len(gateways) == 0 {
		return nil, errors.New("an autoscaler needs at least one gateway to read")
	}
	return &Controller{
		cfg: cfg, rule: rule, opt: opt, pool: p, gateways: gateways, lease: lease, log: log,
		client:  &http.Client{Timeout: 3 * time.Second},
		known:   map[autoscale.ConversationID]sighting{},
		since:   map[core.ServerID]stamp{},
		watch:   map[core.ServerID]stamp{},
		started: map[core.ServerID]time.Time{},
		served:  map[core.ServerID]bool{},

		startups: map[core.CloudName][]time.Duration{},
	}, nil
}

// Status is the last look, for the operator.
type Status struct {
	At time.Time `json:"at"`
	// Acting is false while another autoscaler holds the claim, or while
	// Redis cannot say who does. Then nothing below is filled in.
	Acting bool `json:"acting"`
	// Stale means a gateway did not answer, so nothing was changed.
	Stale   bool    `json:"stale"`
	Want    int     `json:"want"`
	Need    int     `json:"need"`
	Reason  string  `json:"reason"`
	Note    string  `json:"note"`
	Waiting int     `json:"waiting"`
	Agents  int     `json:"agents"`
	Spent   float64 `json:"spent_dollars"`
	// SpentByCloud is the same money by the cloud it was spent in. A
	// bill that was begun before the clouds were told apart has money in
	// Spent that is in none of these.
	SpentByCloud map[core.CloudName]float64 `json:"spent_by_cloud_dollars,omitempty"`
	// StartupSeconds is how long a server is taken to need to start: the
	// average of the last starts that were timed, or the configured guess.
	StartupSeconds float64        `json:"startup_seconds"`
	Servers        []ServerStatus `json:"servers"`
	// Closed are the clouds left alone for now because they failed to
	// give a server, and for how much longer.
	Closed []ClosedCloud `json:"closed_clouds,omitempty"`
	// Steps are what this look asked for. A step that failed is asked
	// for again at the next look.
	Steps []StepStatus `json:"steps"`
	// Problem is why the look could not be made, when it could not.
	Problem string `json:"problem,omitempty"`
}

// ServerStatus is one server at the last look.
type ServerStatus struct {
	ID           core.ServerID  `json:"id"`
	Cloud        core.CloudName `json:"cloud,omitempty"`
	State        string         `json:"state"`
	SinceSeconds float64        `json:"since_seconds"`
	Busy         int            `json:"busy"`
}

// ClosedCloud is one cloud that is not started in for now.
type ClosedCloud struct {
	Cloud          core.CloudName `json:"cloud"`
	RetryInSeconds float64        `json:"retry_in_seconds"`
}

// StepStatus is one step and how it went.
type StepStatus struct {
	Step   string        `json:"step"`
	Server core.ServerID `json:"server"`
	Error  string        `json:"error,omitempty"`
	// skipped says the step was not taken at all: the look had run out of
	// time, or the claim to act had. Error then says which.
	skipped bool
}

// Status returns the last look.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Step makes one look and acts on it. now is the time of the look. It is
// passed in so that a test can let a quiet period go by without waiting
// for it.
func (c *Controller) Step(ctx context.Context, now time.Time) Status {
	st := c.step(ctx, now)
	st.At = now
	c.mu.Lock()
	c.status = st
	if st.Reason != "" {
		if c.looks == nil {
			c.looks = map[string]int{}
		}
		c.looks[st.Reason]++
	}
	c.mu.Unlock()
	return st
}

func (c *Controller) step(ctx context.Context, now time.Time) Status {
	// until is the moment this autoscaler's claim runs out. No step is
	// taken after it, because by then another may have taken over.
	var until time.Time
	if c.lease != nil {
		var err error
		if until, err = c.lease.Hold(ctx); err != nil || until.IsZero() {
			// Standing by. What was remembered about the load and
			// about each server is dropped, so that an autoscaler that
			// takes over later starts as a new one does: it removes
			// nothing until it has watched a whole quiet period itself,
			// and it stops no server on what it saw before the other
			// one was in charge.
			c.mem, c.bill.At = autoscale.Memory{}, time.Time{}
			clear(c.since)
			clear(c.watch)
			clear(c.started)
			clear(c.served)
			c.closed.Forget()
			if err != nil {
				return Status{Problem: err.Error()}
			}
			return Status{}
		}
	}
	st := Status{Acting: true}

	machines, err := c.pool.List()
	if err != nil {
		// Without the pool nobody knows which servers exist, and a
		// decision made from none would start them all again.
		st.Problem = err.Error()
		return st
	}
	var views []View
	for _, g := range c.gateways {
		v, err := g.look(ctx, c.client)
		if err != nil {
			// One gateway that does not answer is enough to change
			// nothing. It may be the one that has all the requests.
			st.Stale, st.Problem = true, err.Error()
			break
		}
		views = append(views, v)
	}
	if st.Stale {
		// A start cannot be timed across a look that could not see.
		clear(c.started)
	}

	servers := combine(machines, views)
	obs := autoscale.Observation{At: now, Stale: st.Stale, Service: c.opt.Service}
	// settling holds the draining servers that may not be stopped yet.
	settling := map[core.ServerID]bool{}
	for i := range servers {
		s := &servers[i]
		old, known := c.since[s.ID]
		if st.Stale && s.State != autoscale.Stopped && known && old.state != autoscale.Stopped {
			// The pool says the server runs, and no gateway could say
			// what it is doing. It is taken to be doing what it was last
			// seen doing. Calling it "starting" would count the outage
			// against the limit on a start.
			s.State = old.state
		}
		if known && old.state == autoscale.Starting && s.State == autoscale.Stopped {
			// The server was running at the last look, no gateway
			// listed it, and now it is gone without this autoscaler
			// having stopped it. It never got in touch with a gateway
			// or it lost touch, and then its machine went away or it
			// turned itself off (fakeserver -stop-after-silence). That
			// is a start that failed, and its cloud is left alone for a
			// while like after any other. Without this, a cloud that is
			// cut off from the gateways and whose servers turn
			// themselves off would be given every replacement for ever.
			//
			// A server that was serving when it died is another matter.
			// That says nothing against its cloud, and it is started
			// again at once.
			c.log.Warn("a model server that no gateway listed has gone away; that counts against its cloud as a start that failed", "server", s.ID, "cloud", s.Cloud)
			c.failed(s.Cloud, now)
		}
		if !known || old.state != s.State {
			old = stamp{s.State, now}
			c.since[s.ID] = old
		}
		s.Since = old.at
		if at, ok := c.started[s.ID]; ok && s.State != autoscale.Starting {
			if s.State == autoscale.Ready {
				c.startups[s.Cloud] = append(c.startups[s.Cloud], now.Sub(at))
				// The cloud gave a server that works.
				c.closed.Worked(s.Cloud)
			}
			delete(c.started, s.ID)
		}
		switch s.State {
		case autoscale.Ready, autoscale.Draining:
			c.served[s.ID] = true
		case autoscale.Stopped:
			delete(c.served, s.ID)
		case autoscale.Starting:
		}

		seen, watching := c.watched(*s, st.Stale, now)
		// A server that has been starting for far too long is not going
		// to make it. It is stopped, and its cloud is left alone for a
		// while, so that the next start is tried in another.
		//
		// A server that was serving and that no gateway lists any more
		// looks the same from here: its process runs and nobody hears it.
		// It is running, paid for and of no use, and the likeliest reason
		// is that its cloud is cut off from the gateways. Its requests
		// have already moved to other servers, because the gateways
		// dropped it. It is given a shorter time than a start, since there
		// is no model left to wait for, and then it is stopped and
		// replaced like the first kind. Stopping goes through the pool,
		// which on a real cloud is that cloud's own API and does not need
		// the link the server was cut off from.
		limit, what := c.opt.StartTimeout, "stop a server that did not start"
		// Shorter, never longer: where a start is given less time than
		// that, the lost server gets no more than a start does.
		if c.served[s.ID] && c.opt.LostAfter > 0 && c.opt.LostAfter < c.opt.StartTimeout {
			limit, what = c.opt.LostAfter, "stop a server no gateway hears"
		}
		if s.State == autoscale.Starting && watching && now.Sub(seen) > limit {
			c.log.Warn("no gateway has listed the model server as ready for too long; stopping it", "server", s.ID, "seconds", now.Sub(seen).Seconds())
			step := c.do(ctx, until, what, s.ID, func() error { return c.pool.Stop(s.ID) })
			st.Steps = append(st.Steps, step)
			c.failed(s.Cloud, now)
			if step.Error == "" {
				// Only a server that did stop counts as stopped. One
				// that would not is asked again at the next look, and
				// until then no other is started in its place, so that
				// no more servers run than the limit allows.
				s.State, s.Since = autoscale.Stopped, now
				c.since[s.ID] = stamp{autoscale.Stopped, now}
				delete(c.watch, s.ID)
				delete(c.started, s.ID)
				delete(c.served, s.ID)
			}
		}
		// A draining server is not stopped at the first look that shows
		// nothing running on it. It has to show that for EmptyFor, with
		// every gateway answering, or to reach the deadline for a drain.
		// Stopping it too soon would lose no reply, because another
		// server carries a cut reply on, but it would throw away the
		// work done so far.
		if s.State == autoscale.Draining && now.Sub(s.Since) < c.cfg.DrainDeadline && (!watching || now.Sub(seen) < c.opt.EmptyFor) {
			settling[s.ID] = true
		}
		obs.Servers = append(obs.Servers, s.Server)
	}
	for i := range obs.Servers {
		obs.Servers[i].Closed = c.closed.Closed(obs.Servers[i].Cloud, now)
		obs.Servers[i].Tried = c.closed.Tried(obs.Servers[i].Cloud)
	}
	spent, err := c.charge(obs.Servers, now)
	if err != nil {
		// The spending cap is a promise about money. With no bill to
		// read there is no telling whether it has been reached, so no
		// step is taken until someone has looked at the file.
		st.Problem = err.Error()
		return st
	}
	obs.Spent = spent
	// The rule looks one start ahead, so it is told how long the next
	// start is expected to take: that of the cloud it would go to.
	next, _ := autoscale.Next(c.cfg, obs.Servers)
	obs.Startup = c.startup(next.Cloud)
	if !st.Stale {
		track(&c.tracker, c.known, views, now)
		obs.Agents = c.tracker.Agents(now, c.opt.ActiveFor)
		obs.Waiting, obs.LongestWait = line(views)
	}

	var decision autoscale.Decision
	decision, c.mem = autoscale.Decide(c.cfg, c.rule, obs, c.mem)
	var actions []autoscale.Action
	switch {
	case !st.Stale:
		for _, a := range autoscale.Reconcile(c.cfg, obs.Servers, decision, now) {
			if a.Step != autoscale.Stop || !settling[a.Server] {
				actions = append(actions, a)
			}
		}
	case decision.Reason == autoscale.CapReached:
		// The one thing done without seeing the gateways. The cap is a
		// promise about money, and a gateway that stays silent must not
		// keep servers on past it. They cannot be drained and watched,
		// so they are stopped outright.
		for _, s := range obs.Servers {
			if s.State != autoscale.Stopped {
				actions = append(actions, autoscale.Action{Step: autoscale.Stop, Server: s.ID})
			}
		}
	}
	where := urls(servers)
	cloud := map[core.ServerID]core.CloudName{}
	for _, s := range obs.Servers {
		cloud[s.ID] = s.Cloud
	}
	for _, a := range actions {
		step := c.do(ctx, until, a.Step.String(), a.Server, func() error { return c.act(ctx, a, where[a.Server]) })
		switch {
		case a.Step == autoscale.Stop && step.Error == "":
			// Stopped here, so the next look does not take it for a
			// server that went away by itself.
			c.since[a.Server] = stamp{autoscale.Stopped, now}
		case a.Step != autoscale.Start:
		case step.Error == "":
			c.started[a.Server] = now
		case step.skipped:
			// The cloud was never asked: an earlier step of this look,
			// such as stopping a server that hangs, used up its time.
			// That says nothing against the cloud, and the next look
			// asks it.
		default:
			// The cloud would not give a server, which is how a cloud
			// that is out of GPUs answers. The next look starts one in
			// another cloud if the load still needs it.
			c.failed(cloud[a.Server], now)
		}
		st.Steps = append(st.Steps, step)
	}

	st.Want, st.Need, st.Reason, st.Note = decision.Want.Int(), decision.Need, decision.Reason.String(), decision.Note
	st.Waiting, st.Agents, st.Spent = obs.Waiting, len(obs.Agents), float64(spent)
	for cloud, dollars := range c.bill.Clouds {
		if st.SpentByCloud == nil {
			st.SpentByCloud = map[core.CloudName]float64{}
		}
		st.SpentByCloud[cloud] = float64(dollars)
	}
	st.StartupSeconds = obs.Startup.Seconds()
	listed := map[core.CloudName]bool{}
	for _, s := range obs.Servers {
		st.Servers = append(st.Servers, ServerStatus{ID: s.ID, Cloud: s.Cloud, State: s.State.String(), SinceSeconds: now.Sub(s.Since).Seconds(), Busy: s.Busy})
		if !listed[s.Cloud] && c.closed.Closed(s.Cloud, now) {
			st.Closed = append(st.Closed, ClosedCloud{Cloud: s.Cloud, RetryInSeconds: c.closed.Until(s.Cloud).Sub(now).Seconds()})
		}
		listed[s.Cloud] = true
	}
	return st
}

// watched reports since when the server has been seen, at every look, in a
// condition that ends with it being stopped if it lasts: not yet serving,
// or draining with nothing running. One such reading proves little. A
// server no gateway lists may only not have been heard yet by a gateway
// that was itself just started, and a draining server that shows nothing
// running may have a request on its way. So the reading has to last, and a
// look that could not see every gateway ends the watch: it starts again at
// the next look that can.
func (c *Controller) watched(s seen, stale bool, now time.Time) (since time.Time, ok bool) {
	lasting := s.State == autoscale.Starting || (s.State == autoscale.Draining && s.Busy == 0)
	if stale || !lasting {
		delete(c.watch, s.ID)
		return time.Time{}, false
	}
	w, ok := c.watch[s.ID]
	if !ok || w.state != s.State {
		w = stamp{s.State, now}
		c.watch[s.ID] = w
	}
	return w.at, true
}

// failed notes that a cloud did not give a working server: it refused the
// start, its server never came up, or its server was lost. The cloud is
// left alone for a while, so that the next server starts in another one.
//
// With one cloud there is no other, and leaving it alone only makes the
// agents wait: a minute by default, in which nobody is served, for one
// server that hung. So nothing is noted, and the server is tried again at
// the next look, as it was before there were clouds.
func (c *Controller) failed(cloud core.CloudName, now time.Time) {
	if len(c.cfg.Clouds) > 1 {
		c.closed.Failed(cloud, now, c.opt.Retry)
	}
}

// do takes one step, unless the claim to act has run out, and reports how
// it went.
func (c *Controller) do(ctx context.Context, until time.Time, what string, server core.ServerID, step func() error) StepStatus {
	out := StepStatus{Step: what, Server: server}
	err := ctx.Err()
	if err == nil && c.lease != nil && !time.Now().Before(until) {
		err = errors.New("the claim to act ran out before this step")
	}
	out.skipped = err != nil
	if err == nil {
		err = step()
	}
	if err != nil {
		out.Error = err.Error()
		c.log.Warn("scaling step failed; it will be asked for again", "step", what, "server", server, "error", err)
	} else {
		c.log.Info("scaling step", "step", what, "server", server)
	}
	return out
}

// act carries out one of the decision's steps on one server.
func (c *Controller) act(ctx context.Context, a autoscale.Action, url string) error {
	switch a.Step {
	case autoscale.Start:
		return c.pool.Start(a.Server)
	case autoscale.Stop:
		return c.pool.Stop(a.Server)
	case autoscale.Drain, autoscale.Resume:
		if url == "" {
			return fmt.Errorf("no gateway lists %s, so its address is not known", a.Server)
		}
		return drain(ctx, c.client, url, a.Step == autoscale.Drain)
	}
	return fmt.Errorf("unknown step %v", a.Step)
}

// bill is the money spent so far, and the moment it was counted up to.
type bill struct {
	Spent autoscale.Dollars `json:"spent_dollars"`
	At    time.Time         `json:"counted_until"`
	// Clouds is the same money by the cloud it was spent in, so that a
	// dashboard can show what each cloud costs. The spending cap is held
	// against Spent. A bill written before this was added has no Clouds,
	// and what it had spent by then stays in Spent alone.
	Clouds map[core.CloudName]autoscale.Dollars `json:"spent_by_cloud,omitempty"`
}

// charge adds what the servers have cost since the bill was last counted,
// and returns the total. A server is paid for from the moment it is asked
// for until it is stopped, at the price of its cloud.
//
// With a bill file, the file is the bill and nothing is carried in memory:
// it is read, added to and written back at every look. So an autoscaler
// that was started again, or one that takes over from another, carries on
// from what was already spent. The time nobody was looking is charged too,
// for the servers that are on now, because a server found running after an
// hour's absence has been running for that hour.
//
// A file that cannot be written is reported and costs nothing: the next
// look reads the old file and counts from the old moment again.
func (c *Controller) charge(servers []autoscale.Server, now time.Time) (autoscale.Dollars, error) {
	b := c.bill
	if c.opt.BillFile != "" {
		text, err := os.ReadFile(c.opt.BillFile)
		switch {
		case errors.Is(err, os.ErrNotExist):
			b = bill{}
		case err != nil:
			return 0, fmt.Errorf("the bill cannot be read: %w", err)
		default:
			if err := json.Unmarshal(text, &b); err != nil || b.Spent < 0 {
				return 0, fmt.Errorf("the bill in %s cannot be understood; put it right, or remove it to start from nothing (%v)", c.opt.BillFile, err)
			}
		}
	}
	if !b.At.IsZero() && now.After(b.At) {
		hours := now.Sub(b.At).Hours()
		for _, s := range servers {
			if s.State.Billed() {
				cost := c.cfg.Price(s.Cloud) * autoscale.Dollars(hours)
				b.Spent += cost
				if b.Clouds == nil {
					b.Clouds = map[core.CloudName]autoscale.Dollars{}
				}
				b.Clouds[s.Cloud] += cost
			}
		}
	}
	if b.At.IsZero() || now.After(b.At) {
		b.At = now
	}
	c.bill = b
	if c.opt.BillFile != "" {
		// Written whole under another name and then renamed, so that a
		// crash in the middle leaves the old bill and not half of one.
		text, _ := json.Marshal(b)
		err := os.WriteFile(c.opt.BillFile+".new", text, 0o644)
		if err == nil {
			err = os.Rename(c.opt.BillFile+".new", c.opt.BillFile)
		}
		if err != nil {
			c.log.Warn("the bill could not be written; the next look counts from the last one that was", "error", err)
		}
	}
	return b.Spent, nil
}

// startup is how long a server in that cloud takes to start: the average of
// the last few starts that were timed there, or the configured guess before
// any was.
func (c *Controller) startup(cloud core.CloudName) time.Duration {
	const last = 5
	timed := c.startups[cloud]
	if n := len(timed); n > last {
		timed = timed[n-last:]
		c.startups[cloud] = timed
	}
	if len(timed) == 0 {
		if guess := c.cfg.Clouds[cloud].Startup; guess > 0 {
			return guess
		}
		return c.opt.Startup
	}
	var sum time.Duration
	for _, d := range timed {
		sum += d
	}
	return sum / time.Duration(len(timed))
}
