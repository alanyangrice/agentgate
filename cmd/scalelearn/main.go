// Command scalelearn runs the experiment of package learn: it trains a
// model to guess which quiet conversations are coming back, and compares
// an autoscaler that counts agents by that guess with the one that counts
// them by the clock. Everything runs in the simulator. It starts no server
// and reads no network.
//
//	go run ./cmd/scalelearn            the whole comparison, about three minutes
//	go run ./cmd/scalelearn -sweep     also every setting of every way, on the test loads
//	go run ./cmd/scalelearn -chart docs/autoscaling-ml.svg
//	                                   also draw the chart of the recorded conversations
//	go run ./cmd/scalelearn -import-burstgpt BurstGPT_without_fails_3.csv
//	                                   make the stored conversations again from the published file
//	go run ./cmd/scalelearn -mooncake toolagent_trace.jsonl
//	                                   say what Mooncake's trace holds (it is not stored here)
//
// docs/autoscaling-ml.md has what it found.
package main

import (
	"cmp"
	"flag"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/learn"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

const day = 24 * time.Hour

// run is one load, and the moment in it that counts as midnight of the
// first day of its recording.
type run struct {
	load sim.Load
	seed int
	zero time.Time
}

// split is one test of the model: the runs it is trained on, the runs
// every way's dial is set on, and the runs they are all measured on. No
// run is in two of the three.
type split struct {
	name  string
	clock bool // the loads are recordings, so the time of day means something
	train []run
	tune  []run
	test  []run
}

// way is one way of deciding which quiet conversations count, at one
// position of its dial.
type way struct {
	kind kind
	dial string
	// model says the way reads the split's model, so its results belong
	// to that split alone.
	model bool
	set   func(m sim.Model, model *learn.Model, zero time.Time) sim.Model
}

func minutes(list ...float64) []time.Duration {
	out := make([]time.Duration, len(list))
	for i, v := range list {
		out[i] = time.Duration(v * float64(time.Minute))
	}
	return out
}

// kind is a way of deciding, whatever its dial says.
type kind string

const (
	// clock counts a conversation for a fixed time after its last
	// request. It is what the autoscaler does, and today is its setting.
	clock kind = "clock"
	// ownPause counts it for a multiple of its own longest pause
	// (learn.OwnPause): a hand-written rule that learns nothing.
	ownPause kind = "own pause"
	// model counts it while the trained model gives it a good enough
	// chance of coming back (learn.Guess).
	model kind = "model"
	// truth counts it when its next request really is that close, which
	// only the simulator can know. It is the most any guess at who comes
	// back could gain.
	truth kind = "truth"
	// truthAll also sees conversations that have not begun. Nothing
	// outside a simulator can, and it is here as the far end of the scale.
	truthAll kind = "truth, new work too"
)

// kinds is the order the ways are printed in.
var kinds = []kind{clock, ownPause, model, truth, truthAll}

// ways is every way at every position of its dial. Each has about ten
// positions from cheap to fast, so that none is compared at a bad setting.
func ways() []way {
	var out []way
	for _, d := range minutes(1, 2, 3, 5, 7, 10, 15, 20, 30) {
		out = append(out, way{kind: clock, dial: d.String(), set: func(m sim.Model, _ *learn.Model, _ time.Time) sim.Model {
			m.ActiveFor = d
			return m
		}})
	}
	for _, k := range []float64{0.5, 1, 1.5, 2, 3, 4, 6, 8, 12} {
		out = append(out, way{kind: ownPause, dial: fmt.Sprintf("x%v", k), set: func(m sim.Model, _ *learn.Model, _ time.Time) sim.Model {
			m.Counter = func() sim.Counter { return &learn.OwnPause{Times: k} }
			return m
		}})
	}
	for _, bar := range []float64{0.03, 0.06, 0.1, 0.15, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8} {
		out = append(out, way{kind: model, dial: fmt.Sprintf("bar %v", bar), model: true, set: func(m sim.Model, model *learn.Model, zero time.Time) sim.Model {
			m.Counter = func() sim.Counter { return &learn.Guess{Model: model, Bar: bar, Zero: zero} }
			return m
		}})
	}
	for _, d := range minutes(1, 2, 3, 5, 8, 12, 15, 20, 30) {
		out = append(out, way{kind: truth, dial: d.String(), set: func(m sim.Model, _ *learn.Model, _ time.Time) sim.Model {
			m.Foresight = d
			return m
		}})
	}
	for _, d := range minutes(1, 2, 3, 5, 8, 12, 15, 20, 30) {
		out = append(out, way{kind: truthAll, dial: d.String(), set: func(m sim.Model, _ *learn.Model, _ time.Time) sim.Model {
			m.Foresight, m.Arrivals = d, true
			return m
		}})
	}
	return out
}

// today is the way the autoscaler counts now.
const today = "10m0s"

// sum adds up runs. Times are sums over requests, so that a mean over
// loads and seeds is a mean over requests.
type sum struct {
	dollars            float64
	people, swarm      float64 // requests
	peopleFirst        float64 // seconds to the first token, added up
	swarmTime          float64 // seconds from request to end of reply, added up
	reread             float64
	starts, unfinished int
	cut                int
}

func (s *sum) add(o sum) {
	s.dollars += o.dollars
	s.people += o.people
	s.swarm += o.swarm
	s.peopleFirst += o.peopleFirst
	s.swarmTime += o.swarmTime
	s.reread += o.reread
	s.starts += o.starts
	s.unfinished += o.unfinished
	s.cut += o.cut
}

func (s sum) first() float64 { return per(s.peopleFirst, s.people) }
func (s sum) took() float64  { return per(s.swarmTime, s.swarm) }

func per(total, n float64) float64 {
	if n == 0 {
		return 0
	}
	return total / n
}

// bench runs loads, several at once, and remembers what each gave.
type bench struct {
	m    sim.Model
	mu   sync.Mutex
	seen map[string]sum
	jobs chan func()
	wg   sync.WaitGroup
}

func newBench() *bench {
	b := &bench{m: sim.Default(), seen: map[string]sum{}, jobs: make(chan func())}
	for range runtime.NumCPU() {
		go func() {
			for job := range b.jobs {
				job()
				b.wg.Done()
			}
		}()
	}
	return b
}

func (b *bench) do(job func()) {
	b.wg.Add(1)
	b.jobs <- job
}

// measure plays the runs with one way and returns what each run found, in
// the order of the runs, once the workers have finished. A way
// that reads no model gives the same result in every split, so it is
// played once.
func (b *bench) measure(s *split, w way, model *learn.Model, runs []run) []sum {
	each := make([]sum, len(runs))
	for j, r := range runs {
		key := fmt.Sprintf("%s|%s|%s|%d", w.kind, w.dial, r.load.Name, r.seed)
		if w.model {
			key += "|" + s.name
		}
		b.do(func() {
			b.mu.Lock()
			got, ok := b.seen[key]
			b.mu.Unlock()
			if !ok {
				m := w.set(b.m, model, r.zero)
				res := sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, r.load)
				got = sum{
					dollars: res.Dollars,
					people:  float64(res.Person.N), peopleFirst: res.Person.FirstMean * float64(res.Person.N),
					swarm: float64(res.Swarm.N), swarmTime: res.Swarm.Total * float64(res.Swarm.N),
					reread: float64(res.Reread), starts: res.Starts, unfinished: res.Unfinished, cut: res.Cut,
				}
			}
			b.mu.Lock()
			b.seen[key] = got
			b.mu.Unlock()
			each[j] = got
		})
	}
	return each
}

// record plays the runs with the autoscaler as it is today and returns the
// prompts a gateway would have logged.
func (b *bench) record(runs []run) []learn.Log {
	logs := make([]learn.Log, len(runs))
	for i, r := range runs {
		b.do(func() {
			rec := &learn.Recorder{}
			m := b.m
			m.Counter = func() sim.Counter { return rec }
			sim.Run(m, m.Config(autoscale.Balanced), autoscale.Forecast{}, r.load)
			logs[i] = learn.Log{Events: rec.Events, End: sim.Start().Add(r.load.Length), Zero: r.zero}
		})
	}
	b.wg.Wait()
	return logs
}

// result is what one split found.
type result struct {
	split *split
	model *learn.Model
	// back and fresh score the model's two guesses on the tuning runs,
	// which it was not trained on.
	back, fresh learn.Score
	ways        []way
	tune, test  []sum // for each way
}

func (b *bench) try(s *split, soon time.Duration) *result {
	res := &result{split: s, ways: ways()}
	res.model = learn.Train(b.record(s.train), soon, s.clock)
	back, fresh := learn.Learn(b.record(s.tune), soon, s.clock)
	res.back, res.fresh = learn.Judge(res.model.Back, back), learn.Judge(res.model.New, fresh)
	res.tune, res.test = make([]sum, len(res.ways)), make([]sum, len(res.ways))
	tune, test := make([][]sum, len(res.ways)), make([][]sum, len(res.ways))
	for i, w := range res.ways {
		tune[i] = b.measure(s, w, res.model, s.tune)
		test[i] = b.measure(s, w, res.model, s.test)
	}
	b.wg.Wait()
	// Added up in the order of the runs and not the order they finished
	// in. A sum of fractions depends on its order in the last digit, and
	// two dial positions that tie must fall the same way every time.
	for i := range res.ways {
		for _, one := range tune[i] {
			res.tune[i].add(one)
		}
		for _, one := range test[i] {
			res.test[i].add(one)
		}
	}
	return res
}

// slack is how much slower than today a setting may be on the tuning runs
// and still be taken. Seeds of one load differ by more than this.
const slack = 1.02

// chosen is the position of a way's dial that the tuning runs pick: the
// cheapest at which neither a person's first token nor a swarm request
// took longer than they do today. If every position is slower, it is the
// one that is least so.
func (r *result) chosen(kind kind) int {
	var ref sum
	for i, w := range r.ways {
		if w.kind == clock && w.dial == today {
			ref = r.tune[i]
		}
	}
	worse := func(s sum) float64 {
		w := 0.0
		if ref.people > 0 {
			w = max(w, s.first()/max(ref.first(), 0.1))
		}
		if ref.swarm > 0 {
			w = max(w, s.took()/ref.took())
		}
		return w
	}
	best := -1
	for i, w := range r.ways {
		if w.kind != kind {
			continue
		}
		switch t := r.tune[i]; {
		case best < 0:
			best = i
		case worse(t) <= slack && (worse(r.tune[best]) > slack || t.dollars < r.tune[best].dollars):
			best = i
		case worse(t) > slack && worse(t) < worse(r.tune[best]):
			best = i
		}
	}
	return best
}

// The seeds of the made-up loads. The model is trained on the first, every
// dial is set on the second, and all are measured on the third, which are
// the seeds of docs/autoscaling.md.
var trainSeeds, tuneSeeds, testSeeds = []int{101, 102, 103}, []int{201, 202}, []int{1, 2, 3, 4, 5}

// loads is the scaling comparison's ten loads with those seeds, leaving
// out the loads keep says no to.
func loads(seeds []int, keep func(load int) bool) []run {
	var out []run
	for _, seed := range seeds {
		for i, l := range sim.Loads(int64(seed)) {
			if keep(i) {
				out = append(out, run{load: l, seed: seed, zero: sim.Start()})
			}
		}
	}
	return out
}

// madeUp is the ten loads, each held out in turn: the model is trained on
// the other nine, every dial is set on the other nine, and all are
// measured on the tenth, a load of a shape nothing was fitted to.
func madeUp() []*split {
	var out []*split
	for held, l := range sim.Loads(1) {
		others := func(i int) bool { return i != held }
		out = append(out, &split{
			name:  l.Name,
			train: loads(trainSeeds, others), tune: loads(tuneSeeds, others),
			test: loads(testSeeds, func(i int) bool { return i == held }),
		})
	}
	return out
}

// sameShapes is the same ten loads with nothing held out but the seeds:
// the model has seen every shape of load it is tested on.
func sameShapes() *split {
	all := func(int) bool { return true }
	return &split{name: "all ten shapes", train: loads(trainSeeds, all), tune: loads(tuneSeeds, all), test: loads(testSeeds, all)}
}

// recorded is BurstGPT's conversations, one session in every `every` of
// the stored ones, split by time as a model in use would be: trained on
// the first sixty days, dials set on the next twenty, measured on the
// last thirty.
func recorded(every int) *split {
	convs := learn.Every(learn.BurstGPT(), every)
	part := func(name string, from, until time.Duration) []run {
		return []run{{load: learn.Replay(name, convs, from, until, true), zero: sim.Start().Add(-from)}}
	}
	return &split{
		name:  fmt.Sprintf("BurstGPT, one session in %d", every*learn.BurstGPTKept),
		clock: true,
		train: part("days 1 to 60", 0, 60*day),
		tune:  part("days 61 to 80", 60*day, 80*day),
		test:  part("days 81 to 110", 80*day, 110*day),
	}
}

func main() {
	var (
		imp      = flag.String("import-burstgpt", "", "make the stored conversations again from this copy of BurstGPT_without_fails_3.csv, and do nothing else")
		mooncake = flag.String("mooncake", "", "say what a copy of Mooncake's toolagent_trace.jsonl or conversation_trace.jsonl holds, and do nothing else")
		sweep    = flag.Bool("sweep", false, "also print every way at every position of its dial, on the test loads")
		soon     = flag.Duration("soon", 8*time.Minute, "how far ahead the model guesses")
		thin     = flag.Int("thin", 2, "replay one in this many of the stored BurstGPT sessions")
		only     = flag.String("only", "", "made-up or recorded: run only those loads")
		picture  = flag.String("chart", "", "also write the chart of the recorded conversations to this file")
	)
	flag.Parse()
	if *mooncake != "" {
		if err := describeMooncake(*mooncake); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *imp != "" {
		if err := importBurstGPT(*imp, "internal/autoscale/learn/data/burstgpt.csv.gz"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	b := newBench()

	if strings.Contains("made-up", *only) {
		var folds []*result
		for _, s := range madeUp() {
			folds = append(folds, b.try(s, *soon))
		}
		fmt.Print(report("Made-up loads, each held out in turn: the model never saw a load of the shape it is tested on", folds, *sweep))
		fmt.Print(report("Made-up loads, every shape seen in training: only the seeds are new", []*result{b.try(sameShapes(), *soon)}, *sweep))
	}
	if strings.Contains("recorded", *only) {
		res := b.try(recorded(*thin), *soon)
		fmt.Print(report("Recorded conversations: trained on days 1 to 60, dials set on days 61 to 80, tested on days 81 to 110", []*result{res}, *sweep))
		if *picture != "" {
			if err := os.WriteFile(*picture, []byte(chart(res)), 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
}

const columns = "%-20s %-18s %9s %13s %14s %7s %7s %11s"

// report is one table, as text, for a group of splits, added up: today's clock,
// and each way with its dial where the tuning runs put it.
func report(title string, results []*result, sweep bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "\n%s\n", title)
	for _, r := range results {
		fmt.Fprintf(&out, "  model for %-26s coming back: %s   a new one: %s\n", r.split.name, score(r.back), score(r.fresh))
		if len(results) == 1 {
			back, fresh := r.model.Uses(4)
			fmt.Fprintf(&out, "  %-36s leans on: %s\n  %-36s leans on: %s\n", "coming back", strings.Join(back, ", "), "a new one", strings.Join(fresh, ", "))
		}
	}
	n := seeds(results)
	cells := func(kind kind, dial string, s sum) string {
		return fmt.Sprintf(columns, kind, dial, fmt.Sprintf("$%.2f", s.dollars/n),
			fmt.Sprintf("%.1f s", s.first()), fmt.Sprintf("%.1f s", s.took()),
			fmt.Sprintf("%.0fM", s.reread/n/1e6), fmt.Sprintf("%.1f", float64(s.starts)/n), fmt.Sprint(s.unfinished))
	}
	// total adds up one way's runs over the splits, each split at the
	// dial position it is asked for.
	total := func(pick func(r *result) int, runs func(r *result) []sum) (sum, map[string]int) {
		var all sum
		dials := map[string]int{}
		for _, r := range results {
			i := pick(r)
			all.add(runs(r)[i])
			dials[r.ways[i].dial]++
		}
		return all, dials
	}
	test := func(r *result) []sum { return r.test }
	tune := func(r *result) []sum { return r.tune }
	position := func(kind kind, dial string) func(r *result) int {
		return func(r *result) int {
			for i, w := range r.ways {
				if w.kind == kind && w.dial == dial {
					return i
				}
			}
			panic(fmt.Sprintf("no such way: %s %s", kind, dial))
		}
	}

	fmt.Fprintln(&out, fmt.Sprintf(columns, "way", "dial", "dollars", "person first", "swarm request", "reread", "starts", "unfinished"))
	now, _ := total(position(clock, today), test)
	fmt.Fprintln(&out, cells("today", today, now))
	for _, kind := range kinds {
		got, dials := total(func(r *result) int { return r.chosen(kind) }, test)
		line := cells(kind, picked(results, kind, dials), got)
		// With only people in the load there is one time to compare, and
		// the cost at today's speed can be read off the way's own dial.
		if now.swarm == 0 {
			var points [][2]float64
			for _, w := range results[0].ways {
				if w.kind == kind {
					s, _ := total(position(kind, w.dial), test)
					points = append(points, [2]float64{s.first(), s.dollars / n})
				}
			}
			if at, ok := costAt(points, now.first()); ok {
				line += fmt.Sprintf("   at today's %.1f s: $%.2f (%+.1f%%)", now.first(), at, (at/(now.dollars/n)-1)*100)
			}
		}
		fmt.Fprintln(&out, line)
	}
	if len(results) > 1 {
		fmt.Fprintln(&out, "  load by load on the test runs: today, then the model")
		for _, r := range results {
			i := r.chosen(model)
			now, got := r.test[position(clock, today)(r)], r.test[i]
			fmt.Fprintf(&out, "  %-26s $%6.2f %6.1f s %5.1f s    $%6.2f %6.1f s %5.1f s  (%s)\n", r.split.name,
				now.dollars/n, now.first(), now.took(), got.dollars/n, got.first(), got.took(), r.ways[i].dial)
		}
	}
	if !sweep {
		return out.String()
	}
	fmt.Fprintln(&out, "  every position of every dial: on the tuning runs, then on the test runs")
	tuned := 0.0
	seen := map[int]bool{}
	for _, r := range results[0].split.tune {
		seen[r.seed] = true
	}
	tuned = float64(len(seen))
	for _, w := range results[0].ways {
		a, _ := total(position(w.kind, w.dial), tune)
		b, _ := total(position(w.kind, w.dial), test)
		fmt.Fprintf(&out, "  %-20s %-9s $%8.2f %6.1f s %5.1f s    $%8.2f %6.1f s %5.1f s %4.0fM\n", w.kind, w.dial,
			a.dollars/tuned, a.first(), a.took(), b.dollars/n, b.first(), b.took(), b.reread/n/1e6)
	}
	return out.String()
}

// costAt reads the cost at a given time off points of (time, cost), by a
// straight line between the two points on either side. It reports false
// when the time is outside what the points cover.
func costAt(points [][2]float64, at float64) (float64, bool) {
	slices.SortFunc(points, func(a, b [2]float64) int { return cmp.Compare(a[0], b[0]) })
	for i := 1; i < len(points); i++ {
		a, b := points[i-1], points[i]
		if a[0] <= at && at <= b[0] {
			if b[0] == a[0] {
				return min(a[1], b[1]), true
			}
			return a[1] + (b[1]-a[1])*(at-a[0])/(b[0]-a[0]), true
		}
	}
	return 0, false
}

// seeds is how many seeds each load was run with, to print a mean.
func seeds(results []*result) float64 {
	n := map[int]bool{}
	for _, r := range results[0].split.test {
		n[r.seed] = true
	}
	return float64(len(n))
}

// picked names the dial positions the splits chose.
func picked(results []*result, kind kind, dials map[string]int) string {
	if len(dials) == 1 {
		for d := range dials {
			return d
		}
	}
	// Several folds chose differently: give the commonest and the count.
	best, n := "", 0
	for _, w := range results[0].ways {
		if w.kind == kind && dials[w.dial] > n {
			best, n = w.dial, dials[w.dial]
		}
	}
	return fmt.Sprintf("%s in %d of %d", best, n, len(results))
}

func score(s learn.Score) string {
	return fmt.Sprintf("%2.0f%% yes, in order %.2f, surprise %.3f (plain %.3f)", s.Share*100, s.Order, s.Loss, s.Base)
}
