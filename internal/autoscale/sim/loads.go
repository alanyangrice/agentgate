package sim

import (
	"fmt"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Loads returns the ten loads every rule is compared on. Each one is hard
// on a different part of a scaling rule. They are generated, not recorded:
// recordings of real agent sessions do not exist yet, and replace these
// when they do.
//
// The agents are shaped like coding agents. A turn adds a tool's output to
// the prompt, the reply is short, and the agent is then quiet while its
// tool runs. A conversation starts with the shared instructions and grows
// by a few thousand tokens a turn.
func Loads(seed int64) []Load {
	const m = time.Minute
	return []Load{
		{
			// The baseline. Twenty conversations grow until one server
			// cannot hold them all, and stay there.
			Name:   "1 steady swarm",
			Agents: join(swarm(seed, 20, 0, m, 80), person(seed, 0, 60*m, 5*m)),
			Length: 2 * 60 * m,
		},
		{
			// The load arrives slowly, so the rule has every chance to
			// start a server in time.
			Name:   "2 ramp",
			Agents: swarm(seed, 20, 0, 30*m, 60),
			Length: 2 * 60 * m,
		},
		{
			// No warning at all, and nothing running.
			Name:   "3 burst from zero",
			Agents: join(swarm(seed, 20, 5*m, 5*m+10*time.Second, 45), person(seed, 5*m, 35*m, 5*m)),
			Length: 90 * m,
		},
		{
			// A burst on top of agents whose conversations are already
			// long, so two more servers are needed at once.
			Name: "4 burst on a busy server",
			Agents: join(
				each(swarm(seed, 8, 0, m, 70), func(a *Agent) { a.First = 100_000 }),
				each(swarm(seed+1, 20, 15*m, 15*m+10*time.Second, 45), func(a *Agent) { a.Name = "late-" + a.Name }),
			),
			Length: 2 * 60 * m,
		},
		{
			// Work, a short quiet, work again. A rule that lets a server
			// go in the quiet pays to start it again.
			Name: "5 on and off",
			Agents: join(each(swarm(seed, 20, 0, m, 110), func(a *Agent) {
				a.Off = [][2]time.Duration{{20 * m, 25 * m}, {45 * m, 50 * m}, {70 * m, 75 * m}}
			}), person(seed, 0, 100*m, 5*m)),
			Length: 3 * 60 * m,
		},
		{
			// Twice, every agent is quiet for 13 minutes while a long
			// tool runs, and then all of them come back. A rule that
			// counts only what is running sees an empty cluster.
			Name: "6 long tool pauses",
			Agents: each(swarm(seed, 15, 0, m, 70), func(a *Agent) {
				a.First = 60_000
				a.Off = [][2]time.Duration{{20 * m, 33 * m}, {50 * m, 63 * m}}
			}),
			Length: 2*60*m + 30*m,
		},
		{
			// One server holds these easily. The right answer is to
			// start one and leave it alone.
			Name: "7 few agents, growing",
			Agents: each(swarm(seed, 4, 0, m, 80), func(a *Agent) {
				a.Add, a.Limit = [2]autoscale.Tokens{8_000, 15_000}, 200_000
			}),
			Length: 2 * 60 * m,
		},
		{
			// One short question every half hour. Staying on costs
			// money, and starting costs the person minutes.
			Name:   "8 sparse questions",
			Agents: person(seed, 0, 4*60*m, 30*m),
			Length: 4*60*m + 30*m,
		},
		{
			// A day: questions in the morning, a swarm after lunch, and
			// a few questions in the evening.
			Name: "9 mixed day",
			Agents: join(
				person(seed, 0, 2*60*m, 10*m),
				swarm(seed, 20, 3*60*m, 3*60*m+5*m, 150),
				each(person(seed+1, 7*60*m, 8*60*m, 15*m), func(a *Agent) { a.Name = "evening-" + a.Name }),
			),
			Length: 8*60*m + 30*m,
		},
		{
			// Every agent finishes within a few minutes of the others,
			// with their conversations at their longest.
			Name:   "10 the swarm ends at once",
			Agents: swarm(seed, 20, 0, m, 50),
			Length: 2 * 60 * m,
		},
	}
}

// swarm is n background agents that start evenly between from and by and
// each send that many requests.
func swarm(seed int64, n int, from, by time.Duration, turns int) []Agent {
	out := make([]Agent, n)
	for i := range out {
		out[i] = Agent{
			Name:  fmt.Sprintf("agent-%02d", i+1),
			Start: from + (by-from)*time.Duration(i)/time.Duration(n),
			Turns: turns,
			First: 20_000,
			Limit: 150_000,
			Add:   [2]autoscale.Tokens{2_000, 6_000},
			Reply: [2]autoscale.Tokens{300, 1_500},
			Pause: [2]time.Duration{5 * time.Second, 40 * time.Second},
			Seed:  seed*1000 + int64(i),
		}
	}
	return out
}

// person is someone asking a short new question every so often. Each
// question is its own conversation of one to three turns.
func person(seed int64, from, until, every time.Duration) []Agent {
	var out []Agent
	for i, at := 0, from+every/2; at < until; i, at = i+1, at+every {
		out = append(out, Agent{
			Name:   fmt.Sprintf("question-%02d", i+1),
			Person: true,
			Start:  at,
			Turns:  1 + (i+int(seed))%3,
			First:  12_000,
			Limit:  30_000,
			Add:    [2]autoscale.Tokens{200, 2_000},
			Reply:  [2]autoscale.Tokens{100, 600},
			Pause:  [2]time.Duration{20 * time.Second, 60 * time.Second},
			Seed:   seed*1000 + 500 + int64(i),
		})
	}
	return out
}

func join(groups ...[]Agent) []Agent {
	var out []Agent
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func each(agents []Agent, change func(*Agent)) []Agent {
	for i := range agents {
		change(&agents[i])
	}
	return agents
}
