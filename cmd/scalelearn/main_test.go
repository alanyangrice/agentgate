package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/learn"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// made builds a result with one tuning sum for each of the given ways.
func made(ws []way, tune []sum) *result {
	return &result{ways: ws, tune: tune, test: tune}
}

func people(dollars, first float64) sum {
	return sum{dollars: dollars, people: 100, peopleFirst: first * 100}
}

func TestTheDialGoesToTheCheapestPositionThatIsNoSlowerThanToday(t *testing.T) {
	ws := []way{
		{kind: clock, dial: today},
		{kind: model, dial: "bar 0.2"}, {kind: model, dial: "bar 0.4"}, {kind: model, dial: "bar 0.6"}, {kind: model, dial: "bar 0.8"},
	}
	r := made(ws, []sum{
		people(100, 10),
		people(130, 4),    // faster and dearer
		people(95, 9.9),   // cheaper and no slower: this one
		people(90, 10.15), // cheaper still, and within the slack of 2%
		people(60, 14),    // cheapest and too slow
	})
	if got := ws[r.chosen(model)].dial; got != "bar 0.6" {
		t.Errorf("chose %s, want bar 0.6: the cheapest that is within 2%% of today's wait", got)
	}
	// One hundredth of a second over the slack, and it is out.
	r.tune[3] = people(90, 10.21)
	if got := ws[r.chosen(model)].dial; got != "bar 0.4" {
		t.Errorf("chose %s, want bar 0.4 once bar 0.6 is slower than the slack allows", got)
	}
}

func TestADialThatIsSlowerEverywhereGoesToItsLeastSlowPosition(t *testing.T) {
	ws := []way{{kind: clock, dial: today}, {kind: truth, dial: "1m"}, {kind: truth, dial: "5m"}, {kind: truth, dial: "9m"}}
	r := made(ws, []sum{people(100, 10), people(50, 30), people(70, 12), people(60, 20)})
	if got := ws[r.chosen(truth)].dial; got != "5m" {
		t.Errorf("chose %s, want 5m: none is as fast as today, and it is the nearest", got)
	}
}

func TestBothThePeopleAndTheSwarmMustBeNoSlower(t *testing.T) {
	both := func(dollars, first, took float64) sum {
		return sum{dollars: dollars, people: 10, peopleFirst: first * 10, swarm: 1000, swarmTime: took * 1000}
	}
	ws := []way{{kind: clock, dial: today}, {kind: model, dial: "a"}, {kind: model, dial: "b"}, {kind: model, dial: "c"}}
	r := made(ws, []sum{both(100, 10, 20), both(80, 10, 23), both(85, 25, 20), both(95, 10, 20)})
	if got := ws[r.chosen(model)].dial; got != "c" {
		t.Errorf("chose %s, want c: a slows the swarm and b slows the people", got)
	}
}

func TestCostAtATimeIsReadOffTheLineBetweenTwoPositions(t *testing.T) {
	points := [][2]float64{{4, 180}, {12, 100}, {8, 120}} // seconds, dollars
	for at, want := range map[float64]float64{10: 110, 8: 120, 5: 165} {
		if got, ok := costAt(points, at); !ok || math.Abs(got-want) > 1e-9 {
			t.Errorf("at %v s: $%v (found %v), want $%v", at, got, ok, want)
		}
	}
	for _, at := range []float64{3, 13} {
		if got, ok := costAt(points, at); ok {
			t.Errorf("at %v s, outside what the dial covers, a cost of $%v was read", at, got)
		}
	}
}

func TestEveryWayHasTodaysClockAndAScoreOfDialPositions(t *testing.T) {
	positions := map[kind]int{}
	todays := 0
	for _, w := range ways() {
		positions[w.kind]++
		if w.kind == clock && w.dial == today {
			todays++
		}
	}
	if todays != 1 {
		t.Errorf("today's clock is among the ways %d times, want once", todays)
	}
	for _, k := range kinds {
		if positions[k] < 9 {
			t.Errorf("%s has %d positions, want at least nine so that no way is compared at a bad one", k, positions[k])
		}
	}
}

// The chart is read back the way a reader's eye reads it: from the numbers
// along the axes to where a mark must be.
func TestTheChartPutsTodayWhereTheAxesSayItIs(t *testing.T) {
	ws := ways()
	r := &result{ways: ws, test: make([]sum, len(ws))}
	for i, w := range ws {
		r.test[i] = people(1200+float64(i)*17, 20-float64(i%11)*1.5)
		if w.kind == clock && w.dial == today {
			r.test[i] = people(1550, 8)
		}
	}
	picture := chart(r)
	// It is one well-formed picture.
	d := xml.NewDecoder(strings.NewReader(picture))
	for {
		if _, err := d.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("the chart is not well-formed: %v", err)
		}
	}
	num := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	dollars := regexp.MustCompile(`<text x="([0-9.]+)" y="[0-9.]+" text-anchor="middle"[^>]*>\$([0-9]+)</text>`).FindAllStringSubmatch(picture, -1)
	seconds := regexp.MustCompile(`<text x="[0-9.]+" y="([0-9.]+)" text-anchor="end"[^>]*>([0-9]+) s</text>`).FindAllStringSubmatch(picture, -1)
	if len(dollars) < 2 || len(seconds) < 2 {
		t.Fatalf("the chart has %d numbers along the bottom and %d up the side", len(dollars), len(seconds))
	}
	x := func(d float64) float64 {
		a, b := dollars[0], dollars[len(dollars)-1]
		return num(a[1]) + (d-num(a[2]))*(num(b[1])-num(a[1]))/(num(b[2])-num(a[2]))
	}
	y := func(s float64) float64 {
		a, b := seconds[0], seconds[len(seconds)-1]
		return num(a[1]) - 4 + (s-num(a[2]))*(num(b[1])-num(a[1]))/(num(b[2])-num(a[2]))
	}
	ring := regexp.MustCompile(`<circle class="today" cx="([0-9.]+)" cy="([0-9.]+)"`).FindStringSubmatch(picture)
	if ring == nil {
		t.Fatal("today's clock is not marked")
	}
	if math.Abs(num(ring[1])-x(1550)) > 1 || math.Abs(num(ring[2])-y(8)) > 1 {
		t.Errorf("today is drawn at (%s, %s), and the axes put $1550 and 8 s at (%.1f, %.1f)", ring[1], ring[2], x(1550), y(8))
	}
	if got := strings.Count(picture, `<polyline class="way"`); got != len(drawn) {
		t.Errorf("%d lines, want one for each of the %d ways drawn", got, len(drawn))
	}
	// No mark is outside the axes.
	for _, c := range regexp.MustCompile(`<circle cx="([0-9.]+)" cy="([0-9.]+)"`).FindAllStringSubmatch(picture, -1) {
		if cx, cy := num(c[1]), num(c[2]); cx < left-1 || cx > right+1 || cy < top-1 || cy > bottom+1 {
			t.Errorf("a mark at (%v, %v) is outside the chart", cx, cy)
		}
	}
}

// The comparison is only fair while the runs a model learns from, the runs
// the dials are set on and the runs the result is read from stay apart.
func TestNoRunIsInTwoPartsOfASplit(t *testing.T) {
	parts := func(s *split) map[string][]run {
		return map[string][]run{"train": s.train, "tune": s.tune, "test": s.test}
	}
	apart := func(s *split) {
		where := map[string]string{}
		for part, runs := range parts(s) {
			if len(runs) == 0 {
				t.Errorf("%s: no runs to %s on", s.name, part)
			}
			for _, r := range runs {
				name := fmt.Sprintf("%s, seed %d", r.load.Name, r.seed)
				if was, ok := where[name]; ok && was != part {
					t.Errorf("%s: the run %s is in %s and in %s", s.name, name, was, part)
				}
				where[name] = part
			}
		}
	}
	folds := madeUp()
	if len(folds) != len(sim.Loads(1)) {
		t.Fatalf("%d folds, want one for each of the %d loads", len(folds), len(sim.Loads(1)))
	}
	for _, s := range folds {
		apart(s)
		for _, r := range append(append([]run{}, s.train...), s.tune...) {
			if r.load.Name == s.name {
				t.Fatalf("the load held out, %s, is among the runs the model or the dials are fitted to", s.name)
			}
		}
		for _, r := range s.test {
			if r.load.Name != s.name {
				t.Fatalf("the fold that holds out %s is measured on %s", s.name, r.load.Name)
			}
		}
	}
	apart(sameShapes())

	// Recorded: no conversation is in two of the windows, and each window
	// knows which day of the trace it begins on, for the day of the week.
	s := recorded(2)
	where := map[string]string{}
	for part, runs := range parts(s) {
		for _, r := range runs {
			for _, a := range r.load.Agents {
				if was, ok := where[a.Name]; ok {
					t.Fatalf("the conversation %s is in %s and in %s", a.Name, was, part)
				}
				where[a.Name] = part
			}
		}
	}
	for part, begins := range map[string]time.Duration{"train": 0, "tune": 60 * day, "test": 80 * day} {
		if got := sim.Start().Sub(parts(s)[part][0].zero); got != begins {
			t.Errorf("the %s days are said to begin %v into the trace, want %v", part, got, begins)
		}
	}
}

// builders is n agents that each send six requests four minutes apart.
func builders(n int) sim.Load {
	l := sim.Load{Name: "builders", Length: 3 * time.Hour}
	for i := range n {
		turns := make([]sim.Turn, 6)
		for j := range turns {
			turns[j] = sim.Turn{Prompt: autoscale.Tokens(10_000 + 2_000*j), Reply: 100, Pause: 4 * time.Minute}
		}
		l.Agents = append(l.Agents, sim.Agent{Name: fmt.Sprintf("builder-%02d", i), Start: time.Duration(i) * 97 * time.Second, Recorded: turns})
	}
	return l
}

// callers is n people who each ask one thing and never come back.
func callers(n int) sim.Load {
	l := sim.Load{Name: "callers", Length: time.Duration(n)*7*time.Minute + time.Hour}
	for i := range n {
		l.Agents = append(l.Agents, sim.Agent{
			Name: fmt.Sprintf("caller-%02d", i), Person: true, Start: time.Duration(i) * 7 * time.Minute,
			Recorded: []sim.Turn{{Prompt: 5_000, Reply: 100}},
		})
	}
	return l
}

// twice is one person who asks, and asks again twenty minutes later.
func twice() sim.Load {
	return sim.Load{Name: "twice", Length: 2 * time.Hour, Agents: []sim.Agent{{
		Name: "a", Person: true, Recorded: []sim.Turn{{Prompt: 10_000, Reply: 100, Pause: 20 * time.Minute}, {Prompt: 10_200, Reply: 100}},
	}}}
}

// One small split, made so that each of its three parts can be told from
// the others by what comes out: the training runs are agents that always
// come back, the tuning runs are five callers that never do, and the test
// run is one person with two requests.
func TestASplitIsTrainedTunedAndMeasuredOnItsOwnRuns(t *testing.T) {
	one := func(l sim.Load) []run { return []run{{load: l, seed: 1, zero: sim.Start()}} }
	b := newBench()
	res := b.try(&split{name: "builders first", train: one(builders(40)), tune: one(callers(5)), test: one(twice())}, 8*time.Minute)

	// Trained on the training runs: three minutes after a request, a
	// conversation is expected back, as every builder was.
	g := &learn.Guess{Model: res.model, Bar: 0.5, Zero: sim.Start()}
	g.Saw("x", 10_000, sim.Start())
	if got := g.Agents(sim.Start().Add(3 * time.Minute)); len(got) != 1 || got[0].ID != "x" {
		t.Errorf("three minutes after a request the model counts %v, want the conversation: it was trained on agents that pause four minutes", got)
	}
	// Scored on the tuning runs, where nobody came back.
	if res.back.N == 0 || res.back.Share != 0 {
		t.Errorf("the model was scored on %d examples of which %.0f%% came back, want some and none: the tuning runs are callers that never return", res.back.N, res.back.Share*100)
	}
	at := func(k kind, dial string) int {
		for i, w := range res.ways {
			if w.kind == k && w.dial == dial {
				return i
			}
		}
		t.Fatalf("no way %s %s", k, dial)
		return 0
	}
	// Every way is tuned on the five callers and measured on the two
	// requests of the test run.
	for i, w := range res.ways {
		if tuned, measured := res.tune[i].people+res.tune[i].swarm, res.test[i].people+res.test[i].swarm; tuned != 5 || measured != 2 {
			t.Fatalf("%s %s was tuned on %v requests and measured on %v, want the tuning runs' 5 and the test run's 2", w.kind, w.dial, tuned, measured)
		}
	}
	// The truth, thirty minutes ahead, lets the server go after the last
	// request. A clock of thirty minutes keeps it for thirty more.
	if truth, clock := res.test[at(truth, "30m0s")].dollars, res.test[at(clock, "30m0s")].dollars; truth >= clock {
		t.Errorf("the truth thirty minutes ahead cost $%.2f and a clock of thirty minutes $%.2f, want the truth cheaper", truth, clock)
	}
	// The model's rows are played with the model: at some position of its
	// dial it does what today's clock does not.
	differs := false
	for i, w := range res.ways {
		if w.kind == model && math.Abs(res.test[i].dollars-res.test[at(clock, today)].dollars) > 0.01 {
			differs = true
		}
	}
	if !differs {
		t.Error("at every bar the model cost what today's clock costs, as if no model had been given")
	}

	// A second split with another model, measured on the same run with the
	// same bench: its results are its own, not the first split's again.
	other := b.try(&split{name: "callers first", train: one(callers(40)), tune: one(callers(5)), test: one(twice())}, 8*time.Minute)
	same := true
	for i, w := range res.ways {
		if w.kind == model && res.test[i] != other.test[i] {
			same = false
		}
	}
	if same {
		t.Error("a model trained on callers that never return did exactly what one trained on agents that always do")
	}
}

// The table is read off the test runs, at the position the tuning runs
// chose. Here the tuning runs cost near $100 and rise along each dial, so
// every way's first position is chosen: it is 1% slower than the rest,
// which the slack allows. The test runs cost near $300, fall along each
// dial and are faster, so a choice made from them would be another one.
func TestTheReportReadsTheTestRunsAtThePositionTheTuningRunsChose(t *testing.T) {
	ws := ways()
	fold := func(name string) *result {
		r := &result{split: &split{name: name, test: []run{{seed: 1}}, tune: []run{{seed: 1}}}, ways: ws}
		for i := range ws {
			seconds := 10.0
			if i == 0 || ws[i].kind != ws[i-1].kind {
				seconds = 10.1
			}
			r.tune = append(r.tune, people(100+float64(i), seconds))
			r.test = append(r.test, people(300-float64(i), 9))
		}
		return r
	}
	rows := map[string]string{}
	for _, line := range strings.Split(report("a title", []*result{fold("one"), fold("two")}, false), "\n") {
		for _, k := range append([]kind{"today"}, kinds...) {
			if strings.HasPrefix(line, string(k)+" ") {
				// Only the row's own columns: the cost at today's
				// wait, which follows them, is another reading.
				rows[string(k)], _, _ = strings.Cut(line, "   at today's")
			}
		}
	}
	first := map[kind]int{}
	for i := len(ws) - 1; i >= 0; i-- {
		first[ws[i].kind] = i
		if ws[i].kind == clock && ws[i].dial == today {
			first["today"] = i
		}
	}
	for _, k := range append([]kind{"today"}, kinds...) {
		// Two folds, so the dollars shown are both folds' added up.
		want := fmt.Sprintf("$%.2f", 2*(300-float64(first[k])))
		if !strings.Contains(rows[string(k)], want) || !strings.Contains(rows[string(k)], "9.0 s") {
			t.Errorf("the row for %s is %q, want the test runs' %s and 9.0 s", k, rows[string(k)], want)
		}
	}
}
