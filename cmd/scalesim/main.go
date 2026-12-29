// Command scalesim compares scaling rules on simulated load and prints a
// table for each load. It starts no server and reads no network: the
// system is the model in internal/autoscale/sim, and the rules are the
// real ones in internal/autoscale.
//
//	go run ./cmd/scalesim                 every rule on every load
//	go run ./cmd/scalesim -load 3 -events  one load, with each server's changes
//	go run ./cmd/scalesim -clouds          only the table for two clouds
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// candidate is one row of the comparison: a rule and what it is run with.
type candidate struct {
	name string
	rule autoscale.Rule
	// min is the fewest servers it may keep.
	min int
	// fastest runs it at the fastest setting whatever -setting says.
	fastest bool
	// patient gives it the forecast's patience. The forecast keeps a
	// server for as long as a quiet agent still counts, and then for the
	// quiet period. A rule that does not count agents has only the quiet
	// period, so its quiet period is made as long as both together.
	// Without this, a comparison with the forecast measures how long each
	// rule holds an idle server and not how it decides.
	// The what-if rule counts agents as the forecast does and needs none.
	patient bool
}

var candidates = []candidate{
	{name: "always 1", rule: autoscale.Fixed(1)},
	{name: "always 3", rule: autoscale.Fixed(3)},
	{name: "react, 30 s limit", rule: autoscale.React{}, patient: true},
	{name: "react, 3 s limit", rule: autoscale.React{Dial: true}, fastest: true, patient: true},
	{name: "react, 3 s, short quiet", rule: autoscale.React{Dial: true}, fastest: true},
	{name: "forecast", rule: autoscale.Forecast{}},
	{name: "forecast with a spare", rule: autoscale.Forecast{Spare: true}},
	// What it costs never to make the first request wait for a start.
	{name: "forecast, never below 1", rule: autoscale.Forecast{}, min: 1},
	{name: "what-if", rule: autoscale.WhatIf{}},
	{name: "what-if, fastest", rule: autoscale.WhatIf{}, fastest: true},
}

// config is what the candidate is run with at one setting of the dial.
// A quiet period of zero means the model's own.
func (c candidate) config(m sim.Model, dial autoscale.Setting, quiet time.Duration) autoscale.Config {
	cfg := m.Config(dial)
	if quiet > 0 {
		cfg.Quiet = quiet
	}
	if c.fastest {
		cfg.Setting = autoscale.Fastest
	}
	if c.patient {
		cfg.Quiet += m.ActiveFor
	}
	limits, err := autoscale.NewLimits(c.min, autoscale.HardMax)
	if err != nil {
		panic(err)
	}
	cfg.Limits = limits
	return cfg
}

func main() {
	var (
		seeds   = flag.Int("seeds", 5, "how many seeds to average over")
		setting = flag.String("setting", "balanced", "cheapest, cheap, balanced, fast or fastest")
		only    = flag.String("load", "", "run only the load with this number")
		rules   = flag.String("rule", "", "run only rules whose name contains this")
		startup = flag.Duration("startup", 0, "how long a server takes to start (default: the model's)")
		quiet   = flag.Duration("quiet", 0, "the quiet period before a server is removed (default: the model's)")
		cache   = flag.Int("cache", 0, "tokens of conversation one server holds (default: the model's)")
		active  = flag.Duration("active", 0, "how long a quiet agent still counts for the forecast (default: the model's)")
		events  = flag.Bool("events", false, "print each server's changes for the first seed")
		clouds  = flag.Bool("clouds", false, "print only the two-cloud table")
		picture = flag.String("chart", "", "write the chart of cost against time to this file, and print nothing else")
	)
	flag.Parse()
	dial, err := autoscale.ParseSetting(*setting)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *clouds {
		twoClouds(*seeds, dial)
		return
	}
	m := sim.Default()
	if *startup > 0 {
		m.Startup = *startup
	}
	if *active > 0 {
		m.ActiveFor = *active
	}
	if *cache > 0 {
		m.Shape.Cache = autoscale.Tokens(*cache)
	}
	if *picture != "" {
		if err := os.WriteFile(*picture, []byte(chart(m, *quiet, *seeds)), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	var total []row
	for i := range sim.Loads(1) {
		name := sim.Loads(1)[i].Name
		if *only != "" && strings.Fields(name)[0] != *only {
			continue
		}
		fmt.Printf("\n%s\n%s\n", name, header)
		n := 0
		for _, c := range candidates {
			if !strings.Contains(c.name, *rules) {
				continue
			}
			cfg := c.config(m, dial, *quiet)
			var r row
			for seed := 1; seed <= *seeds; seed++ {
				res := sim.Run(m, cfg, c.rule, sim.Loads(int64(seed))[i])
				r.add(res)
				if *events && seed == 1 {
					for _, e := range res.Events {
						fmt.Printf("  %-24s %8v  %s %-8v %s\n", c.name, e.At, e.Server, e.State, e.Why)
					}
				}
			}
			fmt.Println(r.line(c.name, *seeds))
			if len(total) <= n {
				total = append(total, row{})
			}
			total[n].merge(r)
			n++
		}
	}

	if *only != "" {
		return
	}
	fmt.Printf("\nall loads together\n%s\n", header)
	n := 0
	for _, c := range candidates {
		if strings.Contains(c.name, *rules) {
			fmt.Println(total[n].line(c.name, *seeds))
			n++
		}
	}
	if *rules == "" {
		twoClouds(*seeds, dial)
	}
}

// columns is the layout of one line of a table.
const columns = "%-26s %8s %9s %10s %12s %11s %10s %11s %13s %7s %6s %4s"

var header = fmt.Sprintf(columns, "rule", "dollars", "finished", "unfinished",
	"person first", "(worst p95)", "swarm wait", "(worst p95)", "swarm request", "reread", "starts", "cut")

// row adds up runs. Times are weighted by the number of requests, so that
// a mean over seeds and loads is a mean over requests.
type row struct {
	dollars              float64
	done                 time.Duration
	unfinished           int
	person, swarm        float64 // requests
	personFirst          float64 // sums of seconds
	personP95, swarmP95  float64 // worst p95 seen
	swarmWait, swarmTime float64
	reread               float64
	starts, cut          int
}

func (r *row) add(res sim.Result) {
	r.dollars += res.Dollars
	r.done += res.Done
	r.unfinished += res.Unfinished
	r.person += float64(res.Person.N)
	r.swarm += float64(res.Swarm.N)
	r.personFirst += res.Person.FirstMean * float64(res.Person.N)
	r.swarmWait += res.Swarm.WaitMean * float64(res.Swarm.N)
	r.swarmTime += res.Swarm.Total * float64(res.Swarm.N)
	r.personP95 = max(r.personP95, res.Person.FirstP95)
	r.swarmP95 = max(r.swarmP95, res.Swarm.WaitP95)
	r.reread += float64(res.Reread)
	r.starts += res.Starts
	r.cut += res.Cut
}

func (r *row) merge(o row) {
	r.dollars += o.dollars
	r.done += o.done
	r.unfinished += o.unfinished
	r.person += o.person
	r.swarm += o.swarm
	r.personFirst += o.personFirst
	r.swarmWait += o.swarmWait
	r.swarmTime += o.swarmTime
	r.personP95 = max(r.personP95, o.personP95)
	r.swarmP95 = max(r.swarmP95, o.swarmP95)
	r.reread += o.reread
	r.starts += o.starts
	r.cut += o.cut
}

func (r row) line(name string, seeds int) string {
	per := func(sum, n float64) float64 {
		if n == 0 {
			return 0
		}
		return sum / n
	}
	s := float64(seeds)
	seconds := func(v float64) string { return fmt.Sprintf("%.1f s", v) }
	return fmt.Sprintf(columns, name,
		fmt.Sprintf("$%.2f", r.dollars/s),
		(r.done / time.Duration(seeds)).Round(time.Minute).String(),
		fmt.Sprint(r.unfinished),
		seconds(per(r.personFirst, r.person)), seconds(r.personP95),
		seconds(per(r.swarmWait, r.swarm)), seconds(r.swarmP95), seconds(per(r.swarmTime, r.swarm)),
		fmt.Sprintf("%.0fM", r.reread/s/1e6),
		fmt.Sprintf("%.1f", float64(r.starts)/s),
		fmt.Sprint(r.cut))
}
