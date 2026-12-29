package autoscale

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Step is one thing to do to one server.
type Step int

const (
	// Start a stopped server.
	Start Step = iota
	// Drain a ready server: give it no new requests.
	Drain
	// Resume a draining server, because the load came back.
	Resume
	// Stop a server.
	Stop
)

func (s Step) String() string {
	switch s {
	case Start:
		return "start"
	case Drain:
		return "drain"
	case Resume:
		return "resume"
	case Stop:
		return "stop"
	}
	return fmt.Sprintf("step(%d)", int(s))
}

// To is the state a server is in once the step has been taken.
func (s Step) To() State {
	switch s {
	case Start:
		return Starting
	case Drain:
		return Draining
	case Resume:
		return Ready
	case Stop:
		return Stopped
	}
	return Stopped
}

// Action is one step for one server.
type Action struct {
	Step   Step
	Server core.ServerID
}

// Reconcile names the steps that take the servers from what they are to
// the number wanted. It looks only at what is true now and never at what
// it did before, so running it twice on the same servers gives the same
// steps, and a step that was lost is simply asked for again.
//
// More servers: a draining server is resumed before a stopped one is
// started, because it is already paid for and still holds its agents'
// conversations. A stopped server is started in the cheapest cloud that is
// not closed, and in a closed one only when no open cloud has a server
// left to give and no server is on at all (clouds.go).
//
// Fewer servers: a server that is still starting is stopped first, because
// it holds nothing. Then the ready server that costs the most is drained,
// and among servers of one price the one that holds the least. Price comes
// first because the saving lasts for as long as the server stays off, and
// what it held is read again once.
//
// Moving back: servers that were started in a dear cloud while the cheap one
// had no machine would otherwise stay for as long as the load needs them.
// So when the number is right and nothing else is going on, and a server
// could be started in a cloud cheaper than that of the dearest ready one,
// it is started as that one's replacement. While it starts, both are kept.
// Once it is ready there is one server too many, and the dearest is the
// first to go. The replacement is one server more for a few minutes, so
// none is started when every server allowed is already running. And none
// is started unless the decision says that a server more would be taken
// away again at once (Decision.Spare): Decide removes nothing until it has
// watched a whole quiet period, and a replacement started before that
// would sit beside the dear server it was meant to replace.
//
// A draining server is stopped once its last reply has ended, or at the
// drain deadline if a reply does not end.
func Reconcile(cfg Config, servers []Server, d Decision, now time.Time) []Action {
	servers = slices.Clone(servers)
	slices.SortFunc(servers, func(a, b Server) int { return cmp.Compare(a.ID, b.ID) })

	var wanted, draining, stopped []Server
	for _, s := range servers {
		switch s.State {
		case Starting, Ready:
			wanted = append(wanted, s)
		case Draining:
			draining = append(draining, s)
		case Stopped:
			stopped = append(stopped, s)
		}
	}

	var out []Action
	more := d.Want.Int() - len(wanted)
	running, steady := len(wanted)+len(draining), more == 0 && len(draining) == 0

	// Resume the draining servers that hold the most.
	slices.SortStableFunc(draining, func(a, b Server) int { return cmp.Compare(b.Cached, a.Cached) })
	for len(draining) > 0 && more > 0 {
		out = append(out, Action{Resume, draining[0].ID})
		draining = draining[1:]
		more--
	}
	for _, s := range draining {
		if s.Busy == 0 || now.Sub(s.Since) >= cfg.DrainDeadline {
			out = append(out, Action{Stop, s.ID})
		}
	}
	// A server in a closed cloud is started only when no server is on,
	// starting or resumed, and no other is started now: leaving every
	// cloud alone would then serve nobody. One is enough for that. While
	// any server is on, the agents are served, if slowly, and a closed
	// cloud is waited for: a cloud that is cut off would otherwise be
	// given a server again and again, each paid for and never heard.
	toStart(cfg, stopped)
	on := running - len(draining)
	for _, s := range stopped {
		if more > 0 && (!s.Closed || on == 0) {
			out = append(out, Action{Start, s.ID})
			more--
			on++
		}
	}

	// dearest is the highest price among the ready servers, and
	// replacing is true while a server is starting in a cheaper cloud
	// than that: the replacement of a dear server, on its way.
	var dearest Dollars
	starting := false
	for _, s := range wanted {
		if s.State == Ready {
			dearest = max(dearest, cfg.Price(s.Cloud))
		}
		starting = starting || s.State == Starting
	}
	replacing := func(s Server) bool { return s.State == Starting && cfg.Price(s.Cloud) < dearest }
	if steady && d.Spare && !starting && running < cfg.Limits.Max() {
		for _, s := range stopped {
			if !s.Closed {
				// stopped is in start order, so this is the cheapest
				// server that could be started.
				if cfg.Price(s.Cloud) < dearest {
					out = append(out, Action{Start, s.ID})
				}
				break
			}
		}
	}

	// The first to go: starting before ready, then the one that costs
	// the most, then the one that holds the least, then the least busy.
	// A replacement on its way is not one too many: it is kept, and so
	// is the server it replaces, until it is ready.
	kept := wanted[:0:0]
	for _, s := range wanted {
		if replacing(s) {
			more++
		} else {
			kept = append(kept, s)
		}
	}
	wanted = kept
	slices.SortStableFunc(wanted, func(a, b Server) int {
		return cmp.Or(
			cmp.Compare(a.State, b.State),
			cmp.Compare(cfg.Price(b.Cloud), cfg.Price(a.Cloud)),
			cmp.Compare(a.Cached, b.Cached),
			cmp.Compare(a.Busy, b.Busy),
		)
	})
	for i := 0; i < -more && i < len(wanted); i++ {
		step := Drain
		if wanted[i].State == Starting {
			step = Stop
		}
		out = append(out, Action{step, wanted[i].ID})
	}
	return out
}
