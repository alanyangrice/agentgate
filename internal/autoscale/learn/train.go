package learn

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Event is one prompt arriving at a gateway: whose, how big, and when.
type Event struct {
	ID   autoscale.ConversationID
	Size autoscale.Tokens
	At   time.Time
}

// Log is the prompts of one stretch of time, in the order they arrived. It
// is all the model is trained from, and a gateway could write one today.
type Log struct {
	Events []Event
	// End is when the log stops. A conversation that was quiet then may
	// have come back a minute later, and nothing in the log says.
	End time.Time
	// Zero is midnight of the log's first day, for the time of day.
	Zero time.Time
}

// Model is two sets of trees that answer the two questions the clock
// answers with one number.
type Model struct {
	// Soon is how far ahead both look.
	Soon time.Duration
	// Clock says the model was given the hour and the weekday.
	Clock bool
	// Back gives the chance that a conversation, quiet as it now is,
	// sends its next request within Soon.
	Back *Trees
	// New gives the chance that a conversation not seen lately sends
	// its first request within Soon.
	New *Trees
}

// The moments after a request at which the trainer asks "and now, is it
// coming back?". They are close together at first, where the answer
// changes fast, and further apart later.
var quietFor = func() []time.Duration {
	var out []time.Duration
	for d := 5 * time.Second; d < Longest; d = (d * 8 / 5).Round(time.Second) {
		out = append(out, d)
	}
	return out
}()

// every is how often the trainer asks whether a new conversation is about
// to begin.
const every = 30 * time.Second

// Examples is rows of numbers and the answer for each.
type Examples struct {
	Rows [][]float64
	Yes  []bool
}

// Learn makes the two sets of examples from logs: for quiet conversations
// and whether each came back within soon, and for moments and whether a
// new conversation began within soon. Each row holds only what was known
// at its moment. The answer is read from later in the log.
func Learn(logs []Log, soon time.Duration, clock bool) (back, fresh Examples) {
	for _, log := range logs {
		// What comes after each event: the same conversation's next
		// request, and whether the event began a conversation, which
		// is how the watch will see one it has forgotten.
		next := make([]time.Time, len(log.Events))
		begins := make([]bool, len(log.Events))
		last := map[autoscale.ConversationID]int{}
		for i, e := range log.Events {
			j, seen := last[e.ID]
			if seen {
				next[j] = e.At
			}
			begins[i] = !seen || e.At.Sub(log.Events[j].At) > Longest
			last[e.ID] = i
		}
		var started []time.Time
		for i, e := range log.Events {
			if begins[i] {
				started = append(started, e.At)
			}
		}

		type question struct {
			at    time.Time
			event int // the request it follows, or -1 when it is about everyone
			yes   bool
		}
		var ask []question
		for i, e := range log.Events {
			for _, quiet := range quietFor {
				at := e.At.Add(quiet)
				came := !next[i].IsZero()
				if came && !next[i].After(at) {
					break // it is back already
				}
				yes := came && !next[i].After(at.Add(soon))
				if !yes && at.Add(soon).After(log.End) {
					break // the log ends before the answer is known
				}
				ask = append(ask, question{at, i, yes})
			}
		}
		if len(log.Events) > 0 {
			s := 0
			for at := log.Events[0].At; !at.Add(soon).After(log.End); at = at.Add(every) {
				for s < len(started) && !started[s].After(at) {
					s++
				}
				ask = append(ask, question{at, -1, s < len(started) && !started[s].After(at.Add(soon))})
			}
		}
		slices.SortStableFunc(ask, func(a, b question) int { return a.at.Compare(b.at) })

		// Play the log through the watch and stop at each question.
		w := watch{clock: clock, zero: log.Zero}
		fed := 0
		for _, q := range ask {
			for fed < len(log.Events) && !log.Events[fed].At.After(q.at) {
				e := log.Events[fed]
				w.saw(e.ID, e.Size, e.At)
				fed++
			}
			w.forget(q.at)
			if q.event < 0 {
				fresh.Rows, fresh.Yes = append(fresh.Rows, w.all(q.at)), append(fresh.Yes, q.yes)
			} else if k := w.convs[log.Events[q.event].ID]; k != nil {
				back.Rows, back.Yes = append(back.Rows, w.conv(k, q.at)), append(back.Yes, q.yes)
			}
		}
	}
	return back, fresh
}

// most is the most examples the trees are grown from. More than this adds
// seconds and changes no answer.
const most = 300_000

// Train grows a model from logs.
func Train(logs []Log, soon time.Duration, clock bool) *Model {
	back, fresh := Learn(logs, soon, clock)
	return &Model{
		Soon: soon, Clock: clock,
		Back: Grow(thin(back, most), DefaultGrowing),
		New:  Grow(thin(fresh, most), DefaultGrowing),
	}
}

// thin keeps every k-th example so that no more than limit are left.
func thin(e Examples, limit int) Examples {
	k := (len(e.Rows) + limit - 1) / limit
	if k <= 1 {
		return e
	}
	var out Examples
	for i := 0; i < len(e.Rows); i += k {
		out.Rows, out.Yes = append(out.Rows, e.Rows[i]), append(out.Yes, e.Yes[i])
	}
	return out
}

// Score says how good a set of trees' chances are on examples they were
// not grown from. Loss is the average surprise (log loss, lower is
// better), and Base is what always answering the plain share of yes would
// score. Order is how often a yes row was given a higher chance than a no
// row (the area under the ROC curve: 0.5 is guessing, 1 is perfect).
type Score struct {
	N                 int
	Share             float64
	Loss, Base, Order float64
}

// Judge scores trees on examples.
func Judge(t *Trees, e Examples) Score {
	s := Score{N: len(e.Rows)}
	if s.N == 0 {
		return s
	}
	type guess struct {
		p   float64
		yes bool
	}
	guesses := make([]guess, s.N)
	hits := 0.0
	for i, row := range e.Rows {
		guesses[i] = guess{t.Chance(row), e.Yes[i]}
		if e.Yes[i] {
			hits++
		}
	}
	s.Share = hits / float64(s.N)
	for _, g := range guesses {
		s.Loss += surprise(g.p, g.yes) / float64(s.N)
		s.Base += surprise(s.Share, g.yes) / float64(s.N)
	}
	// Rank the rows by chance. The sum of the ranks of the yes rows
	// gives the share of yes-no pairs in the right order.
	slices.SortFunc(guesses, func(a, b guess) int { return cmp.Compare(a.p, b.p) })
	ranks := 0.0
	for i := 0; i < len(guesses); {
		j := i
		for j < len(guesses) && guesses[j].p == guesses[i].p {
			j++
		}
		for k := i; k < j; k++ {
			if guesses[k].yes {
				ranks += float64(i+j+1) / 2
			}
		}
		i = j
	}
	if no := float64(s.N) - hits; hits > 0 && no > 0 {
		s.Order = (ranks - hits*(hits+1)/2) / (hits * no)
	}
	return s
}

// Uses names the numbers a model's two sets of trees leaned on most, with
// each one's share.
func (m *Model) Uses(top int) (back, fresh []string) {
	return uses(m.Back, convFeatures, top), uses(m.New, allFeatures, top)
}

func uses(t *Trees, names []string, top int) []string {
	order := make([]int, len(t.Used))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(t.Used[b], t.Used[a]) })
	var out []string
	for _, f := range order[:min(top, len(order))] {
		out = append(out, fmt.Sprintf("%s (%.0f%%)", names[f], t.Used[f]*100))
	}
	return out
}
