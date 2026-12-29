package control

import (
	"github.com/prometheus/client_golang/prometheus"
	"maps"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/core"
)

// Metrics reports the autoscaler's last look to Prometheus: the same
// things GET /debug/autoscaler shows, as numbers a dashboard can draw over
// time. They are read from the last look when asked for, so the two pages
// cannot disagree. The one thing counted as it happens is the looks by
// reason, because a reason holds for a single look.
//
// The names are a contract like the gateway's (internal/metrics): alerts
// and dashboards read them. They begin "gateway_autoscaler_", because the
// autoscaler is part of the gateway's system and the project's own name is
// kept out of metric names.
func (c *Controller) Metrics() prometheus.Collector { return numbers{c} }

type numbers struct{ c *Controller }

var (
	lookDesc = prometheus.NewDesc("gateway_autoscaler_last_look_timestamp_seconds",
		"When the autoscaler last looked, in seconds since 1970. It looks every interval, so a time that stops moving is an autoscaler that hangs.", nil, nil)
	lookOKDesc = prometheus.NewDesc("gateway_autoscaler_look_ok",
		"1 if the last look could be made and every gateway answered it, 0 if not. While it is 0 nothing is started, drained or stopped, except at the spending cap.", nil, nil)
	actingDesc = prometheus.NewDesc("gateway_autoscaler_acting",
		"1 if this autoscaler is the one that acts, 0 while another holds the claim. The numbers below are reported only by the one that acts.", nil, nil)
	wantedDesc = prometheus.NewDesc("gateway_autoscaler_servers_wanted",
		"Servers the autoscaler has decided should be on, after its limits.", nil, nil)
	neededDesc = prometheus.NewDesc("gateway_autoscaler_servers_needed",
		"Servers the scaling rule asked for, before the limits, the quiet period and the spending cap.", nil, nil)
	looksDesc = prometheus.NewDesc("gateway_autoscaler_looks_total",
		"Looks made since this autoscaler started, by the reason its decision gave: steady, grow, shrink, drain_under_way, stale_counts, cap_reached.", []string{"reason"}, nil)
	serverStateDesc = prometheus.NewDesc("gateway_autoscaler_server_state",
		"1 for the state each server is in, 0 for the others: stopped, starting, ready, draining. Every state but stopped is paid for.", []string{"server", "cloud", "state"}, nil)
	autoWaitingDesc = prometheus.NewDesc("gateway_autoscaler_waiting_requests",
		"Requests in line, added up over every gateway.", nil, nil)
	agentsDesc = prometheus.NewDesc("gateway_autoscaler_active_agents",
		"Conversations that count as active: one that sent a request lately, also while it is quiet because it runs a tool.", nil, nil)
	spentDesc = prometheus.NewDesc("gateway_autoscaler_spent_dollars_total",
		"Dollars spent on servers so far, by this autoscaler's own count. This is the number the spending cap is held against. The cloud's bill is the final word. It only grows, and outlasts a restart, so it is a counter.", nil, nil)
	cloudSpentDesc = prometheus.NewDesc("gateway_autoscaler_cloud_spent_dollars_total",
		"The same dollars by the cloud they were spent in.", []string{"cloud"}, nil)
	capDesc = prometheus.NewDesc("gateway_autoscaler_spending_cap_dollars",
		"Dollars after which every server is stopped. 0 means no cap is set.", nil, nil)
	priceDesc = prometheus.NewDesc("gateway_autoscaler_cloud_price_dollars_per_hour",
		"What one server costs for an hour in each cloud, as the autoscaler was told.", []string{"cloud"}, nil)
	closedDesc = prometheus.NewDesc("gateway_autoscaler_cloud_closed",
		"1 while a cloud is left alone because it failed to give a working server, 0 otherwise.", []string{"cloud"}, nil)
	startupDesc = prometheus.NewDesc("gateway_autoscaler_startup_seconds",
		"How long a server is taken to need to start: the average of the last starts that were timed, or the configured guess.", nil, nil)
	failedStepsDesc = prometheus.NewDesc("gateway_autoscaler_failed_steps",
		"Steps of the last look that failed, such as a start the cloud refused. A failed step is asked for again at the next look.", nil, nil)
)

func (n numbers) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{lookDesc, lookOKDesc, actingDesc, wantedDesc, neededDesc, looksDesc, serverStateDesc,
		autoWaitingDesc, agentsDesc, spentDesc, cloudSpentDesc, capDesc, priceDesc, closedDesc, startupDesc, failedStepsDesc} {
		ch <- d
	}
}

func (n numbers) Collect(ch chan<- prometheus.Metric) {
	st, cfg := n.c.Status(), n.c.cfg
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	flag := func(on bool) float64 {
		if on {
			return 1
		}
		return 0
	}
	if st.At.IsZero() {
		return // no look has been made yet
	}
	gauge(lookDesc, float64(st.At.UnixNano())/1e9)
	gauge(lookOKDesc, flag(st.Problem == ""))
	gauge(actingDesc, flag(st.Acting))
	// What the autoscaler was told does not depend on a look.
	gauge(capDesc, float64(cfg.SpendingCap))
	clouds := []core.CloudName{""} // one unnamed group when no cloud was named
	if len(cfg.Clouds) > 0 {
		clouds = clouds[:0]
		for cloud := range cfg.Clouds {
			clouds = append(clouds, cloud)
		}
	}
	for _, cloud := range clouds {
		gauge(priceDesc, float64(cfg.Price(cloud)), string(cloud))
	}
	if len(st.Servers) == 0 {
		// Standing by, which lists no server, or a look that could not
		// list them. Reporting zeros here would draw every server as
		// stopped and the money spent as gone.
		return
	}

	gauge(wantedDesc, float64(st.Want))
	gauge(neededDesc, float64(st.Need))
	// Every reason is reported, also one that has not come up yet, so
	// that a panel draws its 0 from the start.
	n.c.mu.Lock()
	looks := maps.Clone(n.c.looks)
	n.c.mu.Unlock()
	for _, r := range []autoscale.Reason{autoscale.Steady, autoscale.Grow, autoscale.Shrink, autoscale.DrainUnderWay, autoscale.StaleCounts, autoscale.CapReached} {
		ch <- prometheus.MustNewConstMetric(looksDesc, prometheus.CounterValue, float64(looks[r.String()]), r.String())
	}
	for _, s := range st.Servers {
		for _, state := range []autoscale.State{autoscale.Stopped, autoscale.Starting, autoscale.Ready, autoscale.Draining} {
			gauge(serverStateDesc, flag(s.State == state.String()), string(s.ID), string(s.Cloud), state.String())
		}
	}
	gauge(autoWaitingDesc, float64(st.Waiting))
	gauge(agentsDesc, float64(st.Agents))
	ch <- prometheus.MustNewConstMetric(spentDesc, prometheus.CounterValue, st.Spent)
	closed := map[core.CloudName]bool{}
	for _, c := range st.Closed {
		closed[c.Cloud] = true
	}
	for _, cloud := range clouds {
		ch <- prometheus.MustNewConstMetric(cloudSpentDesc, prometheus.CounterValue, st.SpentByCloud[cloud], string(cloud))
		gauge(closedDesc, flag(closed[cloud]), string(cloud))
	}
	gauge(startupDesc, st.StartupSeconds)
	failed := 0
	for _, step := range st.Steps {
		if step.Error != "" {
			failed++
		}
	}
	gauge(failedStepsDesc, float64(failed))
}
