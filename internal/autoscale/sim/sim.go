// Package sim plays hours of agent load against a scaling rule in seconds,
// with a clock it moves itself.
//
// It exists to choose between rules. The real programs take three minutes
// to show what one server start costs, and a comparison needs hundreds of
// them, so the gateway, the model servers and the agents are modelled here
// in a few hundred lines. The scaling decision is not modelled: it is the
// real code in package autoscale, called every few seconds as the
// autoscaler program will call it.
//
// What the model keeps from the real system:
//
//   - A server runs a fixed number of requests at once and holds a fixed
//     number of tokens. A request waits in line until one server has both.
//   - A server reads a prompt at one speed and writes a reply at another.
//     It skips the part of a prompt it still holds from the conversation's
//     last turn. It holds conversations until its memory is full, and then
//     lets go of the one used longest ago.
//   - A request goes to the server that would start its reply soonest, and
//     waits a while for the server that holds its conversation before it
//     moves to another (docs/design.md, note 16).
//   - A person's request goes ahead of a swarm's, and one slot is kept for
//     a person.
//   - A server takes time to start and is billed from the moment it is
//     asked for. A draining server gets nothing new.
//
// What it leaves out: fair turns between sources, a server pausing a
// request when replies outgrow its memory, retries, and requests slowing
// each other down on one GPU. None of the numbers has been measured on a
// real GPU yet. docs/autoscaling.md says how the model is to be checked
// against the real programs before its results are relied on.
package sim

import (
	"cmp"
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Model is the system being simulated.
type Model struct {
	// Shape is the size of one model server.
	Shape autoscale.Shape
	// ReadSpeed and WriteSpeed are tokens a second, for a prompt and for
	// a reply.
	ReadSpeed, WriteSpeed float64
	// Startup is how long a server takes from "start" to its first
	// request.
	Startup time.Duration
	// PricePerHour is what one running server costs.
	PricePerHour autoscale.Dollars
	// Headroom is the share of a server's memory that requests may not
	// reserve, and ReplyReserve is what a request reserves for its reply.
	// Both are the gateway's admission rule.
	Headroom     float64
	ReplyReserve autoscale.Tokens
	// Shared is the instructions every agent's prompt starts with. A
	// server that has served anyone has read them.
	Shared autoscale.Tokens
	// MoveMargin is the gateway's routing margin: a request waits for
	// the server that holds its conversation for up to this many times
	// the extra reading another server would cost.
	MoveMargin float64
	// Interval is how often the autoscaler looks.
	Interval time.Duration
	// ActiveFor is how long an agent may be quiet and still count.
	ActiveFor time.Duration
}

// Default is one g7e.2xlarge running vLLM, as far as it is known without
// one. Every number is an estimate until phase 2 measures it.
func Default() Model {
	return Model{
		Shape:        autoscale.Shape{Slots: 16, Cache: 2_000_000},
		ReadSpeed:    7_000,
		WriteSpeed:   50,
		Startup:      3 * time.Minute,
		PricePerHour: 3.36,
		Headroom:     0.10,
		ReplyReserve: 1024,
		Shared:       10_000,
		MoveMargin:   3,
		Interval:     5 * time.Second,
		ActiveFor:    10 * time.Minute,
	}
}

// Config is the autoscaler's config for this model. The quiet period is
// the one the comparison settled on (docs/autoscaling.md).
func (m Model) Config(setting autoscale.Setting) autoscale.Config {
	limits, err := autoscale.NewLimits(0, autoscale.HardMax)
	if err != nil {
		panic(err)
	}
	return autoscale.Config{
		Limits:        limits,
		Setting:       setting,
		Shape:         m.Shape,
		Quiet:         5 * time.Minute,
		DrainDeadline: 5 * time.Minute,
		PricePerHour:  m.PricePerHour,
		ReadSpeed:     m.ReadSpeed,
	}
}

// Agent is one agent's script. The sizes and pauses of its turns are drawn
// from the ranges with its own seed, so a run can be repeated exactly.
type Agent struct {
	Name string
	// Person marks an interactive source. Everything else is the swarm.
	Person bool
	// Start is when it sends its first request, counted from the start
	// of the load, and Turns is how many requests it sends in all. The
	// work is fixed and the time it takes is not, so a rule that makes
	// agents wait pays for the longer run.
	Start time.Duration
	Turns int
	// Off are stretches in which it sends nothing new.
	Off [][2]time.Duration
	// First is the size of its first prompt, and Limit is where its
	// conversation stops growing.
	First, Limit autoscale.Tokens
	// Add is what each later turn adds to the prompt, such as a tool's
	// output. Reply is the size of a reply. Pause is the time between a
	// reply and the next request, while the agent runs its tools.
	Add, Reply [2]autoscale.Tokens
	Pause      [2]time.Duration
	Seed       int64
}

// Load is a set of agents and how long to watch them.
type Load struct {
	Name   string
	Agents []Agent
	Length time.Duration
}

// Result is what a rule cost and how long it made requests wait.
type Result struct {
	// Dollars is the bill, and ServerHours what it was for.
	Dollars     float64
	ServerHours float64
	// Requests is how many replies finished, and Unfinished is how many
	// of the load's requests had not when the time ran out. Done is when
	// the last reply ended.
	Requests, Unfinished int
	Done                 time.Duration
	// Person and Swarm are the times for each kind of source.
	Person, Swarm Times
	// Reread is how many tokens were read again because a conversation
	// was not on the server its request went to.
	Reread autoscale.Tokens
	// Starts and Stops count servers started and stopped. Cut counts
	// replies ended by a server being stopped under them.
	Starts, Stops, Cut int
	// Events is every change of a server's state, in order.
	Events []Event
}

// Times is how long requests waited in line and how long they waited for
// the first token of a reply, in seconds.
type Times struct {
	N                          int
	WaitMean, WaitP95, WaitMax float64
	FirstMean, FirstP95        float64
	// Total is the mean time from sending a request to the end of its
	// reply.
	Total float64
}

// Event is one change of one server's state.
type Event struct {
	At     time.Duration
	Server core.ServerID
	State  autoscale.State
	Why    string
}

// epoch is the moment a run starts. Any fixed time would do.
var epoch = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

const step = time.Second

type server struct {
	id      core.ServerID
	state   autoscale.State
	since   time.Time
	readyAt time.Time
	busy    int
	held    autoscale.Tokens
	// cache is the conversations it holds, and cached their total.
	cache  map[string]*entry
	cached autoscale.Tokens
	// served means it has read the shared instructions.
	served bool
}

type entry struct {
	size  autoscale.Tokens
	used  time.Time
	inUse int // replies running on this conversation
}

type agent struct {
	Agent
	rng     *rand.Rand
	context autoscale.Tokens // size of the conversation so far
	next    time.Time        // when its next request is due
	sent    int              // requests sent so far
	waiting bool             // a request is in line or running
}

type request struct {
	agent            *agent
	prompt, reply    autoscale.Tokens
	before           autoscale.Tokens // size of the conversation before this turn
	arrived, started time.Time
	first, done      time.Time
	on               *server
}

type world struct {
	m       Model
	cfg     autoscale.Config
	now     time.Time
	servers []*server
	queue   []*request
	running []*request
	tracker autoscale.Tracker
	startup []time.Duration // measured starts
	service float64         // seconds a request holds a slot, a running average
	billed  time.Duration
	res     Result
	waits   [2][]float64
	firsts  [2][]float64
	totals  [2][]float64
}

// Run plays the load against the rule and reports what happened. A Fixed
// rule's servers are on before the load starts, as a fleet that never
// scales would be.
func Run(m Model, cfg autoscale.Config, rule autoscale.Rule, load Load) Result {
	if err := cfg.Check(); err != nil {
		panic(fmt.Sprintf("sim: %v", err))
	}
	w := &world{m: m, cfg: cfg, now: epoch}
	fixed, _ := rule.(autoscale.Fixed)
	for i := range cfg.Limits.Max() {
		s := &server{id: core.ServerID(fmt.Sprintf("gpu-%d", i+1)), since: epoch, cache: map[string]*entry{}}
		if i < int(fixed) {
			s.state = autoscale.Ready
		}
		w.servers = append(w.servers, s)
	}
	agents := make([]*agent, len(load.Agents))
	for i, a := range load.Agents {
		agents[i] = &agent{Agent: a, rng: rand.New(rand.NewSource(a.Seed)), next: epoch.Add(a.Start)}
	}

	var mem autoscale.Memory
	for end := epoch.Add(load.Length); w.now.Before(end); w.now = w.now.Add(step) {
		w.arrive(agents)
		w.finishStarts()
		w.finishReplies()
		w.admit()
		if w.now.Sub(epoch)%m.Interval == 0 {
			var d autoscale.Decision
			obs := w.observe()
			d, mem = autoscale.Decide(cfg, rule, obs, mem)
			for _, a := range autoscale.Reconcile(cfg, obs.Servers, d.Want, w.now) {
				w.apply(a, d.Note)
			}
		}
		for _, s := range w.servers {
			if s.state.Billed() {
				w.billed += step
			}
		}
	}

	for _, a := range agents {
		w.res.Unfinished += a.Turns - a.sent
	}
	w.res.Unfinished += len(w.queue) + len(w.running)
	w.res.ServerHours = w.billed.Hours()
	w.res.Dollars = w.billed.Hours() * float64(m.PricePerHour)
	w.res.Person = times(w.waits[0], w.firsts[0], w.totals[0])
	w.res.Swarm = times(w.waits[1], w.firsts[1], w.totals[1])
	return w.res
}

// arrive sends the next request of every agent whose pause is over.
func (w *world) arrive(agents []*agent) {
	for _, a := range agents {
		if a.waiting || a.sent == a.Turns || w.now.Before(a.next) {
			continue
		}
		off := false
		for _, o := range a.Off {
			off = off || (!w.now.Before(epoch.Add(o[0])) && w.now.Before(epoch.Add(o[1])))
		}
		if off {
			continue
		}
		r := &request{agent: a, before: a.context, arrived: w.now, reply: between(a.rng, a.Reply)}
		if a.context == 0 {
			r.prompt = a.First
		} else {
			r.prompt = a.context + between(a.rng, a.Add)
			if a.Limit > 0 {
				r.prompt = min(r.prompt, a.Limit)
			}
		}
		a.waiting = true
		a.sent++
		w.queue = append(w.queue, r)
		w.tracker.Saw(autoscale.ConversationID(a.Name), r.prompt, w.now)
	}
}

func between[T ~int | ~int64](rng *rand.Rand, r [2]T) T {
	if r[1] <= r[0] {
		return r[0]
	}
	return r[0] + T(rng.Int63n(int64(r[1]-r[0])+1))
}

func (w *world) finishStarts() {
	for _, s := range w.servers {
		if s.state == autoscale.Starting && !w.now.Before(s.readyAt) {
			w.startup = append(w.startup, w.now.Sub(s.since))
			w.move(s, autoscale.Ready, "started")
		}
	}
}

func (w *world) finishReplies() {
	still := w.running[:0]
	for _, r := range w.running {
		if w.now.Before(r.done) {
			still = append(still, r)
			continue
		}
		s, a := r.on, r.agent
		s.busy--
		s.held -= r.prompt + w.m.ReplyReserve
		e := s.cache[a.Name]
		e.inUse--
		s.cached += r.reply
		e.size += r.reply
		w.evict(s)

		a.context = r.prompt + r.reply
		if a.Limit > 0 {
			a.context = min(a.context, a.Limit)
		}
		a.waiting = false
		a.next = r.done.Add(between(a.rng, a.Pause))

		hold := r.done.Sub(r.started).Seconds()
		if w.service == 0 {
			w.service = hold
		}
		w.service += 0.2 * (hold - w.service)

		k := 1
		if a.Person {
			k = 0
		}
		w.waits[k] = append(w.waits[k], r.started.Sub(r.arrived).Seconds())
		w.firsts[k] = append(w.firsts[k], r.first.Sub(r.arrived).Seconds())
		w.totals[k] = append(w.totals[k], r.done.Sub(r.arrived).Seconds())
		w.res.Requests++
		w.res.Done = r.done.Sub(epoch)
	}
	w.running = still
}

// admit gives slots to the requests in line: people first, then in order
// of arrival. A swarm request that no server has room for holds back the
// swarm requests behind it, as the gateway's line does, so that a large
// request is not overtaken for ever by small ones.
func (w *world) admit() {
	slices.SortStableFunc(w.queue, func(a, b *request) int {
		if a.agent.Person != b.agent.Person {
			if a.agent.Person {
				return -1
			}
			return 1
		}
		return a.arrived.Compare(b.arrived)
	})
	left := w.queue[:0]
	blocked := false
	for _, r := range w.queue {
		if blocked && !r.agent.Person {
			left = append(left, r)
			continue
		}
		switch w.place(r) {
		case placed:
		case stuck:
			blocked = blocked || !r.agent.Person
			left = append(left, r)
		case choosing:
			left = append(left, r)
		}
	}
	w.queue = left
}

type verdict int

const (
	placed   verdict = iota
	stuck            // no server has room
	choosing         // a server has room, and it is waiting for a better one
)

func (w *world) place(r *request) verdict {
	free := 0
	for _, s := range w.servers {
		if s.state == autoscale.Ready {
			free += w.m.Shape.Slots - s.busy
		}
	}
	// Keep one slot for a person, as the gateway does.
	if !r.agent.Person && free-1 < 1 {
		return stuck
	}

	var best, home *server
	var bestRead, homeRead float64
	limit := autoscale.Tokens(float64(w.m.Shape.Cache) * (1 - w.m.Headroom))
	for _, s := range w.servers {
		if s.state != autoscale.Ready {
			continue
		}
		held := w.holds(s, r)
		read := float64(r.prompt-held) / w.m.ReadSpeed
		if e := s.cache[r.agent.Name]; e != nil && (home == nil || read < homeRead) {
			home, homeRead = s, read
		}
		room := s.busy < w.m.Shape.Slots && s.held+r.prompt+w.m.ReplyReserve <= limit
		if room && (best == nil || read < bestRead || (read == bestRead && s.busy < best.busy)) {
			best, bestRead = s, read
		}
	}
	if best == nil {
		return stuck
	}
	if home != nil && home != best {
		// Its own server is full. Moving costs the extra reading, so
		// wait a multiple of that for a slot there first.
		if extra := bestRead - homeRead; w.now.Sub(r.arrived).Seconds() < w.m.MoveMargin*extra {
			return choosing
		}
	}

	s := best
	held := w.holds(s, r)
	if r.before > held {
		w.res.Reread += r.before - held
	}
	r.on, r.started = s, w.now
	r.first = w.now.Add(time.Duration(bestRead * float64(time.Second)))
	r.done = r.first.Add(time.Duration(float64(r.reply) / w.m.WriteSpeed * float64(time.Second)))
	s.busy++
	s.held += r.prompt + w.m.ReplyReserve
	s.served = true
	e := s.cache[r.agent.Name]
	if e == nil {
		e = &entry{}
		s.cache[r.agent.Name] = e
	}
	s.cached += r.prompt - e.size
	e.size, e.used = r.prompt, w.now
	e.inUse++
	w.evict(s)
	w.running = append(w.running, r)
	return placed
}

// holds is how much of the request's prompt the server already has.
func (w *world) holds(s *server, r *request) autoscale.Tokens {
	if e := s.cache[r.agent.Name]; e != nil {
		return min(e.size, r.prompt)
	}
	if s.served {
		return min(w.m.Shared, r.prompt)
	}
	return 0
}

// evict lets go of the conversations used longest ago until what is left
// fits in the server's memory. A conversation with a reply running stays.
func (w *world) evict(s *server) {
	for s.cached > w.m.Shape.Cache {
		oldest := ""
		for name, e := range s.cache {
			if e.inUse == 0 && (oldest == "" || e.used.Before(s.cache[oldest].used) ||
				(e.used.Equal(s.cache[oldest].used) && name < oldest)) {
				oldest = name
			}
		}
		if oldest == "" {
			return
		}
		s.cached -= s.cache[oldest].size
		delete(s.cache, oldest)
	}
}

// observe is what the gateways could tell the autoscaler: counts, and
// nothing a request has not yet shown.
func (w *world) observe() autoscale.Observation {
	obs := autoscale.Observation{
		At:      w.now,
		Waiting: len(w.queue),
		Agents:  w.tracker.Agents(w.now, w.m.ActiveFor),
		Startup: w.m.Startup,
		Service: time.Duration(w.service * float64(time.Second)),
		Spent:   autoscale.Dollars(w.billed.Hours()) * w.m.PricePerHour,
	}
	if n := len(w.startup); n > 0 {
		// The average of the last few starts, as the autoscaler will
		// measure it.
		recent := w.startup[max(0, n-5):]
		var sum time.Duration
		for _, d := range recent {
			sum += d
		}
		obs.Startup = sum / time.Duration(len(recent))
	}
	for _, r := range w.queue {
		obs.LongestWait = max(obs.LongestWait, w.now.Sub(r.arrived))
	}
	for _, s := range w.servers {
		obs.Servers = append(obs.Servers, autoscale.Server{
			ID: s.id, State: s.state, Since: s.since, Busy: s.busy, Held: s.held, Cached: s.cached,
		})
	}
	return obs
}

func (w *world) apply(a autoscale.Action, why string) {
	for _, s := range w.servers {
		if s.id != a.Server {
			continue
		}
		switch a.Step {
		case autoscale.Start:
			s.readyAt = w.now.Add(w.m.Startup)
			w.res.Starts++
		case autoscale.Stop:
			w.res.Stops++
			// A reply still running is cut, and its request goes
			// back in line, as a retry would put it.
			still := w.running[:0]
			for _, r := range w.running {
				if r.on != s {
					still = append(still, r)
					continue
				}
				w.res.Cut++
				r.on = nil
				w.queue = append(w.queue, r)
			}
			w.running = still
			s.busy, s.held, s.cached, s.served = 0, 0, 0, false
			s.cache = map[string]*entry{}
		case autoscale.Drain, autoscale.Resume:
		}
		w.move(s, a.Step.To(), why)
	}
}

// move changes a server's state, and stops the run if the life of a server
// does not allow the change. That would be a bug in the autoscaler.
func (w *world) move(s *server, to autoscale.State, why string) {
	if !s.state.CanBecome(to) {
		panic(fmt.Sprintf("sim: %s cannot go from %v to %v", s.id, s.state, to))
	}
	s.state, s.since = to, w.now
	w.res.Events = append(w.res.Events, Event{At: w.now.Sub(epoch), Server: s.id, State: to, Why: why})
}

func times(waits, firsts, totals []float64) Times {
	t := Times{N: len(waits)}
	if t.N == 0 {
		return t
	}
	t.WaitMean, t.WaitP95, t.WaitMax = mean(waits), percentile(waits, 0.95), slices.Max(waits)
	t.FirstMean, t.FirstP95 = mean(firsts), percentile(firsts, 0.95)
	t.Total = mean(totals)
	return t
}

func mean(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

func percentile(v []float64, p float64) float64 {
	s := slices.Clone(v)
	slices.SortFunc(s, cmp.Compare[float64])
	return s[min(len(s)-1, int(p*float64(len(s))))]
}
