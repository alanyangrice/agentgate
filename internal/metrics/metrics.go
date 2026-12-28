// Package metrics defines every number the gateway reports to Prometheus.
//
// The names here are a contract: dashboards, alerts and later the
// autoscaler read them, and the "before" numbers cannot be recreated once
// a name changes. Add metrics freely, and rename with care.
package metrics

import "github.com/prometheus/client_golang/prometheus"

// Metrics is the gateway's set of Prometheus collectors.
type Metrics struct {
	// Requests counts finished requests by source and by how they ended.
	Requests *prometheus.CounterVec
	// QueueWait is the time from arrival to getting a slot.
	QueueWait *prometheus.HistogramVec
	// FirstToken is the time from arrival to the first reply token
	// reaching the client. It includes QueueWait.
	FirstToken *prometheus.HistogramVec
	// Duration is the time from arrival to the end of the request.
	Duration *prometheus.HistogramVec
	// PromptTokens, CachedTokens and OutputTokens count tokens as the
	// model servers reported them, falling back to gateway estimates.
	PromptTokens *prometheus.CounterVec
	CachedTokens *prometheus.CounterVec
	OutputTokens *prometheus.CounterVec
	// InFlight is how many requests are running on each server now.
	InFlight *prometheus.GaugeVec
	// ServerFailures counts tries that failed on each server. One request
	// can fail on several servers before it succeeds or is given up, so
	// this shows a sick server even when retries hide it from clients.
	ServerFailures *prometheus.CounterVec
	// Resumes counts the times a try began with part of the reply already
	// sent to the client: the try before it failed mid-way, and this one
	// carries the reply on. A reply that is cut off twice counts twice.
	Resumes *prometheus.CounterVec
}

// New creates the collectors and registers them with reg.
func New(reg prometheus.Registerer) *Metrics {
	// From 5 ms to about 5 minutes, since waits range from "no line" to
	// "behind a swarm".
	latency := prometheus.ExponentialBuckets(0.005, 2, 17)
	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_requests_total",
			Help: "Finished requests, by source and outcome.",
		}, []string{"source", "outcome"}),
		QueueWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_queue_wait_seconds",
			Help:    "Time from arrival to getting a slot on a model server.",
			Buckets: latency,
		}, []string{"priority"}),
		FirstToken: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_time_to_first_token_seconds",
			Help:    "Time from arrival to the first reply token reaching the client.",
			Buckets: latency,
		}, []string{"source"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_request_duration_seconds",
			Help:    "Time from arrival to the end of the request.",
			Buckets: latency,
		}, []string{"source"}),
		PromptTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_prompt_tokens_total",
			Help: "Prompt tokens sent to model servers.",
		}, []string{"source"}),
		CachedTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_cached_prompt_tokens_total",
			Help: "Prompt tokens the model server already held in its cache.",
		}, []string{"source"}),
		OutputTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_output_tokens_total",
			Help: "Reply tokens produced by model servers.",
		}, []string{"source"}),
		InFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_inflight_requests",
			Help: "Requests running on each model server now.",
		}, []string{"server"}),
		ServerFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_server_failures_total",
			Help: "Tries that failed on each model server, whether or not a retry then succeeded.",
		}, []string{"server"}),
		Resumes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_reply_resumes_total",
			Help: "Times a try began with part of the reply already sent to the client, to carry it on, by source.",
		}, []string{"source"}),
	}
	reg.MustRegister(m.Requests, m.QueueWait, m.FirstToken, m.Duration,
		m.PromptTokens, m.CachedTokens, m.OutputTokens, m.InFlight, m.ServerFailures, m.Resumes)
	return m
}
