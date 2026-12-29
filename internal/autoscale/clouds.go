package autoscale

import (
	"cmp"
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// This file is about servers that run in more than one cloud, such as AWS
// and Azure. Each server belongs to one cloud for good. The clouds differ in
// what a server costs and in how long one takes to start, and on any day
// one of them may have no machine to give.
//
// Three rules follow, and Reconcile applies them all:
//
//   - A server is started in the cheapest cloud that is open. A cloud that
//     is closed is passed over, so when AWS has no GPUs the next start goes
//     to Azure at once. A server is started in a closed cloud only when
//     no open cloud has one to give and no server is on at all.
//   - The first server to go is the one that costs the most.
//   - A server left running in a dear cloud is moved back when a cheaper
//     cloud opens again: one server is started in the cheaper cloud, and
//     the dear one is drained once that one is ready. The replacement is
//     started only when Decide would take a spare server away at its next
//     look (Decision.Spare), or both would stay on.
//
// docs/autoscaling.md has the reasons and the measurements.

// Cloud is what is known about one place servers run in.
type Cloud struct {
	// PricePerHour is what one running server costs there.
	PricePerHour Dollars
	// Startup is how long a server there is expected to take to start,
	// until some starts have been timed.
	Startup time.Duration
}

// Price is what one server in that cloud costs for an hour. A cloud the
// config does not name costs PricePerHour, and so does a server that names
// no cloud.
func (c Config) Price(cloud core.CloudName) Dollars {
	if known, ok := c.Clouds[cloud]; ok {
		return known.PricePerHour
	}
	return c.PricePerHour
}

// startOrder sorts stopped servers into the order they would be started in:
// cheapest cloud first, then the cloud that starts sooner, then by name.
func startOrder(cfg Config, stopped []Server) {
	slices.SortStableFunc(stopped, func(a, b Server) int {
		return cmp.Or(
			cmp.Compare(cfg.Price(a.Cloud), cfg.Price(b.Cloud)),
			cmp.Compare(cfg.Clouds[a.Cloud].Startup, cfg.Clouds[b.Cloud].Startup),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

// toStart puts stopped servers in the order they are started in. Those in
// open clouds come first, as startOrder has them. Those in closed clouds
// come after, for the one case Reconcile starts a server there. Among
// closed clouds the one that failed longest ago comes first, so that when
// every cloud keeps failing they are tried in turn.
func toStart(cfg Config, stopped []Server) {
	startOrder(cfg, stopped)
	slices.SortStableFunc(stopped, func(a, b Server) int {
		switch {
		case !a.Closed && !b.Closed:
			return 0
		case !a.Closed:
			return -1
		case !b.Closed:
			return 1
		}
		return a.Tried.Compare(b.Tried)
	})
}

// Next is the server that would be started first if one more were wanted
// now. The caller uses it to tell a rule how long that start is expected to
// take. ok is false when no server is stopped.
func Next(cfg Config, servers []Server) (next Server, ok bool) {
	var stopped []Server
	for _, s := range servers {
		if s.State == Stopped {
			stopped = append(stopped, s)
		}
	}
	if len(stopped) == 0 {
		return Server{}, false
	}
	toStart(cfg, stopped)
	return stopped[0], true
}

// Closures remembers which clouds lately failed to give a server, so that
// the next start is tried somewhere else.
//
// A cloud is closed when a start there is refused, when a server started
// there never becomes ready, or when a server there that was serving can no
// longer be heard. Each of those can mean the cloud is out of machines or
// cut off, and trying it again at once would fail the same way while
// requests wait. So it is left alone for a while, and for twice as long
// after each further failure, up to maxClosure. The first server from it
// that becomes ready opens it for good.
//
// It reads no clock: every call is given the time. The zero value is ready
// to use.
type Closures struct {
	clouds map[core.CloudName]closure
}

type closure struct {
	until time.Time
	wait  time.Duration
	tried time.Time // when it last failed
}

// maxClosure is how many times the first wait a cloud is closed for at most.
const maxClosure = 32

// Failed closes the cloud from now. first is how long it stays closed the
// first time.
//
// A failure while the cloud is still closed does not close it for longer.
// It was tried then only because no other cloud had a server to give, and
// that can be at every look. Counted like the others, a few seconds of
// such tries would leave the cloud alone for half an hour after it has
// machines again.
func (c *Closures) Failed(cloud core.CloudName, now time.Time, first time.Duration) {
	if c.clouds == nil {
		c.clouds = map[core.CloudName]closure{}
	}
	old, ok := c.clouds[cloud]
	if ok && now.Before(old.until) {
		old.tried = now
		c.clouds[cloud] = old
		return
	}
	wait := first
	if ok {
		wait = min(2*old.wait, maxClosure*first)
	}
	c.clouds[cloud] = closure{until: now.Add(wait), wait: wait, tried: now}
}

// Worked records that the cloud gave a server that became ready.
func (c *Closures) Worked(cloud core.CloudName) { delete(c.clouds, cloud) }

// Closed reports whether the cloud is to be passed over at this moment.
func (c *Closures) Closed(cloud core.CloudName, now time.Time) bool {
	return now.Before(c.clouds[cloud].until)
}

// Until is when the cloud may be tried again. It is the zero time for a
// cloud that never failed, or that has worked since.
func (c *Closures) Until(cloud core.CloudName) time.Time { return c.clouds[cloud].until }

// Tried is when the cloud last failed, and the zero time for a cloud that
// never failed, or that has worked since.
func (c *Closures) Tried(cloud core.CloudName) time.Time { return c.clouds[cloud].tried }

// Forget drops everything, for an autoscaler that hands over to another.
func (c *Closures) Forget() { c.clouds = nil }
