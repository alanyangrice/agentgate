package autoscale_test

import (
	"testing"
	"time"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

// busy is the fleet with this many requests running on the first server,
// each holding 20,000 tokens.
func busy(n int, states ...State) []Server {
	servers := fleet(states...)
	servers[0].Busy, servers[0].Held = n, Tokens(n)*20_000
	return servers
}

func TestReactToWaiting(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule React
		set  Setting
		obs  Observation
		want int
	}{
		{
			name: "nothing running or waiting needs no server",
			set:  Balanced,
			obs:  Observation{Servers: fleet(Ready)},
			want: 0,
		},
		{
			name: "a request waiting with no server on needs one",
			set:  Balanced,
			obs:  Observation{Servers: fleet(), Waiting: 1},
			want: 1,
		},
		{
			name: "a wait under the limit changes nothing",
			set:  Balanced,
			obs:  Observation{Servers: busy(16, Ready), Waiting: 3, LongestWait: 29 * time.Second},
			want: 1,
		},
		{
			name: "a wait over the limit starts a server",
			set:  Balanced,
			obs:  Observation{Servers: busy(16, Ready), Waiting: 3, LongestWait: 31 * time.Second},
			want: 2,
		},
		{
			name: "a wait over the limit does not start a second while one is starting",
			set:  Balanced,
			obs:  Observation{Servers: busy(16, Ready, Starting), Waiting: 3, LongestWait: 5 * time.Minute},
			want: 2,
		},
		{
			name: "what is running fits in fewer servers",
			set:  Balanced,
			obs:  Observation{Servers: busy(3, Ready, Ready)},
			want: 1,
		},
		{
			name: "what is running would more than half fill fewer servers",
			set:  Balanced,
			obs:  Observation{Servers: busy(9, Ready, Ready)},
			want: 2,
		},
		{
			name: "the setting is ignored without the dial",
			set:  Fastest,
			obs:  Observation{Servers: busy(16, Ready), Waiting: 3, LongestWait: 5 * time.Second},
			want: 1,
		},
		{
			name: "the fastest setting starts a server after 3 seconds",
			rule: React{Dial: true},
			set:  Fastest,
			obs:  Observation{Servers: busy(16, Ready), Waiting: 3, LongestWait: 5 * time.Second},
			want: 2,
		},
		{
			name: "the cheapest setting lets a request wait 2 minutes",
			rule: React{Dial: true},
			set:  Cheapest,
			obs:  Observation{Servers: busy(16, Ready), Waiting: 3, LongestWait: 100 * time.Second},
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, 0, 3)
			cfg.Setting = tc.set
			if got, why := tc.rule.Need(cfg, tc.obs); got != tc.want {
				t.Errorf("need = %d (%s), want %d", got, why, tc.want)
			}
		})
	}
}

func TestForecast(t *testing.T) {
	startup := 3 * time.Minute
	for _, tc := range []struct {
		name string
		rule Forecast
		obs  Observation
		want int
	}{
		{
			name: "no active agent needs no server",
			obs:  Observation{Servers: fleet(Ready)},
			want: 0,
		},
		{
			name: "conversations that fit in one server need one",
			obs:  Observation{Servers: fleet(Ready), Agents: agents(17, 100_000, 0)},
			want: 1,
		},
		{
			name: "conversations that pass 90% of one server need two",
			obs:  Observation{Servers: fleet(Ready), Agents: agents(19, 100_000, 0)},
			want: 2,
		},
		{
			// 17 x 100,000 fits. Three minutes of growth at 50 tokens a
			// second adds 9,000 to each, and then it does not.
			name: "growth over the startup time is counted before anyone waits",
			obs:  Observation{Servers: fleet(Ready), Agents: agents(17, 100_000, 50), Startup: startup},
			want: 2,
		},
		{
			// 19 x 100,000 does not fit in one server. It would if each
			// were expected to lose 90,000 in the next three minutes.
			name: "a conversation that shrank is not expected to go on shrinking",
			obs:  Observation{Servers: fleet(Ready), Agents: agents(19, 100_000, -500), Startup: startup},
			want: 2,
		},
		{
			name: "agents that are all quiet still need their servers",
			obs:  Observation{Servers: fleet(Ready, Ready), Agents: agents(30, 100_000, 0)},
			want: 2,
		},
		{
			name: "more requests than slots need another server",
			obs:  Observation{Servers: busy(16, Ready), Waiting: 4, Agents: agents(20, 20_000, 0)},
			want: 2,
		},
		{
			// By the startup time: 17 x 103,600 fits in one. By the
			// quiet period after that: 17 x 109,600 does not.
			name: "a server needed again within the quiet period is kept",
			obs:  Observation{Servers: fleet(Ready, Ready), Agents: agents(17, 100_000, 20), Startup: startup},
			want: 2,
		},
		{
			name: "but it is not started for a need that far away",
			obs:  Observation{Servers: fleet(Ready), Agents: agents(17, 100_000, 20), Startup: startup},
			want: 1,
		},
		{
			name: "a long wait starts a server whatever the forecast says",
			obs:  Observation{Servers: busy(5, Ready), Waiting: 1, LongestWait: 31 * time.Second, Agents: agents(5, 20_000, 0)},
			want: 2,
		},
		{
			// The server on its way is the answer to the wait, so the
			// forecast stands. Decide keeps the second server.
			name: "a long wait starts nothing more while a server is starting",
			obs:  Observation{Servers: busy(5, Ready, Starting), Waiting: 1, LongestWait: 5 * time.Minute, Agents: agents(5, 20_000, 0)},
			want: 1,
		},
		{
			name: "the spare is one more than the forecast",
			rule: Forecast{Spare: true},
			obs:  Observation{Servers: fleet(Ready), Agents: agents(17, 100_000, 0)},
			want: 2,
		},
		{
			name: "no agent, no spare",
			rule: Forecast{Spare: true},
			obs:  Observation{Servers: fleet(Ready)},
			want: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, why := tc.rule.Need(testConfig(t, 0, 3), tc.obs); got != tc.want {
				t.Errorf("need = %d (%s), want %d", got, why, tc.want)
			}
		})
	}
}

func TestWhatIf(t *testing.T) {
	// Twenty conversations of 150,000 tokens are half as much again as
	// one server holds, so a third of them are read again on one server.
	crowded := Observation{Servers: busy(10, Ready), Agents: agents(20, 150_000, 0), Service: 20 * time.Second}

	t.Run("no active agent needs no server", func(t *testing.T) {
		if got, why := (WhatIf{}).Need(testConfig(t, 0, 3), Observation{Servers: fleet(Ready)}); got != 0 {
			t.Errorf("need = %d (%s), want 0", got, why)
		}
	})
	t.Run("the setting decides whether rereading is worth a server", func(t *testing.T) {
		cfg := testConfig(t, 0, 3)
		cfg.Setting = Cheapest
		if got, why := (WhatIf{}).Need(cfg, crowded); got != 1 {
			t.Errorf("cheapest: need = %d (%s), want 1", got, why)
		}
		cfg.Setting = Fastest
		if got, why := (WhatIf{}).Need(cfg, crowded); got != 2 {
			t.Errorf("fastest: need = %d (%s), want 2", got, why)
		}
	})
	t.Run("twice as many requests as slots is worth a server at any setting", func(t *testing.T) {
		obs := Observation{Servers: busy(16, Ready), Waiting: 16, Agents: agents(32, 20_000, 0), Service: 20 * time.Second}
		for _, s := range Settings {
			cfg := testConfig(t, 0, 3)
			cfg.Setting = s
			if got, why := (WhatIf{}).Need(cfg, obs); got < 2 {
				t.Errorf("%v: need = %d (%s), want 2 or more", s, got, why)
			}
		}
	})
	// At the fastest setting a second server is worth it once the
	// conversations pass about 2,530,000 tokens together. Twenty of
	// 110,000 that grow by 50 a second are 2,380,000 by the startup time
	// and 2,680,000 by the quiet period after it.
	growing := Observation{Agents: agents(20, 110_000, 50), Startup: 3 * time.Minute, Service: 20 * time.Second}
	t.Run("a server that will be worth it again within the quiet period is kept", func(t *testing.T) {
		cfg := testConfig(t, 0, 3)
		cfg.Setting = Fastest
		obs := growing
		obs.Servers = busy(10, Ready, Ready)
		if got, why := (WhatIf{}).Need(cfg, obs); got != 2 {
			t.Errorf("need = %d (%s), want 2", got, why)
		}
	})
	t.Run("but it is not started for a need that far away", func(t *testing.T) {
		cfg := testConfig(t, 0, 3)
		cfg.Setting = Fastest
		obs := growing
		obs.Servers = busy(10, Ready)
		if got, why := (WhatIf{}).Need(cfg, obs); got != 1 {
			t.Errorf("need = %d (%s), want 1", got, why)
		}
	})
	t.Run("a long wait starts a server whatever the estimate says", func(t *testing.T) {
		cfg := testConfig(t, 0, 3)
		cfg.Setting = Cheapest
		obs := crowded
		obs.Waiting, obs.LongestWait = 1, 121*time.Second
		if got, why := (WhatIf{}).Need(cfg, obs); got != 2 {
			t.Errorf("need = %d (%s), want 2", got, why)
		}
	})
}

// A faster setting never asks for fewer servers than a cheaper one, for
// any rule, on a spread of loads. Without this the dial would not mean
// anything an operator could rely on.
func TestAFasterSettingNeverAsksForFewerServers(t *testing.T) {
	var loads []Observation
	for _, n := range []int{1, 8, 17, 19, 25, 40, 60} {
		for _, size := range []Tokens{20_000, 100_000, 150_000} {
			for _, waiting := range []int{0, 2, 20} {
				for _, wait := range []time.Duration{0, 5 * time.Second, 45 * time.Second, 3 * time.Minute} {
					loads = append(loads, Observation{
						Servers:     busy(min(n, 16), Ready),
						Waiting:     waiting,
						LongestWait: wait,
						Agents:      agents(n, size, 30),
						Startup:     3 * time.Minute,
						Service:     20 * time.Second,
					})
				}
			}
		}
	}
	for _, rule := range []Rule{React{Dial: true}, Forecast{}, WhatIf{}} {
		for i, obs := range loads {
			last := 0
			for _, s := range Settings {
				cfg := testConfig(t, 0, 3)
				cfg.Setting = s
				got, _ := rule.Need(cfg, obs)
				if got < last {
					t.Errorf("%s, load %d: %v asks for %d servers and a cheaper setting asked for %d", rule.Name(), i, s, got, last)
				}
				last = got
			}
		}
	}
}

func TestEveryRuleHasItsOwnName(t *testing.T) {
	seen := map[string]bool{}
	for _, rule := range []Rule{Fixed(1), Fixed(3), React{}, React{Dial: true}, Forecast{}, Forecast{Spare: true}, WhatIf{}} {
		if seen[rule.Name()] {
			t.Errorf("two rules are both called %q", rule.Name())
		}
		seen[rule.Name()] = true
	}
}
