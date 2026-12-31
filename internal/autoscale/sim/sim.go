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
//   - A request goes to the server with room that has the most of its
//     conversation, so that it reads the least.
//   - A person's request goes ahead of a swarm's, and one slot is kept for
//     a person.
//   - A server takes time to start and is billed from the moment it is
//     asked for. A draining server gets nothing new.
//
// What it leaves out: fair turns between sources, a server pausing a
// request when replies outgrow its memory, retries, and requests slowing
// each other down on one GPU. Two parts of the gateway's routing were in an
// earlier version and were taken out, because the results moved by less
// than 2% with or without them: a request waiting a while for a full server
// that holds its conversation, and the instructions that all agents share
// being read once per server. None of the numbers has been measured on a
// real GPU yet. docs/autoscaling.md says how the model is to be checked
// against the real programs before its results are relied on.
package sim

import (
	"cmp"
	"container/heap"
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
	// Interval is how often the autoscaler looks.
	Interval time.Duration
	// ActiveFor is how long an agent may be quiet and still count.
	ActiveFor time.Duration
	// Counter, when set, replaces that clock: it makes the thing that is
	// told of every prompt and says which conversations count. A run
	// makes one for itself.
	Counter func() Counter
	// Foresight, when above zero, replaces both with the truth, which
	// only a simulator has: an agent counts when it has a request under
	// way or will send its next one within this long. No autoscaler can
	// know that. It is here to show the most that any way of guessing
	// it could gain. With Arrivals set, a conversation that has not
	// started yet counts that long ahead too, as if new work could be
	// seen coming.
	Foresight time.Duration
	Arrivals  bool
	// Clouds are the places servers can be started in. With none there
	// is one place, with Startup and PricePerHour above and as many
	// servers as the autoscaler may run.
	Clouds []Place
	// Retry is how long a cloud is left alone after it refused a start,
	// the first time (autoscale.Closures).
	Retry time.Duration
}

// Place is one cloud: how many servers it can run, what one costs, how
// long one takes to start, and when it has no machine to give.
type Place struct {
	Name         core.CloudName
	Servers      int
	PricePerHour autoscale.Dollars
	Startup      time.Duration
	// Full is the stretches of the run, counted from its start, in which
	// every start in this cloud is refused, as a cloud refuses that is
	// out of GPU machines. Servers already running there stay.
	Full [][2]time.Duration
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
	cfg := autoscale.Config{
		Limits:        limits,
		Setting:       setting,
		Shape:         m.Shape,
		Quiet:         5 * time.Minute,
		DrainDeadline: 5 * time.Minute,
		PricePerHour:  m.PricePerHour,
		ReadSpeed:     m.ReadSpeed,
	}
	for _, p := range m.Clouds {
		if cfg.Clouds == nil {
			cfg.Clouds = map[core.CloudName]autoscale.Cloud{}
		}
		cfg.Clouds[p.Name] = autoscale.Cloud{PricePerHour: p.PricePerHour, Startup: p.Startup}
	}
	return cfg
}

// Counter decides which conversations count as active. Saw is called with
// every prompt as it arrives, and Agents is called at every look.
type Counter interface {
	Saw(id autoscale.ConversationID, size autoscale.Tokens, at time.Time)
	Agents(now time.Time) []autoscale.Agent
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
	// Recorded, when set, is played turn for turn, and nothing is drawn:
	// Turns, First, Limit, Add, Reply, Pause and Seed are not read. It is
	// how a conversation from a recorded trace is replayed.
	Recorded []Turn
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
	// replies ended by a server being stopped under them. Refused counts
	// starts a cloud refused because it had no machine to give.
	Starts, Stops, Cut, Refused int
	// HoursIn is the server hours paid for in each cloud.
	HoursIn map[core.CloudName]float64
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

// Start is the moment every run starts at, for whoever reads the times a
// Counter was given.
func Start() time.Time { return epoch }

const step = time.Second

type server struct {
	id      core.ServerID
	in      *Place
	state   autoscale.State
	since   time.Time
	readyAt time.Time
	busy    int
	held    autoscale.Tokens
	// cache is the conversations it holds, and cached their total.
	cache  map[string]*entry
	cached autoscale.Tokens
}

type entry struct {
	size  autoscale.Tokens
	used  time.Time
	inUse int // replies running on this conversation
}

type agent struct {
	Agent
	index   int // its place in the load, which settles who goes first in one second
	rng     *rand.Rand
	context autoscale.Tokens // size of the conversation so far
	prompt  autoscale.Tokens // size of its latest prompt
	next    time.Time        // when its next request is due
	sent    int              // requests sent so far
	waiting bool             // a request is in line or running
}

// due is the agents with a request still to send and none under way, the
// one whose request is due soonest first. A trace has thousands of
// conversations, nearly all of them between two requests at any moment, so
// they are not all looked at every second.
type due []*agent

func (d due) Len() int           { return len(d) }
func (d due) Less(i, j int) bool { return d[i].next.Before(d[j].next) }
func (d due) Swap(i, j int)      { d[i], d[j] = d[j], d[i] }
func (d *due) Push(a any)        { *d = append(*d, a.(*agent)) }
func (d *due) Pop() any {
	old := *d
	a := old[len(old)-1]
	*d = old[:len(old)-1]
	return a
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
	counter Counter
	due     due
	startup map[core.CloudName][]time.Duration // measured starts, by cloud
	closed  autoscale.Closures                 // the clouds that refused a start lately
	service float64                            // seconds a request holds a slot, a running average
	billed  map[core.CloudName]time.Duration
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
	w := &world{m: m, cfg: cfg, now: epoch, startup: map[core.CloudName][]time.Duration{}, billed: map[core.CloudName]time.Duration{}}
	fixed, _ := rule.(autoscale.Fixed)
	places := m.Clouds
	if len(places) == 0 {
		places = []Place{{Servers: cfg.Limits.Max(), PricePerHour: m.PricePerHour, Startup: m.Startup}}
	}
	for p := range places {
		for i := range places[p].Servers {
			name := "gpu"
			if places[p].Name != "" {
				name = string(places[p].Name)
			}
			s := &server{id: core.ServerID(fmt.Sprintf("%s-%d", name, i+1)), in: &places[p], since: epoch, cache: map[string]*entry{}}
			if len(w.servers) < int(fixed) {
				s.state = autoscale.Ready
			}
			w.servers = append(w.servers, s)
		}
	}
	if m.Counter != nil {
		w.counter = m.Counter()
	}
	agents := make([]*agent, len(load.Agents))
	for i, a := range load.Agents {
		if len(a.Recorded) > 0 {
			a.Turns = len(a.Recorded)
		}
		agents[i] = &agent{Agent: a, index: i, rng: rand.New(rand.NewSource(a.Seed)), next: epoch.Add(a.Start)}
		if a.Turns > 0 {
			w.due = append(w.due, agents[i])
		}
	}
	heap.Init(&w.due)

	var mem autoscale.Memory
	for end := epoch.Add(load.Length); w.now.Before(end); w.now = w.now.Add(step) {
		w.arrive()
		w.finishStarts()
		w.finishReplies()
		w.admit()
		if w.now.Sub(epoch)%m.Interval == 0 {
			var d autoscale.Decision
			obs := w.observe()
			d, mem = autoscale.Decide(cfg, rule, obs, mem)
			for _, a := range autoscale.Reconcile(cfg, obs.Servers, d, w.now) {
				w.apply(a, d.Note)
			}
		}
		for _, s := range w.servers {
			if s.state.Billed() {
				w.billed[s.in.Name] += step
			}
		}
	}

	for _, a := range agents {
		w.res.Unfinished += a.Turns - a.sent
	}
	w.res.Unfinished += len(w.queue) + len(w.running)
	w.res.HoursIn = map[core.CloudName]float64{}
	for _, p := range places {
		hours := w.billed[p.Name].Hours()
		w.res.HoursIn[p.Name] = hours
		w.res.ServerHours += hours
		w.res.Dollars += hours * float64(p.PricePerHour)
	}
	w.res.Person = times(w.waits[0], w.firsts[0], w.totals[0])
	w.res.Swarm = times(w.waits[1], w.firsts[1], w.totals[1])
	return w.res
}

// arrive sends the next request of every agent whose pause is over. Agents
// whose requests fall in the same second send in the order of the load.
func (w *world) arrive() {
	var now []*agent
	for len(w.due) > 0 && !w.due[0].next.After(w.now) {
		a := w.due[0]
		if until, off := a.offUntil(w.now); off {
			a.next = until
			heap.Fix(&w.due, 0)
			continue
		}
		heap.Pop(&w.due)
		now = append(now, a)
	}
	slices.SortFunc(now, func(a, b *agent) int { return cmp.Compare(a.index, b.index) })
	for _, a := range now {
		r := &request{agent: a, before: a.context, arrived: w.now}
		switch {
		case len(a.Recorded) > 0:
			// A recorded prompt can be shorter than the conversation
			// was: the person edited it, or the client cut it.
			r.prompt, r.reply = a.Recorded[a.sent].Prompt, a.Recorded[a.sent].Reply
			r.before = min(r.before, r.prompt)
		case a.context == 0:
			r.prompt, r.reply = a.First, between(a.rng, a.Reply)
		default:
			r.reply = between(a.rng, a.Reply)
			r.prompt = a.context + between(a.rng, a.Add)
			if a.Limit > 0 {
				r.prompt = min(r.prompt, a.Limit)
			}
		}
		a.waiting = true
		a.sent++
		a.prompt = r.prompt
		w.queue = append(w.queue, r)
		w.tracker.Saw(autoscale.ConversationID(a.Name), r.prompt, w.now)
		if w.counter != nil {
			w.counter.Saw(autoscale.ConversationID(a.Name), r.prompt, w.now)
		}
	}
}

// offUntil reports whether the agent sends nothing new at that moment, and
// if so when that stretch ends.
func (a *agent) offUntil(at time.Time) (time.Time, bool) {
	for _, o := range a.Off {
		if !at.Before(epoch.Add(o[0])) && at.Before(epoch.Add(o[1])) {
			return epoch.Add(o[1]), true
		}
	}
	return time.Time{}, false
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
			w.startup[s.in.Name] = append(w.startup[s.in.Name], w.now.Sub(s.since))
			w.closed.Worked(s.in.Name)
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
		if len(a.Recorded) > 0 {
			a.next = r.done.Add(a.Recorded[a.sent-1].Pause)
		} else {
			a.next = r.done.Add(between(a.rng, a.Pause))
		}
		if a.sent < a.Turns {
			heap.Push(&w.due, a)
		}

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
		if !w.place(r) {
			blocked = blocked || !r.agent.Person
			left = append(left, r)
		}
	}
	w.queue = left
}

// place gives the request a slot on the server that has the most of its
// conversation, among those with a free slot and room in memory for its
// prompt and reply. It reports false when no server has room.
func (w *world) place(r *request) bool {
	free := 0
	for _, s := range w.servers {
		if s.state == autoscale.Ready {
			free += w.m.Shape.Slots - s.busy
		}
	}
	// Keep one slot for a person, as the gateway does.
	if !r.agent.Person && free-1 < 1 {
		return false
	}

	var best *server
	var bestHeld autoscale.Tokens
	limit := autoscale.Tokens(float64(w.m.Shape.Cache) * (1 - w.m.Headroom))
	for _, s := range w.servers {
		if s.state != autoscale.Ready || s.busy == w.m.Shape.Slots || s.held+r.prompt+w.m.ReplyReserve > limit {
			continue
		}
		if held := w.holds(s, r); best == nil || held > bestHeld || (held == bestHeld && s.busy < best.busy) {
			best, bestHeld = s, held
		}
	}
	if best == nil {
		return false
	}

	s := best
	if r.before > bestHeld {
		w.res.Reread += r.before - bestHeld
	}
	read := float64(r.prompt-bestHeld) / w.m.ReadSpeed
	r.on, r.started = s, w.now
	r.first = w.now.Add(time.Duration(read * float64(time.Second)))
	r.done = r.first.Add(time.Duration(float64(r.reply) / w.m.WriteSpeed * float64(time.Second)))
	s.busy++
	s.held += r.prompt + w.m.ReplyReserve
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
	return true
}

// holds is how much of the request's prompt the server already has.
func (w *world) holds(s *server, r *request) autoscale.Tokens {
	if e := s.cache[r.agent.Name]; e != nil {
		return min(e.size, r.prompt)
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
		Agents:  w.agents(),
		Service: time.Duration(w.service * float64(time.Second)),
	}
	for _, r := range w.queue {
		obs.LongestWait = max(obs.LongestWait, w.now.Sub(r.arrived))
	}
	spent := map[*Place]bool{}
	for _, s := range w.servers {
		if !spent[s.in] {
			spent[s.in] = true
			obs.Spent += autoscale.Dollars(w.billed[s.in.Name].Hours()) * s.in.PricePerHour
		}
		obs.Servers = append(obs.Servers, autoscale.Server{
			ID: s.id, Cloud: s.in.Name, Closed: w.closed.Closed(s.in.Name, w.now), Tried: w.closed.Tried(s.in.Name),
			State: s.state, Since: s.since, Busy: s.busy, Held: s.held, Cached: s.cached,
		})
	}
	// The startup time the rule plans with is that of the cloud the next
	// start would go to: the average of the last few starts there, as the
	// autoscaler will measure it, or the cloud's own number until one has
	// been timed.
	next, _ := autoscale.Next(w.cfg, obs.Servers)
	for _, s := range w.servers {
		if s.id == next.ID || next.ID == "" {
			obs.Startup = s.in.Startup
			if n := len(w.startup[s.in.Name]); n > 0 {
				recent := w.startup[s.in.Name][max(0, n-5):]
				var sum time.Duration
				for _, d := range recent {
					sum += d
				}
				obs.Startup = sum / time.Duration(len(recent))
			}
			break
		}
	}
	return obs
}

// agents is the conversations that count as active at this look.
func (w *world) agents() []autoscale.Agent {
	switch {
	case w.m.Foresight > 0:
		return w.foreseen()
	case w.counter != nil:
		return w.counter.Agents(w.now)
	}
	return w.tracker.Agents(w.now, w.m.ActiveFor)
}

// foreseen is the conversations with a request under way, and those whose
// next request is truly coming within Model.Foresight.
func (w *world) foreseen() []autoscale.Agent {
	// How fast each has grown is still measured the ordinary way. A
	// conversation quiet for over an hour is taken not to be growing.
	growth := map[autoscale.ConversationID]float64{}
	for _, a := range w.tracker.Agents(w.now, time.Hour) {
		growth[a.ID] = a.Growth
	}
	var out []autoscale.Agent
	count := func(a *agent, size autoscale.Tokens) {
		id := autoscale.ConversationID(a.Name)
		out = append(out, autoscale.Agent{ID: id, Context: size, Growth: growth[id]})
	}
	for _, r := range w.queue {
		count(r.agent, r.prompt)
	}
	for _, r := range w.running {
		count(r.agent, r.prompt)
	}
	for _, a := range w.due {
		// A request that falls due in a stretch in which the agent
		// sends nothing has already been moved to the end of the
		// stretch (arrive). One still to fall due there has not, so
		// such an agent counts for up to one pause too long.
		if a.next.Sub(w.now) > w.m.Foresight {
			continue
		}
		switch {
		case a.sent > 0:
			count(a, a.prompt)
		case w.m.Arrivals && len(a.Recorded) > 0:
			count(a, a.Recorded[0].Prompt)
		case w.m.Arrivals:
			count(a, a.First)
		}
	}
	slices.SortFunc(out, func(a, b autoscale.Agent) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// full reports whether the server's cloud has no machine to give now.
func (w *world) full(s *server) bool {
	at := w.now.Sub(epoch)
	for _, f := range s.in.Full {
		if at >= f[0] && at < f[1] {
			return true
		}
	}
	return false
}

func (w *world) apply(a autoscale.Action, why string) {
	for _, s := range w.servers {
		if s.id != a.Server {
			continue
		}
		switch a.Step {
		case autoscale.Start:
			if w.full(s) {
				// The cloud refuses. It is left alone for a while,
				// and the next look starts a server elsewhere. With
				// one cloud there is no elsewhere, and it is asked
				// again at the next look, as the real autoscaler does.
				if len(w.m.Clouds) > 1 {
					w.closed.Failed(s.in.Name, w.now, w.m.Retry)
				}
				w.res.Refused++
				return
			}
			s.readyAt = w.now.Add(s.in.Startup)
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
			s.busy, s.held, s.cached = 0, 0, 0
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
