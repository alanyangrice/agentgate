package autoscale

import (
	"fmt"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Config is what an operator sets. Check it once at startup.
type Config struct {
	// Limits is the smallest and largest number of servers.
	Limits Limits
	// Setting is the dial between cheaper and faster.
	Setting Setting
	// Shape is the size of one server.
	Shape Shape
	// Quiet is how long the load must have needed fewer servers before
	// one is removed. Growing never waits for it.
	Quiet time.Duration
	// DrainDeadline is the longest a draining server is kept for a reply
	// that does not end.
	DrainDeadline time.Duration
	// SpendingCap is the most that may be spent. Zero means no cap.
	SpendingCap Dollars
	// PricePerHour is what one running server costs, in a cloud that
	// Clouds does not name.
	PricePerHour Dollars
	// Clouds has the price and the startup time of each cloud whose
	// servers differ from that. It may be empty: then every server costs
	// PricePerHour, and they are started in the order of their names.
	Clouds map[core.CloudName]Cloud
	// ReadSpeed is how many prompt tokens a server reads in a second. The
	// what-if rule uses it to put a time on rereading a conversation.
	ReadSpeed float64
}

// Check reports the first setting that cannot be right.
func (c Config) Check() error {
	switch {
	case c.Limits.max == 0:
		return fmt.Errorf("limits are not set: make them with NewLimits")
	case c.Shape.Slots < 1 || c.Shape.Cache < 1:
		return errShape
	case c.Quiet <= 0:
		return fmt.Errorf("quiet period is %v, and must be more than zero", c.Quiet)
	case c.DrainDeadline <= 0:
		return fmt.Errorf("drain deadline is %v, and must be more than zero", c.DrainDeadline)
	case c.SpendingCap < 0:
		return fmt.Errorf("spending cap is %v, and cannot be negative", c.SpendingCap)
	case c.PricePerHour <= 0:
		return fmt.Errorf("price per hour is %v, and must be more than zero", c.PricePerHour)
	case c.ReadSpeed <= 0:
		return fmt.Errorf("read speed is %v tokens a second, and must be more than zero", c.ReadSpeed)
	}
	for name, cloud := range c.Clouds {
		if cloud.PricePerHour <= 0 || cloud.Startup < 0 {
			return fmt.Errorf("cloud %q has a price of %v an hour and a startup time of %v: the price must be more than zero and the time not below it", name, cloud.PricePerHour, cloud.Startup)
		}
	}
	return nil
}

// Observation is everything a decision is made from. It holds only what
// the gateways can count, never what a server knows about itself.
type Observation struct {
	// At is when the counts were taken.
	At time.Time
	// Stale means the gateway's counts are missing or too old to trust.
	// Then nothing else in the observation is read, apart from Servers
	// and Spent, which the autoscaler knows without the gateway.
	Stale bool
	// Servers has every server, stopped ones included.
	Servers []Server
	// Waiting is how many requests are in line, and LongestWait is how
	// long the first of them has waited.
	Waiting     int
	LongestWait time.Duration
	// Agents has every conversation seen lately, including those that
	// are quiet because the agent is running a tool.
	Agents []Agent
	// Startup is how long a server is expected to take to start, from
	// the starts measured so far.
	Startup time.Duration
	// Service is how long a request holds its slot, on average.
	Service time.Duration
	// Spent is what the servers have cost so far.
	Spent Dollars
}

// Server is what is known about one server.
type Server struct {
	ID core.ServerID
	// Cloud is where it runs. It is empty when there is only one place.
	Cloud core.CloudName
	// Closed means its cloud gave no server lately (see Closures), so it
	// is started only if no open cloud has a server to give and no server
	// is on. It says nothing about a server that runs.
	Closed bool
	// Tried is when a closed cloud last failed.
	Tried time.Time
	State State
	// Since is when it entered State.
	Since time.Time
	// Busy is how many of its slots are in use, and Held is how many
	// tokens its running requests have reserved.
	Busy int
	Held Tokens
	// Cached is how many tokens of conversation it is believed to hold.
	// Removing the server with the least loses the least.
	Cached Tokens
}

// Agent is one active conversation.
type Agent struct {
	// ID names the conversation, and Last is when its latest prompt
	// arrived. No rule reads them. They are for whoever decides which
	// quiet conversations still count (Tracker.Agents does it by time
	// alone).
	ID   ConversationID
	Last time.Time
	// Context is the size of its last prompt.
	Context Tokens
	// Growth is how many tokens a second the conversation has been
	// growing by.
	Growth float64
}

// Reason says which part of Decide settled the answer.
type Reason int

const (
	// Steady: the load needs what is already there.
	Steady Reason = iota
	// Grow: the rule asked for more servers.
	Grow
	// Shrink: the load has needed fewer servers for the whole quiet
	// period, so one goes.
	Shrink
	// DrainUnderWay: fewer are needed, and a server is already draining.
	// Only one drains at a time, so that agents move once and not twice.
	DrainUnderWay
	// StaleCounts: the counts could not be trusted, so nothing changes.
	StaleCounts
	// CapReached: the spending cap has been reached.
	CapReached
)

func (r Reason) String() string {
	switch r {
	case Steady:
		return "steady"
	case Grow:
		return "grow"
	case Shrink:
		return "shrink"
	case DrainUnderWay:
		return "drain_under_way"
	case StaleCounts:
		return "stale_counts"
	case CapReached:
		return "cap_reached"
	}
	return fmt.Sprintf("reason(%d)", int(r))
}

// Decision is how many servers should be running, and why.
type Decision struct {
	Want   Count
	Reason Reason
	// Need is what the rule asked for before the limits, and Note is the
	// rule's own explanation. Both are for the operator.
	Need int
	Note string
	// Spare says that one server more than are on now would be one too
	// many, and Decide would say so at its next look: it has watched a
	// whole quiet period, and at no look in it did the rule ask for more
	// than are on. Reconcile starts the replacement of a dear server only
	// then, because it counts on Decide to take the dear one away as
	// soon as the replacement is ready. Without it, an autoscaler that
	// had just started kept both, saw a dear server still on, and
	// started the next replacement, up to every server allowed.
	Spare bool
}

// Memory is what Decide carries from one decision to the next. The zero
// value is the right start. It is passed in and handed back, never kept
// inside, so the same inputs always give the same decision.
type Memory struct {
	// since is when the unbroken run of trusted observations began.
	since time.Time
	// needs are the rule's answers over the last quiet period.
	needs []need
}

type need struct {
	at time.Time
	n  int
}

// Decide applies the limits to what the rule asks for.
//
// The order matters. The spending cap comes first, because it must hold
// whatever else is going on, a gateway that cannot be reached included.
// Missing counts come next, because a rule fed zeros would ask for nothing
// and every server would be drained.
//
// Growing happens at once. Shrinking waits until the rule has asked for
// fewer servers at every look for a whole quiet period, which is the rule
// Kubernetes uses to stop a deployment being scaled down and up again in
// turns. A start is paid for before it serves anything, so a server
// removed a minute too early can cost more than one kept ten minutes too
// long.
func Decide(cfg Config, rule Rule, obs Observation, mem Memory) (Decision, Memory) {
	wanted := 0
	draining := false
	for _, s := range obs.Servers {
		if s.State.Wanted() {
			wanted++
		}
		draining = draining || s.State == Draining
	}

	if cfg.SpendingCap > 0 && obs.Spent >= cfg.SpendingCap {
		// The cap beats the minimum number of servers.
		return Decision{Want: None(), Reason: CapReached}, mem
	}
	if obs.Stale {
		// Forget what was seen before, so that a full quiet period of
		// good counts must pass again before anything is removed.
		return Decision{Want: cfg.Limits.Count(wanted), Reason: StaleCounts, Need: wanted}, Memory{}
	}

	asked, note := rule.Need(cfg, obs)
	n := cfg.Limits.Count(asked).Int()

	next := Memory{since: mem.since}
	if next.since.IsZero() {
		next.since = obs.At
	}
	peak := n
	for _, old := range mem.needs {
		if obs.At.Sub(old.at) < cfg.Quiet {
			next.needs = append(next.needs, old)
			peak = max(peak, old.n)
		}
	}
	next.needs = append(next.needs, need{at: obs.At, n: n})

	d := Decision{Want: cfg.Limits.Count(wanted), Reason: Steady, Need: asked, Note: note}
	d.Spare = peak <= wanted && obs.At.Sub(next.since) >= cfg.Quiet
	switch {
	case n > wanted:
		d.Want, d.Reason = cfg.Limits.Count(n), Grow
	case peak >= wanted || obs.At.Sub(next.since) < cfg.Quiet:
		// Needed lately, or not watched for long enough to know.
	case draining:
		d.Reason = DrainUnderWay
	default:
		d.Want, d.Reason = cfg.Limits.Count(wanted-1), Shrink
	}
	return d, next
}
