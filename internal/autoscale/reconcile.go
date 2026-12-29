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
// not closed (clouds.go).
//
// Fewer servers: a server that is still starting is stopped first, because
// it holds nothing. Then the ready server that costs the most is drained,
// and among servers of one price the one that holds the least. Price comes
// first because the saving lasts for as long as the server stays off, and
// what it held is read again once.
//
// A draining server is stopped once its last reply has ended, or at the
// drain deadline if a reply does not end.
func Reconcile(cfg Config, servers []Server, want Count, now time.Time) []Action {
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
	more := want.Int() - len(wanted)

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
	startOrder(cfg, stopped)
	for _, s := range stopped {
		if more > 0 && !s.Closed {
			out = append(out, Action{Start, s.ID})
			more--
		}
	}

	// The first to go: starting before ready, then the one that costs
	// the most, then the one that holds the least, then the least busy.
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
