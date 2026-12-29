package control

import (
	"strconv"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// seen is one server put together from the pool and every gateway.
type seen struct {
	autoscale.Server
	// url is where the server itself listens, as it told a gateway. It
	// is empty for a server no gateway has heard from.
	url string
}

// combine turns what the pool and the gateways say into the servers a
// decision is made from. The pool says whether a server exists. The
// gateways say what it is doing, because only they hear its heartbeats.
//
// Two gateways are added up, never compared: one of them takes the
// requests and the other stands by with nothing to count.
func combine(machines []pool.Machine, views []View) []seen {
	out := make([]seen, 0, len(machines))
	for _, m := range machines {
		s := seen{Server: autoscale.Server{ID: m.ID, Cloud: m.Cloud, State: autoscale.Stopped}}
		if !m.Running {
			out = append(out, s)
			continue
		}
		// A process that no gateway lists yet is still starting.
		s.State = autoscale.Starting
		for _, v := range views {
			for _, r := range v.Servers {
				if r.ID != m.ID {
					continue
				}
				s.url = r.URL
				s.Busy += r.Running
				s.State = later(s.State, state(r.State))
			}
			for _, u := range v.Line.Servers {
				if u.ID == m.ID {
					s.Held += autoscale.Tokens(u.TokensReserved)
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// state is a gateway's word for a server in the decision's terms.
func state(s registry.State) autoscale.State {
	switch s {
	case registry.Starting:
		return autoscale.Starting
	case registry.Draining:
		return autoscale.Draining
	case registry.Serving, registry.SetAside:
		// A server the gateway has set aside for failing is still on
		// and still paid for. Whether it comes back is the gateway's
		// business: it tries the server again by itself.
		return autoscale.Ready
	}
	return autoscale.Starting
}

// later picks between what two gateways say of one server. A server tells
// every gateway the same thing, a heartbeat apart, so the word that is
// further along its life is the newer one.
func later(a, b autoscale.State) autoscale.State {
	rank := func(s autoscale.State) int {
		switch s {
		case autoscale.Stopped:
			return 0
		case autoscale.Starting:
			return 1
		case autoscale.Ready:
			return 2
		case autoscale.Draining:
			return 3
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// sighting is the latest request of one conversation that was passed on to
// the tracker.
type sighting struct {
	size autoscale.Tokens
	at   time.Time
}

// track tells the tracker about every request it has not heard of. The
// gateways repeat the same latest request at every look, so a request is
// new only if the conversation has grown or it came at least a second
// after the last one known.
func track(t *autoscale.Tracker, known map[autoscale.ConversationID]sighting, views []View, now time.Time) {
	for _, v := range views {
		for _, c := range v.Line.Conversations {
			id := autoscale.ConversationID(strconv.FormatUint(c.ID, 10))
			size := autoscale.Tokens(c.PromptTokens)
			at := now.Add(-time.Duration(c.SecondsSinceSeen * float64(time.Second)))
			if old, ok := known[id]; ok && size == old.size && at.Sub(old.at) < time.Second {
				continue
			}
			known[id] = sighting{size, at}
			t.Saw(id, size, at)
		}
	}
	for id, s := range known {
		// The gateways forget a conversation after half an hour, and
		// then so can this.
		if now.Sub(s.at) > time.Hour {
			delete(known, id)
		}
	}
}

// line adds up who is waiting at every gateway.
func line(views []View) (waiting int, longest time.Duration) {
	for _, v := range views {
		waiting += v.Line.Waiting
		longest = max(longest, time.Duration(v.Line.LongestWaitSeconds*float64(time.Second)))
	}
	return waiting, longest
}

// urls maps each server to where it listens.
func urls(servers []seen) map[core.ServerID]string {
	out := make(map[core.ServerID]string, len(servers))
	for _, s := range servers {
		out[s.ID] = s.url
	}
	return out
}
