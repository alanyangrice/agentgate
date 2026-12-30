package main

import (
	"fmt"
	"math"
	"strings"
)

// The chart is the recorded conversations' test days: what each way of
// counting quiet conversations costs, against how long a person waits for
// a first token. Each way is a line through the positions of its dial.

// drawn is the ways on the chart, with the colour of each line.
var drawn = []struct {
	kind  kind
	name  string
	color string
}{
	{truthAll, "the truth, new conversations too", "#b0b0b0"},
	{truth, "the truth about who comes back", "#00b894"},
	{clock, "the clock", "#257de0"},
	{model, "the model", "#f47230"},
}

const (
	width, height            = 860.0, 566.0
	left, right, top, bottom = 64.0, 836.0, 84.0, 440.0
	ink, faint, grid         = "#191919", "#666666", "#e6e6e6"
)

// chart draws one split's test runs as SVG.
func chart(r *result) string {
	type spot struct{ dollars, seconds float64 }
	lines := map[kind][]spot{}
	fewest, most, longest := math.Inf(1), 0.0, 0.0
	var now spot
	for i, w := range r.ways {
		p := spot{r.test[i].dollars, r.test[i].first()}
		lines[w.kind] = append(lines[w.kind], p)
		fewest, most, longest = min(fewest, p.dollars), max(most, p.dollars), max(longest, p.seconds)
		if w.kind == clock && w.dial == today {
			now = p
		}
	}
	// Round the edges out to whole steps.
	fewest, most = math.Floor(fewest/100)*100, math.Ceil(most/100)*100
	longest = math.Ceil(longest/5) * 5
	x := func(p spot) float64 { return left + (p.dollars-fewest)/(most-fewest)*(right-left) }
	y := func(p spot) float64 { return bottom - p.seconds/longest*(bottom-top) }

	var b strings.Builder
	text := func(x, y float64, anchor, color string, size int, words string) {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="%s" font-size="%d">%s</text>`+"\n", x, y, anchor, color, size, words)
	}
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" font-family="system-ui, -apple-system, 'Segoe UI', sans-serif">`+"\n", width, height)
	// Its own white ground, so that it reads the same on a dark page.
	fmt.Fprintf(&b, `<rect width="%.0f" height="%.0f" fill="#ffffff"/>`+"\n", width, height)
	text(left, 30, "start", ink, 17, "Counting quiet conversations by a clock, by a trained model, and by the truth")
	text(left, 52, "start", faint, 13, "Simulated servers, real conversations: 30 days of BurstGPT that the model was not trained on. Lower and further left is better.")
	for seconds := 0.0; seconds <= longest; seconds += 5 {
		at := y(spot{fewest, seconds})
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`+"\n", left, at, right, at, grid)
		text(left-8, at+4, "end", faint, 12, fmt.Sprintf("%.0f s", seconds))
	}
	for dollars := fewest; dollars <= most; dollars += 100 {
		at := x(spot{dollars, 0})
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`+"\n", at, bottom, at, bottom+5, faint)
		text(at, bottom+20, "middle", faint, 12, fmt.Sprintf("$%.0f", dollars))
	}
	text((left+right)/2, bottom+42, "middle", faint, 13, "Cost of the servers over the 30 days")
	text(left-48, top-12, "start", faint, 13, "A person's wait for the first token (mean)")

	for i, d := range drawn {
		var path []string
		for _, p := range lines[d.kind] {
			path = append(path, fmt.Sprintf("%.1f,%.1f", x(p), y(p)))
		}
		fmt.Fprintf(&b, `<polyline class="way" points="%s" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round"/>`+"\n", strings.Join(path, " "), d.color)
		for j, p := range lines[d.kind] {
			var dial string
			n := 0
			for _, w := range r.ways {
				if w.kind == d.kind {
					if n == j {
						dial = w.dial
					}
					n++
				}
			}
			fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="4" fill="%s" stroke="#ffffff" stroke-width="1.5"><title>%s, %s: $%.0f, %.1f s</title></circle>`+"\n",
				x(p), y(p), d.color, d.name, dial, p.dollars, p.seconds)
		}
		// The key, top right, in the order of the lines from the left.
		at := top + 8 + float64(i)*20
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2"/>`+"\n", right-330, at-4, right-306, at-4, d.color)
		text(right-298, at, "start", ink, 13, d.name)
	}
	fmt.Fprintf(&b, `<circle class="today" cx="%.1f" cy="%.1f" r="8.5" fill="none" stroke="%s" stroke-width="1.5"/>`+"\n", x(now), y(now), ink)
	text(x(now)+14, y(now)-10, "start", ink, 13, fmt.Sprintf("today, a clock of ten minutes: $%.0f, %.1f s", now.dollars, now.seconds))

	text(left, height-48, "start", faint, 12, "Each line is one way at every position of its dial. The clock runs from 1 to 30 minutes, the model from a bar of 0.8 down to 0.03.")
	text(left, height-30, "start", faint, 12, "The two lines of the truth can only be drawn in a simulator. They show how much there is to gain, not something to build.")
	text(left, height-12, "start", faint, 12, "The servers are simulated with unmeasured GPU speeds: the picture ranks the ways, it does not predict a bill.")
	b.WriteString("</svg>\n")
	return b.String()
}
