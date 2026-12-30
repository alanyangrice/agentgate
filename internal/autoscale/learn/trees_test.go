package learn

import (
	"math"
	"math/rand"
	"reflect"
	"testing"
)

// planted makes rows of three numbers where the answer is yes when the
// first two are on the same side of their middles. Neither number says
// anything alone, and the third says nothing at all.
func planted(seed int64, n int) Examples {
	rng := rand.New(rand.NewSource(seed))
	var e Examples
	for range n {
		row := []float64{rng.Float64() * 10, rng.Float64() * 1000, rng.Float64()}
		e.Rows = append(e.Rows, row)
		e.Yes = append(e.Yes, (row[0] < 5) == (row[1] < 500))
	}
	return e
}

func TestTreesLearnARuleThatNeedsTwoNumbersTogether(t *testing.T) {
	trees := Grow(planted(1, 4000), DefaultGrowing)
	fresh := planted(2, 2000)
	right := 0
	for i, row := range fresh.Rows {
		if (trees.Chance(row) > 0.5) == fresh.Yes[i] {
			right++
		}
	}
	if share := float64(right) / float64(len(fresh.Rows)); share < 0.95 {
		t.Errorf("the trees are right on %.0f%% of rows they were not grown from, want at least 95%%", share*100)
	}
	if s := Judge(trees, fresh); s.Order < 0.98 || s.Loss > s.Base/2 {
		t.Errorf("scored %+v: want yes rows ranked over no rows, and half the surprise of a plain guess or less", s)
	}
	if trees.Used[2] > 0.05 {
		t.Errorf("the number that says nothing got %.0f%% of the credit", trees.Used[2]*100)
	}
}

// When the numbers say nothing, the honest answer is the plain share of
// yes. A model that answers 90% for a third-of-the-time event would keep
// every server for ever.
func TestTreesGiveThePlainShareWhenTheNumbersSayNothing(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	var e Examples
	for range 5000 {
		e.Rows = append(e.Rows, []float64{rng.Float64(), rng.Float64()})
		e.Yes = append(e.Yes, rng.Float64() < 0.3)
	}
	trees := Grow(e, DefaultGrowing)
	for range 200 {
		if p := trees.Chance([]float64{rng.Float64(), rng.Float64()}); math.Abs(p-0.3) > 0.1 {
			t.Fatalf("a chance of %.2f for an event that happens 30%% of the time whatever the numbers", p)
		}
	}
}

func TestTheSameExamplesGrowTheSameTrees(t *testing.T) {
	a, b := Grow(planted(1, 1000), DefaultGrowing), Grow(planted(1, 1000), DefaultGrowing)
	if !reflect.DeepEqual(a, b) {
		t.Error("two runs over the same examples grew different trees")
	}
}

func TestNoExamplesGrowATreeThatStillAnswers(t *testing.T) {
	if p := Grow(Examples{}, DefaultGrowing).Chance([]float64{1, 2}); p != 0.5 {
		t.Errorf("with nothing to learn from the chance is %v, want an even 0.5", p)
	}
}

func TestJudgeTellsAGoodGuessFromABlindOne(t *testing.T) {
	e := planted(4, 1000)
	blind := &Trees{} // answers 0.5 to everything
	if s := Judge(blind, e); math.Abs(s.Order-0.5) > 0.01 {
		t.Errorf("a blind guess puts yes over no %.2f of the time, want 0.5", s.Order)
	}
	// One question that is right about the first number and knows
	// nothing of the second: better than blind, far from perfect.
	half := &Trees{Trees: [][]Node{{{Feature: 0, Cut: 5, Below: 1}, {Feature: -1, Add: 0.1}, {Feature: -1, Add: -0.1}}}}
	if s := Judge(half, e); s.Order > 0.6 {
		t.Errorf("one number alone orders rows right %.2f of the time, and it should say nothing by itself", s.Order)
	}
}
