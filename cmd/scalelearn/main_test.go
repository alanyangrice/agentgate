package main

import (
	"encoding/xml"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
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
