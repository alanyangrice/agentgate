package main

import (
	"fmt"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
	"github.com/alanyangrice/agentgate/internal/core"
)

// The prices are the list prices of one 96 GB GPU in each cloud on
// 28 December 2026: g7e.2xlarge on AWS and NC144ds on Azure. How long a
// server takes to start is not measured in either, so both get the model's
// three minutes, and one row asks what a faster second cloud would change.
const (
	awsPrice   = 3.36
	azurePrice = 6.38
)

// outage is how long the cheaper cloud has no machine to give, from the
// start of each load. Every load starts its first servers in that time.
const outage = 30 * time.Minute

// cloudCase is one row of the two-cloud table.
type cloudCase struct {
	name string
	// azure adds the second cloud, and azureStartup is how long a server
	// takes to start there.
	azure        bool
	azureStartup time.Duration
	// awsFull makes the first cloud refuse every start during the outage.
	awsFull bool
	// fastestFirst starts servers in the cloud that starts them soonest,
	// whatever it costs. The order built is cheapest first. This one
	// exists for the comparison: the autoscaler is told both clouds cost
	// the same, so that startup time decides, and the bill still uses
	// the real prices.
	fastestFirst bool
}

var cloudCases = []cloudCase{
	{name: "aws alone"},
	{name: "aws alone, no machine for 30 min", awsFull: true},
	{name: "aws and azure, aws has no machine for 30 min", azure: true, azureStartup: 3 * time.Minute, awsFull: true},
	{name: "aws and azure, both have machines", azure: true, azureStartup: 3 * time.Minute},
	{name: "azure starts in 1 min: cheapest first", azure: true, azureStartup: time.Minute},
	{name: "azure starts in 1 min: fastest first", azure: true, azureStartup: time.Minute, fastestFirst: true},
}

// twoClouds prints what a second, dearer cloud costs and saves, over every
// load, with the forecast rule.
func twoClouds(seeds int, dial autoscale.Setting) {
	const layout = "%-46s %8s %12s %10s %12s %11s %13s %8s"
	fmt.Printf("\ntwo clouds: aws at $%.2f an hour and azure at $%.2f, the forecast rule, all loads together\n", awsPrice, azurePrice)
	fmt.Printf(layout+"\n", "clouds", "dollars", "azure hours", "unfinished", "person first", "swarm wait", "swarm request", "refused")
	for _, c := range cloudCases {
		m := sim.Default()
		m.Retry = time.Minute
		aws := sim.Place{Name: "aws", Servers: autoscale.HardMax, PricePerHour: awsPrice, Startup: m.Startup}
		if c.awsFull {
			aws.Full = [][2]time.Duration{{0, outage}}
		}
		m.Clouds = []sim.Place{aws}
		if c.azure {
			m.Clouds = append(m.Clouds, sim.Place{Name: "azure", Servers: autoscale.HardMax, PricePerHour: azurePrice, Startup: c.azureStartup})
		}
		cfg := m.Config(dial)
		if c.fastestFirst {
			for name, cloud := range cfg.Clouds {
				cloud.PricePerHour = awsPrice
				cfg.Clouds[name] = cloud
			}
		}
		var r row
		var azure, hours float64
		refused := 0
		for i := range sim.Loads(1) {
			for seed := 1; seed <= seeds; seed++ {
				res := sim.Run(m, cfg, autoscale.Forecast{}, sim.Loads(int64(seed))[i])
				r.add(res)
				azure += res.HoursIn[core.CloudName("azure")]
				hours += res.ServerHours
				refused += res.Refused
			}
		}
		s := float64(seeds)
		per := func(sum, n float64) string {
			if n == 0 {
				return "0.0 s"
			}
			return fmt.Sprintf("%.1f s", sum/n)
		}
		share := 0.0
		if hours > 0 {
			share = 100 * azure / hours
		}
		fmt.Printf(layout+"\n", c.name, fmt.Sprintf("$%.2f", r.dollars/s), fmt.Sprintf("%.1f (%.0f%%)", azure/s, share),
			fmt.Sprint(r.unfinished), per(r.personFirst, r.person), per(r.swarmWait, r.swarm), per(r.swarmTime, r.swarm),
			fmt.Sprintf("%.1f", float64(refused)/s))
	}
}
