// Package autoscale decides how many model servers should be running.
//
// It holds the decision and nothing else. Counts go in, a decision comes
// out, and no function here reads a clock, the network or a random number.
// That is what lets the same code be tested with a table of inputs, played
// against hours of load in a second by package sim, and later called by the
// program that starts and stops real servers.
//
// One step has three parts:
//
//  1. A Rule looks at an Observation and says how many servers the load
//     needs. The rules are in rules.go, and they are what gets compared.
//  2. Decide (decide.go) holds that answer to the limits no rule may cross:
//     the largest and smallest number of servers, the spending cap, never
//     shrinking on missing information, and never shrinking before the
//     load has stayed low for a quiet period.
//  3. Reconcile (reconcile.go) compares the number wanted with the servers
//     that exist and names the servers to start, drain or stop.
//
// docs/autoscaling.md has the reasons and the measurements.
package autoscale

import (
	"errors"
	"fmt"
)

// ConversationID names one agent's conversation.
type ConversationID string

// Tokens is a number of tokens: the size of a conversation, or of the
// memory a server has for conversations.
type Tokens int

// Dollars is an amount of money.
type Dollars float64

// State is where a model server is in its life.
//
// Servers are stopped and started, never created or deleted, so a server
// that is not running still exists and is Stopped. On AWS a stopped machine
// keeps its disk and is billed for the disk only.
type State int

const (
	// Stopped: not running and not billed for its GPU.
	Stopped State = iota
	// Starting: billed, loading the model, and given no requests.
	Starting
	// Ready: serving requests.
	Ready
	// Draining: given no new requests. Replies already running finish,
	// and then it is stopped.
	Draining
)

func (s State) String() string {
	switch s {
	case Stopped:
		return "stopped"
	case Starting:
		return "starting"
	case Ready:
		return "ready"
	case Draining:
		return "draining"
	}
	return fmt.Sprintf("state(%d)", int(s))
}

// ParseState reads a state written by String. A state arrives as text from
// Redis and from whatever starts the servers, and this is the one place it
// becomes a State, so an unknown word never reaches a decision.
func ParseState(s string) (State, error) {
	for _, st := range []State{Stopped, Starting, Ready, Draining} {
		if st.String() == s {
			return st, nil
		}
	}
	return 0, fmt.Errorf("unknown server state %q", s)
}

// CanBecome reports whether a server in state s may move to next. Every
// other move is a bug in the caller.
//
//	Stopped  -> Starting
//	Starting -> Ready, or Stopped when the start failed or is called off
//	Ready    -> Draining, or Stopped when the server died
//	Draining -> Stopped, or Ready when the load came back
func (s State) CanBecome(next State) bool {
	switch s {
	case Stopped:
		return next == Starting
	case Starting:
		return next == Ready || next == Stopped
	case Ready:
		return next == Draining || next == Stopped
	case Draining:
		return next == Stopped || next == Ready
	}
	return false
}

// Billed reports whether a server in this state costs GPU money.
func (s State) Billed() bool { return s != Stopped }

// Wanted reports whether a server in this state counts toward the number
// of servers the autoscaler has asked for. A draining server is on its way
// out, so it does not.
func (s State) Wanted() bool { return s == Starting || s == Ready }

// HardMax is the most servers that may ever be billed at once. The plan
// sets it, and no config value may raise it.
const HardMax = 3

// Limits is the smallest and largest number of servers allowed.
type Limits struct{ min, max int }

// NewLimits checks the two numbers once, so nothing later has to.
func NewLimits(minServers, maxServers int) (Limits, error) {
	switch {
	case minServers < 0:
		return Limits{}, fmt.Errorf("min_servers is %d, and cannot be negative", minServers)
	case maxServers < 1:
		return Limits{}, fmt.Errorf("max_servers is %d, and must be at least 1", maxServers)
	case maxServers > HardMax:
		return Limits{}, fmt.Errorf("max_servers is %d, and the hard limit is %d", maxServers, HardMax)
	case minServers > maxServers:
		return Limits{}, fmt.Errorf("min_servers (%d) is above max_servers (%d)", minServers, maxServers)
	}
	return Limits{min: minServers, max: maxServers}, nil
}

// Min is the smallest number of servers allowed.
func (l Limits) Min() int { return l.min }

// Max is the largest number of servers allowed.
func (l Limits) Max() int { return l.max }

// Count turns any number into a number of servers inside the limits.
func (l Limits) Count(n int) Count { return Count{n: min(max(n, l.min), l.max)} }

// Count is a number of servers that is allowed. There are two ways to make
// one: Limits.Count, which is always inside the limits, and None.
type Count struct{ n int }

// None is no servers at all. It is the one count that may be below the
// fewest allowed, and it is for the spending cap, which stops everything.
func None() Count { return Count{} }

// Int is the number.
func (c Count) Int() int { return c.n }

// Setting is the one dial an operator turns: cheaper or faster. It has five
// positions, as Redshift's has.
type Setting int

const (
	Cheapest Setting = iota
	Cheap
	Balanced
	Fast
	Fastest
)

// Settings lists every position, cheapest first.
var Settings = []Setting{Cheapest, Cheap, Balanced, Fast, Fastest}

func (s Setting) String() string {
	switch s {
	case Cheapest:
		return "cheapest"
	case Cheap:
		return "cheap"
	case Balanced:
		return "balanced"
	case Fast:
		return "fast"
	case Fastest:
		return "fastest"
	}
	return fmt.Sprintf("setting(%d)", int(s))
}

// ParseSetting reads a setting from the config file.
func ParseSetting(s string) (Setting, error) {
	for _, st := range Settings {
		if st.String() == s {
			return st, nil
		}
	}
	return 0, fmt.Errorf("unknown setting %q (want cheapest, cheap, balanced, fast or fastest)", s)
}

// pick returns the value for this setting from five, cheapest first.
func (s Setting) pick(values [5]float64) float64 {
	if s < Cheapest || s > Fastest {
		return values[Balanced]
	}
	return values[s]
}

// Shape is the size of one model server. Every server has the same shape.
type Shape struct {
	// Slots is how many requests a server runs at once.
	Slots int
	// Cache is how many tokens of conversation it holds in memory.
	Cache Tokens
}

var errShape = errors.New("a server needs at least one slot and some memory")
