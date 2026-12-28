package registry

import (
	"fmt"
	"sort"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// This file is about the servers that are on the list and must not be
// given requests all the same.
//
// There are two reasons. The server says so itself: it is still starting,
// or it has been told to drain. Or the gateway has seen for itself that
// requests sent there keep failing, and sets the server aside. That second
// one is a circuit breaker, named after the switch in a house that cuts
// the power when a wire shorts, so that the fault does not burn through
// everything connected to it.

// State says whether a model server may be given requests, and if not,
// why. The names are part of what GET /debug/servers shows and what a
// heartbeat carries, so they must not change.
type State string

const (
	// Starting: the server is up and not ready yet, such as while it
	// loads its model. It is counted as capacity on its way.
	Starting State = "starting"
	// Serving: the server takes requests.
	Serving State = "serving"
	// Draining: the server has been told to wind down. It gets no new
	// requests, and the replies it is writing are left to finish. Whoever
	// asked for the drain stops the server once it is idle.
	Draining State = "draining"
	// SetAside: the server says it is serving, and the last requests
	// sent there failed. No server says this of itself.
	SetAside State = "set_aside"
)

// ParseState checks the state in a heartbeat. A heartbeat with none is
// from a server that is serving.
func ParseState(s string) (State, error) {
	switch state := State(s); state {
	case "":
		return Serving, nil
	case Starting, Serving, Draining:
		return state, nil
	case SetAside:
		return "", fmt.Errorf("a model server cannot report itself %q; that is the gateway's verdict", s)
	default:
		return "", fmt.Errorf("unknown state %q (want starting, serving or draining)", s)
	}
}

// longestRest caps how long a failing server is set aside, as a multiple
// of Limits.SetAsideFor.
const longestRest = 8

// Tried tells the list how one try of a request on a server went, and
// when that try began. It is how a server that sends heartbeats and fails
// every request is found out, and how a server named in the config file,
// which is never dropped, is.
//
// After Limits.SetAsideAfter failed tries in a row, the server is set
// aside: Servers leaves it out. When its time aside is over it is offered
// again with a single slot, so that one request tries it and not a crowd.
// If that request works, the server is back in full (see also Began). If
// it fails, the server is set aside for twice as long.
//
// A try that began before the server was last set aside is old evidence,
// and is not counted either way. A reply can run for minutes: one that
// began while the server was well and ends well after it broke must not
// put the server back in use, and one that fails late is the fault that
// was already counted.
//
// Tries that end because the client left say nothing about the server and
// are not reported.
func (r *Live) Tried(id core.ServerID, began time.Time, failed bool) {
	if r.limits.SetAsideAfter <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.members[id]
	if m == nil || began.Before(m.asideAt) {
		return // dropped since the try began, or the try is old evidence
	}
	if !failed {
		if !m.asideUntil.IsZero() {
			r.log.Info("model server is back: a request on it worked", "server", id)
		}
		m.failed, m.rests, m.asideUntil = 0, 0, time.Time{}
		return
	}
	m.failed++
	now := time.Now()
	// When every server is set aside, all are offered, so a try can
	// begin and fail during a server's time aside. That does not make
	// the time any longer.
	if m.failed < r.limits.SetAsideAfter || now.Before(m.asideUntil) {
		return
	}
	rest := r.limits.SetAsideFor * time.Duration(min(1<<m.rests, longestRest))
	m.rests++
	m.asideAt, m.asideUntil = now, now.Add(rest)
	r.log.Warn("model server set aside: the last tries on it failed", "server", id, "failed_in_a_row", m.failed, "for_seconds", rest.Seconds())
}

// Began tells the list that a server has started to send a reply. For a
// server that was set aside and is being tried again, that is enough to
// give it its other slots back: a reply can run for minutes, and the
// server must not sit on a single slot until it ends.
//
// It is not yet proof that the server is well, because a server can start
// every reply and finish none. So the server is on probation until a reply
// has ended well: one more failed try sets it aside again, for twice as
// long as the last time.
//
// began is when the try began. As in Tried, a try from before the server
// was last set aside is old evidence: a reply that was slow to start says
// nothing about the requests that failed after it was sent.
func (r *Live) Began(id core.ServerID, began time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.members[id]; m != nil && !m.asideUntil.IsZero() && !began.Before(m.asideAt) {
		r.log.Info("model server is on probation: it began a reply", "server", id)
		m.asideUntil, m.failed = time.Time{}, r.limits.SetAsideAfter-1
	}
}

// Status is one server the gateway knows of and its state.
type Status struct {
	ID          core.ServerID `json:"id"`
	URL         string        `json:"url"`
	Slots       int           `json:"slots"`
	CacheTokens int           `json:"cache_tokens"`
	// Cloud is the place the server said it runs in, and is left out
	// when it did not say.
	Cloud core.CloudName `json:"cloud,omitempty"`
	// DelayMS is how many milliseconds a message takes to go from the
	// server to this gateway and back, as the server last measured it.
	// 0 means not measured.
	DelayMS float64 `json:"delay_ms"`
	State   State   `json:"state"`
}

// Known lists every server the gateway has heard from lately or was given
// in its config file, sorted by ID, with its state. Servers lists only the
// ones that may be given work. This one is for people and programs that
// need to see the rest too, such as an autoscaler waiting for a draining
// server to empty.
//
// A server that is set aside is shown so until a request on it has worked
// again, also while it is being offered for that one request.
func (r *Live) Known() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropSilent(time.Now())
	out := make([]Status, 0, len(r.members))
	for _, m := range r.members {
		state := m.state
		if state == Serving && !m.asideUntil.IsZero() {
			state = SetAside
		}
		out = append(out, Status{
			ID: m.server.ID, URL: m.server.URL, Slots: m.server.Slots, CacheTokens: m.server.CacheTokens,
			Cloud: m.server.Cloud, DelayMS: float64(m.server.Delay) / float64(time.Millisecond), State: state,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
