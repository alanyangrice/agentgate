package fakeserver

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// GET /metrics reports what the server is doing under the names vLLM uses
// for the same things, so that a dashboard built on the fake servers shows
// a real vLLM server without being changed. The names, and the labels
// model_name and engine, were read in vLLM 0.36.0
// (vllm/v1/metrics/loggers.py, 29 Dec 2026). vLLM's Python client adds
// "_total" to the name of a counter, and so the counters carry it here.
//
// Only the numbers the dashboards show are reported. vLLM has many more.
var (
	vllmLabels  = []string{"model_name", "engine"}
	runningDesc = prometheus.NewDesc("vllm:num_requests_running",
		"Number of requests in model execution batches.", vllmLabels, nil)
	waitingDesc = prometheus.NewDesc("vllm:num_requests_waiting",
		"Number of requests waiting to be processed.", vllmLabels, nil)
	// vLLM counts the memory that running requests hold. A conversation
	// that is only remembered, in case its next turn comes, is not
	// counted: that memory is given up the moment a request needs it.
	// The fake's count of tokens held is the same thing.
	cacheUsageDesc = prometheus.NewDesc("vllm:kv_cache_usage_perc",
		"KV-cache usage. 1 means 100 percent usage.", vllmLabels, nil)
	preemptionsDesc = prometheus.NewDesc("vllm:num_preemptions_total",
		"Cumulative number of preemption from the engine.", vllmLabels, nil)
	promptTokensDesc = prometheus.NewDesc("vllm:prompt_tokens_total",
		"Number of prefill tokens processed.", vllmLabels, nil)
	cachedTokensDesc = prometheus.NewDesc("vllm:prompt_tokens_cached_total",
		"Number of cached prompt tokens (local + external).", vllmLabels, nil)
	generationTokensDesc = prometheus.NewDesc("vllm:generation_tokens_total",
		"Number of generation tokens processed.", vllmLabels, nil)
)

// metrics serves GET /metrics.
func (s *Server) metrics() http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(vllmNumbers{s})
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}

// vllmNumbers reads the server's counts at the moment they are asked for.
type vllmNumbers struct{ s *Server }

func (v vllmNumbers) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{runningDesc, waitingDesc, cacheUsageDesc, preemptionsDesc, promptTokensDesc, cachedTokensDesc, generationTokensDesc} {
		ch <- d
	}
}

func (v vllmNumbers) Collect(ch chan<- prometheus.Metric) {
	s := v.s
	s.mu.Lock()
	st, m := s.stats, &s.memory
	running, waiting, preemptions := len(m.running), len(m.waiting), m.preemptions
	usage := 0.0
	if m.limit > 0 {
		usage = float64(m.held) / float64(m.limit)
	}
	s.mu.Unlock()

	send := func(d *prometheus.Desc, kind prometheus.ValueType, value float64) {
		// vLLM numbers its engines from 0, and one server runs one.
		ch <- prometheus.MustNewConstMetric(d, kind, value, s.model, "0")
	}
	send(runningDesc, prometheus.GaugeValue, float64(running))
	send(waitingDesc, prometheus.GaugeValue, float64(waiting))
	send(cacheUsageDesc, prometheus.GaugeValue, usage)
	send(preemptionsDesc, prometheus.CounterValue, float64(preemptions))
	send(promptTokensDesc, prometheus.CounterValue, float64(st.PromptTokens))
	send(cachedTokensDesc, prometheus.CounterValue, float64(st.CachedPromptTokens))
	send(generationTokensDesc, prometheus.CounterValue, float64(st.GeneratedTokens))
}
