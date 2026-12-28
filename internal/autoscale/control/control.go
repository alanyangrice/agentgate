package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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

	tracker  autoscale.Tracker
	known    map[autoscale.ConversationID]sighting
	mem      autoscale.Memory
	since    map[core.ServerID]stamp
	idle     map[core.ServerID]time.Time // since when a draining server has shown nothing running
	startups []time.Duration
	spent    autoscale.Dollars
	billed   time.Time // when the bill was last added to

	mu     sync.Mutex
	status Status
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
		client: &http.Client{Timeout: 3 * time.Second},
		known:  map[autoscale.ConversationID]sighting{},
		since:  map[core.ServerID]stamp{},
		idle:   map[core.ServerID]time.Time{},
	}, nil
}

// Status is the last look, for the operator.
type Status struct {
	At time.Time `json:"at"`
	// Acting is false while another autoscaler holds the claim, or while
	// Redis cannot say who does. Then nothing below is filled in.
	Acting bool `json:"acting"`
	// Stale means a gateway did not answer, so nothing was changed.
	Stale   bool           `json:"stale"`
	Want    int            `json:"want"`
	Need    int            `json:"need"`
	Reason  string         `json:"reason"`
	Note    string         `json:"note"`
	Waiting int            `json:"waiting"`
	Agents  int            `json:"agents"`
	Spent   float64        `json:"spent_dollars"`
	Servers []ServerStatus `json:"servers"`
	// Steps are what this look asked for. A step that failed is asked
	// for again at the next look.
	Steps []StepStatus `json:"steps"`
	// Problem is why the look could not be made, when it could not.
	Problem string `json:"problem,omitempty"`
}

// ServerStatus is one server at the last look.
type ServerStatus struct {
	ID           core.ServerID `json:"id"`
	State        string        `json:"state"`
	SinceSeconds float64       `json:"since_seconds"`
	Busy         int           `json:"busy"`
}

// StepStatus is one step and how it went.
type StepStatus struct {
	Step   string        `json:"step"`
	Server core.ServerID `json:"server"`
	Error  string        `json:"error,omitempty"`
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
			// Standing by. What was remembered about the load is
			// dropped, so that an autoscaler that takes over later
			// starts as a new one does: it removes nothing until it
			// has watched a whole quiet period itself.
			c.mem, c.billed = autoscale.Memory{}, time.Time{}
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

	servers := combine(machines, views)
	obs := autoscale.Observation{At: now, Stale: st.Stale, Service: c.opt.Service}
	// settling holds the draining servers that may not be stopped yet.
	settling := map[core.ServerID]bool{}
	for i := range servers {
		s := &servers[i]
		old, ok := c.since[s.ID]
		if !ok || old.state != s.State {
			if ok && old.state == autoscale.Starting && s.State == autoscale.Ready {
				c.startups = append(c.startups, now.Sub(old.at))
			}
			old = stamp{s.State, now}
			c.since[s.ID] = old
		}
		s.Since = old.at
		// A server that has been starting for far too long is not
		// going to make it. It is stopped, and the next look starts one
		// again if the load still needs it.
		if !st.Stale && s.State == autoscale.Starting && now.Sub(s.Since) > c.opt.StartTimeout {
			c.log.Warn("model server did not start in time; stopping it", "server", s.ID, "seconds", now.Sub(s.Since).Seconds())
			st.Steps = append(st.Steps, c.do(ctx, until, "stop a server that did not start", s.ID, func() error { return c.pool.Stop(s.ID) }))
			s.State, s.Since = autoscale.Stopped, now
			c.since[s.ID] = stamp{autoscale.Stopped, now}
		}
		// A draining server is not stopped at the first look that shows
		// nothing running on it. It has to show that for EmptyFor, with
		// every gateway answering, or to reach the deadline for a drain.
		// Stopping it too soon would lose no reply, because another
		// server carries a cut reply on, but it would throw away the
		// work done so far.
		if s.State != autoscale.Draining || s.Busy > 0 || st.Stale {
			delete(c.idle, s.ID)
		} else if _, ok := c.idle[s.ID]; !ok {
			c.idle[s.ID] = now
		}
		if first, ok := c.idle[s.ID]; s.State == autoscale.Draining && now.Sub(s.Since) < c.cfg.DrainDeadline && (!ok || now.Sub(first) < c.opt.EmptyFor) {
			settling[s.ID] = true
		}
		obs.Servers = append(obs.Servers, s.Server)
	}
	c.bill(obs.Servers, now)
	obs.Spent = c.spent
	obs.Startup = c.startup()
	if !st.Stale {
		track(&c.tracker, c.known, views, now)
		obs.Agents = c.tracker.Agents(now, c.opt.ActiveFor)
		obs.Waiting, obs.LongestWait = line(views)
	}

	var decision autoscale.Decision
	decision, c.mem = autoscale.Decide(c.cfg, c.rule, obs, c.mem)
	where := urls(servers)
	for _, a := range autoscale.Reconcile(c.cfg, obs.Servers, decision.Want, now) {
		if a.Step == autoscale.Stop && settling[a.Server] {
			continue
		}
		st.Steps = append(st.Steps, c.do(ctx, until, a.Step.String(), a.Server, func() error { return c.act(ctx, a, where[a.Server]) }))
	}

	st.Want, st.Need, st.Reason, st.Note = decision.Want.Int(), decision.Need, decision.Reason.String(), decision.Note
	st.Waiting, st.Agents, st.Spent = obs.Waiting, len(obs.Agents), float64(c.spent)
	for _, s := range obs.Servers {
		st.Servers = append(st.Servers, ServerStatus{ID: s.ID, State: s.State.String(), SinceSeconds: now.Sub(s.Since).Seconds(), Busy: s.Busy})
	}
	return st
}

// do takes one step, unless the claim to act has run out, and reports how
// it went.
func (c *Controller) do(ctx context.Context, until time.Time, what string, server core.ServerID, step func() error) StepStatus {
	out := StepStatus{Step: what, Server: server}
	err := ctx.Err()
	if err == nil && c.lease != nil && !time.Now().Before(until) {
		err = errors.New("the claim to act ran out before this step")
	}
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

// bill adds what the servers have cost since the last look. A server is
// paid for from the moment it is asked for until it is stopped.
func (c *Controller) bill(servers []autoscale.Server, now time.Time) {
	if !c.billed.IsZero() && now.After(c.billed) {
		on := 0
		for _, s := range servers {
			if s.State.Billed() {
				on++
			}
		}
		c.spent += c.cfg.PricePerHour * autoscale.Dollars(float64(on)*now.Sub(c.billed).Hours())
	}
	c.billed = now
}

// startup is how long a server takes to start: the average of the last
// few starts that were timed, or the configured guess before any was.
func (c *Controller) startup() time.Duration {
	const last = 5
	if n := len(c.startups); n > last {
		c.startups = c.startups[n-last:]
	}
	if len(c.startups) == 0 {
		return c.opt.Startup
	}
	var sum time.Duration
	for _, d := range c.startups {
		sum += d
	}
	return sum / time.Duration(len(c.startups))
}
