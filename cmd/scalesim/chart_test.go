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

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// drawn is the chart read back the way a reader's eye reads it: where
// the axes put a number of dollars and of seconds, and where each mark is.
type drawn struct {
	t       *testing.T
	picture string
	// One axis number and the next, and how far apart they are drawn.
	dollar0, dollarX, perDollar float64
	second0, secondY, perSecond float64
}

func number(t *testing.T, s string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// read finds the scale from the numbers written along the two axes.
func read(t *testing.T, picture string) drawn {
	t.Helper()
	d := drawn{t: t, picture: picture}
	dollars := regexp.MustCompile(`<text x="([0-9.]+)" y="[0-9.]+" text-anchor="middle"[^>]*>\$([0-9]+)</text>`).FindAllStringSubmatch(picture, -1)
	seconds := regexp.MustCompile(`<text x="[0-9.]+" y="([0-9.]+)" text-anchor="end"[^>]*>([0-9]+) s</text>`).FindAllStringSubmatch(picture, -1)
	if len(dollars) < 2 || len(seconds) < 2 {
		t.Fatalf("the chart has %d numbers along the bottom and %d up the side", len(dollars), len(seconds))
	}
	first, last := dollars[0], dollars[len(dollars)-1]
	d.dollar0, d.dollarX = number(t, first[2]), number(t, first[1])
	d.perDollar = (number(t, last[1]) - d.dollarX) / (number(t, last[2]) - d.dollar0)
	first, last = seconds[0], seconds[len(seconds)-1]
	d.second0, d.secondY = number(t, first[2]), number(t, first[1])
	d.perSecond = (number(t, last[1]) - d.secondY) / (number(t, last[2]) - d.second0)
	if d.perDollar <= 0 || d.perSecond >= 0 {
		t.Errorf("more dollars must be further right and more seconds further up: %.2f and %.2f to the unit", d.perDollar, d.perSecond)
	}
	return d
}

// at checks that a mark sits where the axes put its dollars and seconds.
// A number up the side is written a few units below its grid line.
func (d drawn) at(what string, x, y, dollars, seconds float64) {
	d.t.Helper()
	wantX := d.dollarX + (dollars-d.dollar0)*d.perDollar
	wantY := d.secondY + (seconds-d.second0)*d.perSecond
	if math.Abs(x-wantX) > 1.5 || math.Abs(y-wantY) > 6 {
		d.t.Errorf("%s is drawn at %.1f, %.1f; by the axes $%.2f and %.1f s are at %.1f, %.1f", what, x, y, dollars, seconds, wantX, wantY)
	}
}

// circle finds the mark that carries a title, and returns where it is.
func (d drawn) circle(title string) (x, y float64) {
	d.t.Helper()
	m := regexp.MustCompile(`<circle[^>]* cx="([0-9.]+)" cy="([0-9.]+)"[^>]*><title>` + regexp.QuoteMeta(title) + `</title>`).FindStringSubmatch(d.picture)
	if m == nil {
		d.t.Fatalf("the chart has no point %q", title)
	}
	return number(d.t, m[1]), number(d.t, m[2])
}

func TestTheChartDrawsEveryRuleWhereTheTablesPutIt(t *testing.T) {
	m := sim.Default()
	picture := chart(m, 0, 1)

	// It is a picture a browser can draw.
	x := xml.NewDecoder(strings.NewReader(picture))
	for {
		if _, err := x.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("the chart is not well-formed: %v", err)
		}
	}
	d := read(t, picture)

	// One server always on costs its price for the thirty hours of the
	// loads, whatever the seed: 30 h at $3.36. This number does not come
	// from the code that draws.
	if p := measure(m, alone[0], autoscale.Balanced, 0, 1); alone[0].name != "always 1" || math.Abs(p.dollars-100.80) > 0.005 {
		t.Errorf("%s costs $%.2f, want always 1 at $100.80", alone[0].name, p.dollars)
	}

	// Every dialed rule has a point at each setting, at the cost and
	// time the tables give, and its line runs through all five in order.
	for _, r := range dialed {
		var through []string
		for _, dial := range autoscale.Settings {
			p := measure(m, r.candidate, dial, 0, 1)
			title := fmt.Sprintf("%s, %v: $%.2f, %.1f s", r.name, dial, p.dollars, p.seconds)
			cx, cy := d.circle(title)
			d.at(title, cx, cy, p.dollars, p.seconds)
			through = append(through, fmt.Sprintf("%.1f,%.1f", cx, cy))
			if r.name == "forecast" && dial == autoscale.Balanced {
				// The ring that says "the default" is round this one.
				if ring := fmt.Sprintf(`<circle class="default" cx="%.1f" cy="%.1f"`, cx, cy); !strings.Contains(picture, ring) {
					t.Errorf("the default's ring is not round the forecast at balanced: no %s", ring)
				}
				if words := fmt.Sprintf("the default: $%.0f, %.1f s", p.dollars, p.seconds); !strings.Contains(picture, words) {
					t.Errorf("the chart does not say %q", words)
				}
			}
		}
		if line := fmt.Sprintf(`<polyline points="%s" fill="none" stroke="%s"`, strings.Join(through, " "), r.color); !strings.Contains(picture, line) {
			t.Errorf("%s has no line through its five settings in order: no %s", r.name, line)
		}
		// The dial moves a rule: its cheapest setting costs less than
		// its fastest, and its requests do not take less time.
		cheap, fast := measure(m, r.candidate, autoscale.Cheapest, 0, 1), measure(m, r.candidate, autoscale.Fastest, 0, 1)
		if cheap.dollars >= fast.dollars || cheap.seconds < fast.seconds {
			t.Errorf("%s: cheapest is $%.2f and %.1f s, fastest $%.2f and %.1f s", r.name, cheap.dollars, cheap.seconds, fast.dollars, fast.seconds)
		}
	}

	// Each rule without a dial is a named grey point at its place, or,
	// when it costs too much to fit, a named line at its time.
	for _, c := range alone {
		p := measure(m, c, autoscale.Balanced, 0, 1)
		if p.dollars > most {
			line := regexp.MustCompile(`<line class="floor" x1="[0-9.]+" y1="([0-9.]+)"`).FindStringSubmatch(picture)
			if line == nil {
				t.Fatalf("%s is off the chart and has no line", c.name)
			}
			d.at(c.name+"'s line", d.dollarX, number(t, line[1]), d.dollar0, p.seconds)
			if want := fmt.Sprintf("%s: %.1f s for $%.0f", c.name, p.seconds, p.dollars); !strings.Contains(picture, want) {
				t.Errorf("the chart does not say %q", want)
			}
			continue
		}
		title := fmt.Sprintf("%s: $%.2f, %.1f s", c.name, p.dollars, p.seconds)
		cx, cy := d.circle(title)
		d.at(title, cx, cy, p.dollars, p.seconds)
		if !strings.Contains(picture, ">"+c.name+"</text>") {
			t.Errorf("the chart does not name %q beside its point", c.name)
		}
	}

	// It says on its face that it is a simulation.
	for _, words := range []string{"Simulated", "does not predict a bill"} {
		if !strings.Contains(picture, words) {
			t.Errorf("the chart does not say %q", words)
		}
	}
}
