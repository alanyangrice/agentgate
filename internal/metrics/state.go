package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// State reports what the gateway looks like at the moment Prometheus asks:
// who is in line, which model servers it knows and how full each one is.
//
// These are read when asked for and not kept up to date along the way, for
// two reasons. They are the same numbers as GET /debug/admission and GET
// /debug/servers show, so the dashboard and the debug pages cannot
// disagree. And a server that leaves the list leaves the page with it. A
// gauge that was set once would stay at its last value for a server that
// is gone, and a dashboard would show a dead server as "full".
//
// The names are part of the same contract as the ones in metrics.go.
type State struct {
	// Line gives the waiting line's state (admission.Admitter.Snapshot).
	Line func(context.Context) (admission.Snapshot, error)
	// Servers lists every server the gateway knows of, whatever its
	// state (registry.Live.Known). It may be nil for a gateway that
	// keeps no such list.
	Servers func() []registry.Status
}

var (
	waitingDesc = prometheus.NewDesc("gateway_waiting_requests",
		"Requests in line without a slot now.", nil, nil)
	longestWaitDesc = prometheus.NewDesc("gateway_longest_wait_seconds",
		"How long the request that has been in line longest has waited, and 0 when nobody waits. Unlike gateway_queue_wait_seconds it counts requests that are still waiting.", nil, nil)
	movedDesc = prometheus.NewDesc("gateway_conversation_moves_total",
		"Requests given another model server than the one their conversation's request before was given. The new server reads the conversation again from the start.", nil, nil)
	ledgerDesc = prometheus.NewDesc("gateway_ledger_reachable",
		"1 while the shared count of slots (Redis) answers, 0 while this gateway serves from its own counts. Absent for a gateway that has no ledger.", nil, nil)
	serversDesc = prometheus.NewDesc("gateway_servers",
		"Model servers this gateway knows of, by cloud and state (starting, serving, draining, set_aside). Only serving ones are given requests.", []string{"cloud", "state"}, nil)
	slotsDesc = prometheus.NewDesc("gateway_server_slots",
		"Requests the model server runs at once. Present for every server the gateway knows of, whatever its state.", []string{"server", "cloud"}, nil)
	cacheDesc = prometheus.NewDesc("gateway_server_cache_tokens",
		"Tokens of conversation the model server can hold in memory.", []string{"server", "cloud"}, nil)
	slotsInUseDesc = prometheus.NewDesc("gateway_server_slots_in_use",
		"Slots taken on the model server, by every gateway that shares the ledger. Present only for a server that is given requests.", []string{"server"}, nil)
	reservedDesc = prometheus.NewDesc("gateway_server_tokens_reserved",
		"Tokens reserved on the model server for the requests running there: each one's prompt plus its reply so far or the guess of it.", []string{"server"}, nil)
)

// Describe implements prometheus.Collector.
func (s State) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{waitingDesc, longestWaitDesc, movedDesc, ledgerDesc, serversDesc, slotsDesc, cacheDesc, slotsInUseDesc, reservedDesc} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (s State) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	// A page of metrics is asked for every few seconds and must not hang
	// on a slow list of servers.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if snap, err := s.Line(ctx); err == nil {
		gauge(waitingDesc, float64(snap.Waiting))
		gauge(longestWaitDesc, snap.LongestWaitSeconds)
		ch <- prometheus.MustNewConstMetric(movedDesc, prometheus.CounterValue, float64(snap.ConversationsMoved))
		switch snap.Ledger {
		case admission.LedgerReachable:
			gauge(ledgerDesc, 1)
		case admission.LedgerUnreachable:
			gauge(ledgerDesc, 0)
		case admission.LedgerNone:
		}
		for _, u := range snap.Servers {
			gauge(slotsInUseDesc, float64(u.SlotsInUse), string(u.ID))
			gauge(reservedDesc, float64(u.TokensReserved), string(u.ID))
		}
	}
	if s.Servers == nil {
		return
	}
	// Every state is reported for every cloud, also when it counts no
	// server, and with no server at all the states are reported for the
	// cloud with no name. An alert for "no server is serving" has to be
	// able to read a 0. A number that is missing would never fire it.
	type key struct {
		cloud string
		state registry.State
	}
	count, clouds := map[key]int{}, map[string]bool{}
	known := s.Servers()
	for _, m := range known {
		cloud := string(m.Cloud)
		count[key{cloud, m.State}]++
		clouds[cloud] = true
		gauge(slotsDesc, float64(m.Slots), string(m.ID), cloud)
		gauge(cacheDesc, float64(m.CacheTokens), string(m.ID), cloud)
	}
	if len(known) == 0 {
		clouds[""] = true
	}
	for cloud := range clouds {
		for _, state := range []registry.State{registry.Starting, registry.Serving, registry.Draining, registry.SetAside} {
			gauge(serversDesc, float64(count[key{cloud, state}]), cloud, string(state))
		}
	}
}
