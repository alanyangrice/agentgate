package autoscale

import (
	"fmt"
	"math"
	"time"
)

// Rule says how many servers the load needs. It does not have to respect
// the limits or wait before shrinking: Decide does both for every rule.
type Rule interface {
	// Name is a short label for tables and metrics.
	Name() string
	// Need returns the number of servers and one line on why.
	Need(cfg Config, obs Observation) (servers int, why string)
}

// One value for each position of the setting, cheapest first.
// docs/autoscaling.md has what was measured for each.
var (
	// waitLimit is how many seconds a request may wait in line before
	// that alone is a reason to start a server.
	waitLimit = [5]float64{120, 60, 30, 10, 3}
	// fillLevel is how full the servers' memory may be forecast to get
	// before another is started.
	fillLevel = [5]float64{1.0, 0.95, 0.9, 0.8, 0.7}
	// costWeight is how much cost counts against time in the what-if
	// rule. The values are the ones Redshift's paper gives for its dial.
	costWeight = [5]float64{2.25, 1.75, 1.25, 0.75, 0.25}
)

// overloadLasts is how long the what-if rule assumes an overload goes on
// for when it puts a waiting time on it.
const overloadLasts = 10 * time.Minute

// Fixed always asks for the same number of servers. It never scales, and
// is in the comparison as the cheap end and the fast end of the scale.
type Fixed int

func (f Fixed) Name() string { return fmt.Sprintf("always %d", int(f)) }

func (f Fixed) Need(Config, Observation) (int, string) { return int(f), "fixed" }

// React starts a server once requests have waited too long, and lets one
// go when what is running would fit in fewer. It knows nothing about what
// is coming, so every scale-up starts one startup time too late.
type React struct {
	// Dial lets the setting choose how long "too long" is. Without it
	// the limit is the balanced one.
	Dial bool
}

func (r React) Name() string {
	if r.Dial {
		return "react, with the setting"
	}
	return "react to waiting"
}

func (r React) Need(cfg Config, obs Observation) (int, string) {
	setting := Balanced
	if r.Dial {
		setting = cfg.Setting
	}
	u := use(obs)
	switch {
	case u.busy == 0 && obs.Waiting == 0:
		return 0, "nothing is running or waiting"
	case u.wanted == 0:
		return 1, "a request is waiting and no server is on"
	case tooLong(obs, setting) && !u.starting:
		return u.wanted + 1, fmt.Sprintf("a request has waited %v", obs.LongestWait.Round(time.Second))
	}
	// Half full on one server fewer leaves room for the load to come
	// back without starting a server again at once.
	if fewer := u.wanted - 1; fewer >= 1 && fits(cfg, float64(u.held), float64(u.busy), fewer, 0.5) {
		return fewer, "what is running fits in fewer servers"
	}
	return u.wanted, "busy"
}

// Forecast starts a server before the line forms. It counts every active
// agent's whole conversation, including agents that are quiet because they
// are running a tool, and asks for enough servers to hold them all at the
// size they will have reached by the time a new server could be ready.
//
// It counts conversations and not the line because a full server shows up
// late in the line. A server whose memory is full still answers at once:
// it lets go of the conversation used longest ago, and that agent's next
// request has to be read again from the start. Requests get slower long
// before they wait.
//
// Before it lets a server go it looks further ahead, by the quiet period
// as well. A server that would be needed again that soon costs more to
// stop and start than to keep.
type Forecast struct {
	// Spare keeps one more server than the forecast asks for whenever
	// any agent is active. It is the plain form of "always have one
	// warmed up", and is in the comparison to see what that costs.
	Spare bool
}

func (f Forecast) Name() string {
	if f.Spare {
		return "forecast with a spare"
	}
	return "forecast"
}

func (f Forecast) Need(cfg Config, obs Observation) (int, string) {
	u := use(obs)
	if len(obs.Agents) == 0 && u.busy == 0 && obs.Waiting == 0 {
		return 0, "no agent is active"
	}
	level := cfg.Setting.pick(fillLevel)
	hold := func(horizon time.Duration) int {
		all, _ := ahead(obs, horizon)
		n := 1
		for n < HardMax && (all > level*float64(n)*float64(cfg.Shape.Cache) || u.busy+obs.Waiting > n*cfg.Shape.Slots) {
			n++
		}
		return n
	}
	n := hold(obs.Startup)
	why := fmt.Sprintf("%d active agents need %d", len(obs.Agents), n)
	if n < u.wanted {
		if later := min(u.wanted, hold(obs.Startup+cfg.Quiet)); later > n {
			n, why = later, fmt.Sprintf("%d active agents will need %d again soon", len(obs.Agents), later)
		}
	}
	n, why = safetyNet(obs, cfg.Setting, u, n, why)
	if f.Spare {
		n, why = n+1, why+", plus the spare"
	}
	return n, why
}

// WhatIf is Redshift's rule in this system's terms. For each number of
// servers it estimates how long a request would take and what the servers
// would cost, and takes the number with the lowest
//
//	time × cost^weight
//
// The weight comes from the setting. At 1 a server is worth adding when it
// halves the time. Below 1 it is added for less, and above 1 it has to
// save more.
//
// The time has three parts: the reply itself, the wait when the forecast
// load is more than the servers can run, and the rereading when the
// servers' memory cannot hold every active conversation.
//
// Like Forecast, it looks further ahead before it lets a server go.
type WhatIf struct{}

func (WhatIf) Name() string { return "what-if" }

func (WhatIf) Need(cfg Config, obs Observation) (int, string) {
	u := use(obs)
	if len(obs.Agents) == 0 && u.busy == 0 && obs.Waiting == 0 {
		return 0, "no agent is active"
	}
	n, seconds := whatIf(cfg, obs, u, obs.Startup)
	why := fmt.Sprintf("%d servers give the best time for the cost: about %.0f s a request", n, seconds)
	if n < u.wanted {
		if later, _ := whatIf(cfg, obs, u, obs.Startup+cfg.Quiet); min(u.wanted, later) > n {
			n = min(u.wanted, later)
			why = fmt.Sprintf("%d servers will give the best time for the cost again soon", n)
		}
	}
	return safetyNet(obs, cfg.Setting, u, n, why)
}

// whatIf scores each number of servers against the load expected that far
// ahead, and returns the best one and the time a request would take on it.
func whatIf(cfg Config, obs Observation, u usage, horizon time.Duration) (int, float64) {
	weight := cfg.Setting.pick(costWeight)
	all, growth := ahead(obs, horizon)
	prompt := 0.0
	if len(obs.Agents) > 0 {
		prompt = all / float64(len(obs.Agents))
	}
	reply := max(obs.Service.Seconds(), 1)

	best, bestScore, bestTime := 1, math.Inf(1), 0.0
	for n := 1; n <= HardMax; n++ {
		memory := float64(n) * float64(cfg.Shape.Cache)
		load := max((float64(u.held)+growth)/memory, float64(u.busy+obs.Waiting)/float64(n*cfg.Shape.Slots))
		wait := 0.0
		if load > 1 {
			// The share of the work that cannot run piles up for as
			// long as the overload lasts.
			wait = overloadLasts.Seconds() * (1 - 1/load)
		}
		reread := 0.0
		if all > memory {
			reread = (1 - memory/all) * prompt / cfg.ReadSpeed
		}
		seconds := reply + wait + reread
		if score := seconds * math.Pow(float64(n), weight); score < bestScore {
			best, bestScore, bestTime = n, score, seconds
		}
	}
	return best, bestTime
}

// usage adds up what the servers are doing now.
type usage struct {
	wanted   int    // servers starting or ready
	starting bool   // at least one server is on its way
	busy     int    // slots in use
	held     Tokens // tokens reserved by running requests
}

func use(obs Observation) usage {
	var u usage
	for _, s := range obs.Servers {
		if s.State.Wanted() {
			u.wanted++
		}
		u.starting = u.starting || s.State == Starting
		u.busy += s.Busy
		u.held += s.Held
	}
	return u
}

// ahead looks that far ahead. all is the size every active conversation is
// expected to have by then, added up, and growth is how much of that is
// still to come.
func ahead(obs Observation, horizon time.Duration) (all, growth float64) {
	for _, a := range obs.Agents {
		g := max(a.Growth, 0) * horizon.Seconds()
		all += float64(a.Context) + g
		growth += g
	}
	return all, growth
}

// fits reports whether n servers filled to level could hold that many
// tokens and run that many requests.
func fits(cfg Config, tokens, requests float64, n int, level float64) bool {
	return tokens <= level*float64(n)*float64(cfg.Shape.Cache) &&
		requests <= level*float64(n*cfg.Shape.Slots)
}

func tooLong(obs Observation, setting Setting) bool {
	return obs.LongestWait.Seconds() > setting.pick(waitLimit)
}

// safetyNet starts a server when someone has already waited too long,
// whatever the forecast said. A forecast can be wrong, and this bounds
// what a wrong one costs. It does nothing while a server is starting,
// because that server is the answer to the wait.
func safetyNet(obs Observation, setting Setting, u usage, n int, why string) (int, string) {
	if tooLong(obs, setting) && !u.starting && n <= u.wanted {
		return u.wanted + 1, fmt.Sprintf("a request has waited %v, whatever the forecast says", obs.LongestWait.Round(time.Second))
	}
	return n, why
}
