package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// The chart is the plan's exit test for autoscaling: what each rule
// costs against how long a swarm request takes, over all ten loads. A
// rule with a dial is a line through its five settings, from cheapest
// to fastest. A rule without one is a single point.

// dialed is the rules that the dial moves, with the colour of each line.
var dialed = []struct {
	candidate
	color string
}{
	{candidate{name: "what-if", rule: autoscale.WhatIf{}}, "#257de0"},
	{candidate{name: "react", rule: autoscale.React{Dial: true}, patient: true}, "#00b894"},
	{candidate{name: "forecast", rule: autoscale.Forecast{}}, "#f47230"},
}

// alone is the rules drawn as one point each, for reference. The one
// that costs too much to fit is drawn as a line at its time: with every
// server always on, it is the best time there is.
var alone = []candidate{
	{name: "always 1", rule: autoscale.Fixed(1)},
	{name: "always 3", rule: autoscale.Fixed(3)},
	{name: "forecast, never below 1", rule: autoscale.Forecast{}, min: 1},
	{name: "forecast with a spare", rule: autoscale.Forecast{Spare: true}},
}

// The picture's size, and the dollars and seconds its edges stand for.
const (
	width, height            = 860.0, 558.0
	left, right, top, bottom = 64.0, 836.0, 84.0, 440.0
	fewest, most             = 70.0, 160.0 // dollars
	shortest, longest        = 15.0, 40.0  // seconds
	ink, faint, grid         = "#191919", "#666666", "#e6e6e6"
)

// spot is one rule at one setting: its cost and how long a request takes.
type spot struct{ dollars, seconds float64 }

func (p spot) x() float64 { return left + (p.dollars-fewest)/(most-fewest)*(right-left) }
func (p spot) y() float64 { return bottom - (p.seconds-shortest)/(longest-shortest)*(bottom-top) }

// measure runs one candidate on every load and seed.
func measure(m sim.Model, c candidate, dial autoscale.Setting, quiet time.Duration, seeds int) spot {
	var r row
	for i := range sim.Loads(1) {
		for seed := 1; seed <= seeds; seed++ {
			r.add(sim.Run(m, c.config(m, dial, quiet), c.rule, sim.Loads(int64(seed))[i]))
		}
	}
	return spot{r.dollars / float64(seeds), r.swarmTime / r.swarm}
}

// chart draws the picture as SVG.
func chart(m sim.Model, quiet time.Duration, seeds int) string {
	var b strings.Builder
	text := func(x, y float64, anchor, color string, size int, words string) {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="%s" font-size="%d">%s</text>`+"\n", x, y, anchor, color, size, words)
	}
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" font-family="system-ui, -apple-system, 'Segoe UI', sans-serif">`+"\n", width, height)
	// Its own white ground, so that it reads the same on a dark page.
	fmt.Fprintf(&b, `<rect width="%.0f" height="%.0f" fill="#ffffff"/>`+"\n", width, height)
	text(left, 30, "start", ink, 17, "What each scaling rule costs, against how long a swarm request takes")
	text(left, 52, "start", faint, 13, fmt.Sprintf("Simulated: ten loads, thirty hours of work, mean of %d seeds, %.0f minutes to start a server. Lower and further left is better.", seeds, m.Startup.Minutes()))

	for seconds := shortest; seconds <= longest; seconds += 5 {
		y := spot{fewest, seconds}.y()
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`+"\n", left, y, right, y, grid)
		text(left-8, y+4, "end", faint, 12, fmt.Sprintf("%.0f s", seconds))
	}
	for dollars := fewest; dollars <= most; dollars += 10 {
		x := spot{dollars, shortest}.x()
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`+"\n", x, bottom, x, bottom+5, faint)
		text(x, bottom+20, "middle", faint, 12, fmt.Sprintf("$%.0f", dollars))
	}
	text((left+right)/2, bottom+42, "middle", faint, 13, "Cost of the servers over all ten loads")
	text(left-48, top-12, "start", faint, 13, "A swarm request, from sent to the end of its reply (mean)")

	// The single points first, so that the lines are drawn over them.
	for _, c := range alone {
		p := measure(m, c, autoscale.Balanced, quiet, seeds)
		if p.dollars > most {
			// Too far right to draw without squeezing everything else.
			fmt.Fprintf(&b, `<line class="floor" x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-dasharray="5 4"/>`+"\n", left, p.y(), right, p.y(), faint)
			text(right, p.y()+16, "end", faint, 12, fmt.Sprintf("%s: %.1f s for $%.0f, off the chart to the right", c.name, p.seconds, p.dollars))
			continue
		}
		fmt.Fprintf(&b, `<circle class="alone" cx="%.1f" cy="%.1f" r="4.5" fill="#8c8c8c" stroke="#ffffff" stroke-width="2"><title>%s: $%.2f, %.1f s</title></circle>`+"\n", p.x(), p.y(), c.name, p.dollars, p.seconds)
		// The name and the numbers on two short lines over the point,
		// so that no name reaches as far as the next point.
		// Near the top edge there is no room over the point, and the
		// two lines go to its right.
		x, y, anchor := p.x(), p.y()-26, "middle"
		if y < top+12 {
			x, y, anchor = p.x()+12, p.y()-3, "start"
		}
		text(x, y, anchor, faint, 12, c.name)
		text(x, y+15, anchor, faint, 12, fmt.Sprintf("$%.0f, %.1f s", p.dollars, p.seconds))
	}

	for _, d := range dialed {
		var spots []spot
		var path []string
		for _, dial := range autoscale.Settings {
			p := measure(m, d.candidate, dial, quiet, seeds)
			spots = append(spots, p)
			path = append(path, fmt.Sprintf("%.1f,%.1f", p.x(), p.y()))
		}
		fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round"/>`+"\n", strings.Join(path, " "), d.color)
		for i, p := range spots {
			fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="4.5" fill="%s" stroke="#ffffff" stroke-width="2"><title>%s, %v: $%.2f, %.1f s</title></circle>`+"\n",
				p.x(), p.y(), d.color, d.name, autoscale.Settings[i], p.dollars, p.seconds)
		}
		// Each line is named at the end that sits apart from the others:
		// the forecast at its fastest setting, the rest at their cheapest.
		first, last := spots[0], spots[len(spots)-1]
		if d.name == "forecast" {
			text(last.x(), last.y()-12, "middle", ink, 13, fmt.Sprintf("%s, fastest: $%.0f, %.1f s", d.name, last.dollars, last.seconds))
			mid := spots[autoscale.Balanced]
			fmt.Fprintf(&b, `<circle class="default" cx="%.1f" cy="%.1f" r="8.5" fill="none" stroke="%s" stroke-width="1.5"/>`+"\n", mid.x(), mid.y(), ink)
			text(mid.x(), mid.y()+44, "middle", ink, 13, fmt.Sprintf("the default: $%.0f, %.1f s", mid.dollars, mid.seconds))
			continue
		}
		text(first.x()+10, first.y()-10, "start", ink, 13, fmt.Sprintf("%s, cheapest: $%.0f, %.1f s", d.name, first.dollars, first.seconds))
	}
	text(left, height-48, "start", faint, 12, "Each line is one rule at the dial's five settings, from cheapest to fastest. Grey points are rules without a dial.")
	text(left, height-30, "start", faint, 12, "The dashed line is every server always on: the best time there is.")
	text(left, height-12, "start", faint, 12, "The servers are simulated with unmeasured GPU speeds: the picture ranks rules, it does not predict a bill.")
	b.WriteString("</svg>\n")
	return b.String()
}
