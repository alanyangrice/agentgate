package learn

import (
	"sort"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Longest is how long a conversation is remembered after its last request.
// Past it the conversation is forgotten, and no guess keeps it counted.
const Longest = 30 * time.Minute

// watch is what has been seen of each conversation and of all of them
// together. It is fed prompts as they arrive, in order, and gives the
// numbers a guess is made from. The same code feeds the model when it is
// trained from a log and when it is asked at a look, so the two cannot
// drift apart.
type watch struct {
	// clock says the times of day mean something: the log is a real
	// one, so the hour and the weekday are given to the model. In a
	// made-up load every run starts at midnight, and a model given the
	// hour would learn when the script ends instead of how agents behave.
	clock bool
	// zero is the moment that counts as midnight of the first day.
	zero time.Time

	convs    map[autoscale.ConversationID]*known
	requests []time.Time // every request of the last hour, oldest first
	fresh    []time.Time // the first request of every new conversation of the last hour
}

// known is what has been seen of one conversation.
type known struct {
	first, last    time.Time
	turns          int
	prompt, before autoscale.Tokens // its latest prompt, and the one before
	lastGap        time.Duration
	longestGap     time.Duration
	gaps           time.Duration // all its gaps added up
}

func (w *watch) saw(id autoscale.ConversationID, size autoscale.Tokens, at time.Time) {
	if w.convs == nil {
		w.convs = map[autoscale.ConversationID]*known{}
	}
	w.forget(at)
	w.requests = append(w.requests, at)
	k := w.convs[id]
	if k == nil {
		w.convs[id] = &known{first: at, last: at, turns: 1, prompt: size}
		w.fresh = append(w.fresh, at)
		return
	}
	gap := at.Sub(k.last)
	k.lastGap, k.longestGap, k.gaps = gap, max(k.longestGap, gap), k.gaps+gap
	k.before, k.prompt, k.last = k.prompt, size, at
	k.turns++
}

// forget drops what is too old to matter.
func (w *watch) forget(now time.Time) {
	for id, k := range w.convs {
		if now.Sub(k.last) > Longest {
			delete(w.convs, id)
		}
	}
	old := func(times []time.Time) []time.Time {
		i := 0
		for i < len(times) && now.Sub(times[i]) > time.Hour {
			i++
		}
		return times[i:]
	}
	w.requests, w.fresh = old(w.requests), old(w.fresh)
}

// within counts the times that are less than that long ago.
func within(times []time.Time, now time.Time, ago time.Duration) float64 {
	from := now.Add(-ago)
	return float64(len(times) - sort.Search(len(times), func(i int) bool { return times[i].After(from) }))
}

// Names of the numbers, in the order the two functions below give them.
var (
	convFeatures = []string{
		"seconds quiet", "requests so far", "size of its last prompt", "tokens its last request added",
		"its last pause", "its longest pause", "its average pause",
		"seconds quiet for each second of its longest pause", "seconds quiet for each second of its average pause",
		"seconds since its first request",
		"requests from anyone in the last minute", "requests from anyone in the last ten minutes",
		"hour of the day", "day of the week",
	}
	allFeatures = []string{
		"seconds since any request", "seconds since a new conversation began",
		"seconds between the last two new conversations",
		"seconds since a new conversation began, for each second between the last two",
		"new conversations in the last ten minutes", "new conversations in the last hour",
		"requests in the last ten minutes", "requests in the last hour", "conversations remembered",
		"hour of the day", "day of the week",
	}
)

// conv is the numbers for one conversation. A number that does not exist
// yet, such as the last pause of a conversation with one request, is -1.
//
// Two of them are the quiet time measured against the conversation's own
// pauses. Trees cannot divide, and "three times its longest pause" is the
// kind of thing that holds for an agent whose pauses are seconds and for
// one whose pauses are minutes.
func (w *watch) conv(k *known, now time.Time) []float64 {
	quiet := now.Sub(k.last).Seconds()
	row := []float64{
		quiet, float64(k.turns), float64(k.prompt), 0,
		-1, -1, -1, -1, -1, now.Sub(k.first).Seconds(),
		within(w.requests, now, time.Minute), within(w.requests, now, 10*time.Minute),
	}
	if k.turns > 1 {
		mean := k.gaps.Seconds() / float64(k.turns-1)
		row[3] = float64(k.prompt - k.before)
		row[4], row[5], row[6] = k.lastGap.Seconds(), k.longestGap.Seconds(), mean
		row[7], row[8] = quiet/max(k.longestGap.Seconds(), 1), quiet/max(mean, 1)
	}
	return append(row, w.time(now)...)
}

// all is the numbers for everything together: how lately requests and new
// conversations have been arriving.
func (w *watch) all(now time.Time) []float64 {
	since := func(times []time.Time) float64 {
		if len(times) == 0 {
			return time.Hour.Seconds()
		}
		return now.Sub(times[len(times)-1]).Seconds()
	}
	between, share := -1.0, -1.0
	if n := len(w.fresh); n > 1 {
		between = w.fresh[n-1].Sub(w.fresh[n-2]).Seconds()
		share = since(w.fresh) / max(between, 1)
	}
	row := []float64{
		since(w.requests), since(w.fresh), between, share,
		within(w.fresh, now, 10*time.Minute), float64(len(w.fresh)),
		within(w.requests, now, 10*time.Minute), float64(len(w.requests)), float64(len(w.convs)),
	}
	return append(row, w.time(now)...)
}

func (w *watch) time(now time.Time) []float64 {
	if !w.clock {
		return []float64{-1, -1}
	}
	since := now.Sub(w.zero)
	return []float64{float64(since%(24*time.Hour)) / float64(time.Hour), float64(since / (24 * time.Hour) % 7)}
}
