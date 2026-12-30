package learn

import (
	"math"
	"slices"
)

// Trees is a model that turns a row of numbers into a chance between 0 and
// 1. It is a sum of small decision trees, each grown to correct what the
// ones before it got wrong (gradient boosting, the method of XGBoost and
// LightGBM, in its plainest form). Trees were taken over a formula with
// weights because the numbers here are on wildly different scales and
// matter in combination: a pause of five minutes means one thing for an
// agent whose pauses have all been short and another for one that has
// paused that long before.
type Trees struct {
	// Start is the answer before any tree has spoken, as log-odds.
	Start float64
	Trees [][]Node
	// Used is how much each number helped while the trees were grown:
	// its share of all the error the questions removed.
	Used []float64
}

// Node is one question in a tree, or one answer at its end.
type Node struct {
	// Feature is which number the question is about, or -1 at an answer.
	Feature int
	// Below is where to go when the number is under Cut, and the other
	// rows go to Below+1.
	Cut   float64
	Below int
	// Add is what an answer adds to the log-odds.
	Add float64
}

// Chance is the model's answer for one row.
func (t *Trees) Chance(row []float64) float64 {
	sum := t.Start
	for _, tree := range t.Trees {
		n := 0
		for tree[n].Feature >= 0 {
			if row[tree[n].Feature] < tree[n].Cut {
				n = tree[n].Below
			} else {
				n = tree[n].Below + 1
			}
		}
		sum += tree[n].Add
	}
	return 1 / (1 + math.Exp(-sum))
}

// Growing is how the trees are grown. The zero value is replaced by
// DefaultGrowing.
type Growing struct {
	// Rounds is how many trees, Depth how many questions deep each is,
	// and Rate how much of each tree's correction is taken.
	Rounds, Depth int
	Rate          float64
	// Leaf is the fewest rows an answer may rest on. With fewer, a tree
	// learns single conversations by heart.
	Leaf int
}

// DefaultGrowing is small on purpose. There are a dozen numbers in a row
// and nothing subtle to find, and the model is read at every look for
// every quiet conversation. Larger settings were tried (60 rounds, depth 4,
// answers resting on 50 rows): they scored no better on days the trees
// were not grown from, and they answered 50% for an event that happens 30%
// of the time whatever the numbers say, which is learning noise by heart.
var DefaultGrowing = Growing{Rounds: 40, Depth: 3, Rate: 0.2, Leaf: 300}

// bins is how many steps each number is cut into before the trees are
// grown. A tree then asks only "is it below step k", which makes growing
// fast and loses nothing a dozen noisy numbers could tell.
const bins = 32

// Grow fits trees to examples. It reads no clock and draws
// nothing at random, so the same rows give the same trees.
func Grow(e Examples, g Growing) *Trees {
	rows, yes := e.Rows, e.Yes
	if g.Rounds == 0 {
		g = DefaultGrowing
	}
	n := len(rows)
	if n == 0 {
		return &Trees{}
	}
	width := len(rows[0])

	// Cut each number into steps with about as many rows in each.
	cuts := make([][]float64, width)
	step := make([][]uint8, width)
	for f := range width {
		col := make([]float64, n)
		for i := range rows {
			col[i] = rows[i][f]
		}
		sorted := slices.Clone(col)
		slices.Sort(sorted)
		for b := 1; b < bins; b++ {
			c := sorted[b*n/bins]
			if c > sorted[0] && (len(cuts[f]) == 0 || c > cuts[f][len(cuts[f])-1]) {
				cuts[f] = append(cuts[f], c)
			}
		}
		step[f] = make([]uint8, n)
		for i, v := range col {
			// The step of a value is how many cuts it is not below.
			k, _ := slices.BinarySearch(cuts[f], v)
			if k < len(cuts[f]) && cuts[f][k] == v {
				k++
			}
			step[f][i] = uint8(k)
		}
	}

	hits := 0
	for _, y := range yes {
		if y {
			hits++
		}
	}
	// Start from the share of rows that are yes, kept off 0 and 1.
	share := (float64(hits) + 1) / (float64(n) + 2)
	t := &Trees{Start: math.Log(share / (1 - share)), Used: make([]float64, width)}

	score := make([]float64, n) // log-odds so far, for each row
	for i := range score {
		score[i] = t.Start
	}
	grad := make([]float64, n)
	hess := make([]float64, n)
	at := make([]int, n) // the node each row is at while a tree grows
	for range g.Rounds {
		for i := range rows {
			p := 1 / (1 + math.Exp(-score[i]))
			y := 0.0
			if yes[i] {
				y = 1
			}
			grad[i], hess[i] = p-y, p*(1-p)
			at[i] = 0
		}
		tree := []Node{{Feature: -1}}
		level := []int{0}
		for depth := 0; depth < g.Depth && len(level) > 0; depth++ {
			// One pass over the rows fills, for every node of this
			// level and every number, how much error sits in each step.
			slot := map[int]int{}
			for i, node := range level {
				slot[node] = i
			}
			type sum struct {
				g, h float64
				n    int
			}
			hist := make([]sum, len(level)*width*bins)
			total := make([]sum, len(level))
			for i := range rows {
				s, ok := slot[at[i]]
				if !ok {
					continue
				}
				total[s].g += grad[i]
				total[s].h += hess[i]
				total[s].n++
				for f := range width {
					h := &hist[(s*width+f)*bins+int(step[f][i])]
					h.g += grad[i]
					h.h += hess[i]
					h.n++
				}
			}
			var next []int
			for s, node := range level {
				all := total[s]
				best, bestFeature, bestStep := 1e-9, -1, 0
				for f := range width {
					var left sum
					for k := 0; k < len(cuts[f]); k++ {
						h := hist[(s*width+f)*bins+k]
						left.g += h.g
						left.h += h.h
						left.n += h.n
						right := sum{all.g - left.g, all.h - left.h, all.n - left.n}
						if left.n < g.Leaf || right.n < g.Leaf {
							continue
						}
						gain := left.g*left.g/(left.h+1) + right.g*right.g/(right.h+1) - all.g*all.g/(all.h+1)
						if gain > best {
							best, bestFeature, bestStep = gain, f, k
						}
					}
				}
				if bestFeature < 0 {
					continue
				}
				t.Used[bestFeature] += best
				tree[node] = Node{Feature: bestFeature, Cut: cuts[bestFeature][bestStep], Below: len(tree)}
				tree = append(tree, Node{Feature: -1}, Node{Feature: -1})
				next = append(next, tree[node].Below, tree[node].Below+1)
			}
			for i := range rows {
				if q := tree[at[i]]; q.Feature >= 0 {
					if int(step[q.Feature][i]) <= indexOf(cuts[q.Feature], q.Cut) {
						at[i] = q.Below
					} else {
						at[i] = q.Below + 1
					}
				}
			}
			level = next
		}
		// Each answer is the step that most reduces the error of the
		// rows that reach it.
		type sum struct{ g, h float64 }
		ends := make([]sum, len(tree))
		for i := range rows {
			ends[at[i]].g += grad[i]
			ends[at[i]].h += hess[i]
		}
		for i := range tree {
			if tree[i].Feature < 0 {
				tree[i].Add = -g.Rate * ends[i].g / (ends[i].h + 1)
			}
		}
		for i := range rows {
			score[i] += tree[at[i]].Add
		}
		t.Trees = append(t.Trees, tree)
	}
	all := 0.0
	for _, u := range t.Used {
		all += u
	}
	for f := range t.Used {
		t.Used[f] /= max(all, 1e-12)
	}
	return t
}

func indexOf(cuts []float64, cut float64) int {
	i, _ := slices.BinarySearch(cuts, cut)
	return i
}

// surprise is how wrong a chance was about one answer: nothing for a sure
// right answer, and more without limit for a sure wrong one.
func surprise(p float64, yes bool) float64 {
	p = min(max(p, 1e-6), 1-1e-6)
	if yes {
		return -math.Log(p)
	}
	return -math.Log(1 - p)
}
