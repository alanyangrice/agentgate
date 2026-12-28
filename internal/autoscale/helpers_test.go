package autoscale_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

// t0 is the moment every test starts at.
var t0 = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// testConfig is one server of 16 slots and 2,000,000 tokens, a quiet period
// and a drain deadline of five minutes, and the balanced setting.
func testConfig(t *testing.T, minServers, maxServers int) Config {
	t.Helper()
	limits, err := NewLimits(minServers, maxServers)
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Limits:        limits,
		Setting:       Balanced,
		Shape:         Shape{Slots: 16, Cache: 2_000_000},
		Quiet:         5 * time.Minute,
		DrainDeadline: 5 * time.Minute,
		PricePerHour:  3.36,
		ReadSpeed:     7_000,
	}
}

// fleet is three servers, gpu-1 to gpu-3, in the states given. Those not
// given are stopped.
func fleet(states ...State) []Server {
	out := make([]Server, HardMax)
	for i := range out {
		out[i] = Server{ID: core.ServerID(fmt.Sprintf("gpu-%d", i+1)), Since: t0}
		if i < len(states) {
			out[i].State = states[i]
		}
	}
	return out
}

// agents is n conversations of the same size and growth.
func agents(n int, size Tokens, growth float64) []Agent {
	out := make([]Agent, n)
	for i := range out {
		out[i] = Agent{Context: size, Growth: growth}
	}
	return out
}

// watch calls Decide every five seconds for that long, with the rule's
// answer taken from need at each look, and returns each decision. The
// servers do not change: the test is of what is decided, not of what is
// then done.
func watch(cfg Config, servers []Server, mem Memory, from time.Time, length time.Duration, need func(at time.Duration) int) ([]Decision, Memory) {
	var out []Decision
	for at := time.Duration(0); at <= length; at += 5 * time.Second {
		var d Decision
		obs := Observation{At: from.Add(at), Servers: servers}
		d, mem = Decide(cfg, Fixed(need(at)), obs, mem)
		out = append(out, d)
	}
	return out, mem
}

func always(n int) func(time.Duration) int { return func(time.Duration) int { return n } }
