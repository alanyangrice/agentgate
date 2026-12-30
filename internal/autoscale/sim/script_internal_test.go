package sim

import (
	"math/rand"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Script must name the requests the simulator itself sends for an agent,
// or a run of the real programs played from it would be compared with a
// different load. This walks one agent through the simulator's own steps,
// alone on a server that is always ready, and reads off what it sent.
func TestScriptIsTheRequestsTheSimulatorSends(t *testing.T) {
	for name, a := range map[string]Agent{
		"a conversation that grows": {
			Name: "grows", Turns: 12, First: 6_000, Add: [2]autoscale.Tokens{1_000, 2_000},
			Reply: [2]autoscale.Tokens{200, 400}, Pause: [2]time.Duration{5 * time.Second, 15 * time.Second}, Seed: 7,
		},
		"a conversation that stops growing at a limit": {
			Name: "capped", Turns: 12, First: 6_000, Limit: 9_000, Add: [2]autoscale.Tokens{1_000, 2_000},
			Reply: [2]autoscale.Tokens{200, 400}, Pause: [2]time.Duration{5 * time.Second, 15 * time.Second}, Seed: 8,
		},
		"every turn the same size": {
			Name: "fixed", Turns: 3, First: 500, Add: [2]autoscale.Tokens{100, 100},
			Reply: [2]autoscale.Tokens{50, 50}, Pause: [2]time.Duration{time.Second, time.Second}, Seed: 9,
		},
		"a recorded conversation, with a prompt that gets shorter": {
			Name: "recorded", Turns: 3, Recorded: []Turn{
				{Prompt: 900, Reply: 120, Pause: 40 * time.Second},
				{Prompt: 700, Reply: 30, Pause: 3 * time.Minute},
				{Prompt: 1_500, Reply: 400, Pause: time.Second},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := Default()
			w := &world{m: m, cfg: m.Config(autoscale.Balanced), now: epoch}
			w.servers = []*server{{id: "gpu-1", state: autoscale.Ready, since: epoch, cache: map[string]*entry{}}}
			one := &agent{Agent: a, rng: rand.New(rand.NewSource(a.Seed)), next: epoch}
			w.due = due{one}

			var sent []Turn
			for range a.Turns {
				w.arrive()
				if len(w.queue) != 1 {
					t.Fatalf("after %d requests the simulator has %d in line, want the agent's next one", len(sent), len(w.queue))
				}
				r := w.queue[0]
				w.admit()
				w.now = r.done
				w.finishReplies()
				sent = append(sent, Turn{Prompt: r.prompt, Reply: r.reply, Pause: one.next.Sub(r.done)})
				w.now = one.next
			}

			script := Script(a)
			if len(script) != len(sent) {
				t.Fatalf("the script has %d requests and the simulator sent %d", len(script), len(sent))
			}
			for i := range sent {
				if script[i] != sent[i] {
					t.Errorf("request %d: the script says %+v and the simulator sent %+v", i+1, script[i], sent[i])
				}
			}
		})
	}
}

// Two agents whose requests fall in the same second send in the order the
// load lists them, whichever fell due first inside that second. The
// comparison's numbers were measured with that order.
func TestAgentsDueInTheSameSecondSendInTheOrderOfTheLoad(t *testing.T) {
	m := Default()
	w := &world{m: m, cfg: m.Config(autoscale.Balanced), now: epoch.Add(time.Second)}
	first := &agent{Agent: Agent{Name: "first", Turns: 1, First: 100}, index: 0, rng: rand.New(rand.NewSource(1)), next: epoch.Add(900 * time.Millisecond)}
	second := &agent{Agent: Agent{Name: "second", Turns: 1, First: 100}, index: 1, rng: rand.New(rand.NewSource(2)), next: epoch.Add(100 * time.Millisecond)}
	w.due = due{second, first}
	w.arrive()
	if len(w.queue) != 2 || w.queue[0].agent != first || w.queue[1].agent != second {
		t.Errorf("the line is %d long and not first, second", len(w.queue))
	}
}
