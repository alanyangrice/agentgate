// Package gateway is the HTTP front door: it checks the caller's key, waits
// for a slot, sends the request to the model server that slot is on, and
// streams the reply back.
//
// The path of one request, top to bottom of handleChat:
//
//  1. Read the key and find its source.
//  2. Read the body and estimate the prompt length.
//  3. Wait in line for a slot (admission.Admitter).
//  4. Forward the request to the slot's server and copy the reply back
//     event by event.
//  5. Release the slot and record what happened.
//
// The request's context ties these together. When the client disconnects,
// the context ends: a waiting request leaves the line, a running request
// stops being read, the model server sees its caller go away and stops
// generating, and the slot is released.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/auth"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/metrics"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

// Deps is everything the gateway needs from the rest of the program.
type Deps struct {
	Keys        *auth.Keyring
	Admitter    admission.Admitter
	DeadLetters admission.DeadLetters
	Estimator   tokens.Estimator
	Metrics     *metrics.Metrics
	// Gatherer is what GET /metrics reports.
	Gatherer prometheus.Gatherer
	// Models is the list of model names GET /v1/models reports.
	Models []string
	// MaxBodyBytes caps the size of a request body.
	MaxBodyBytes int64
	// Upstream is the HTTP client used to reach model servers.
	Upstream *http.Client
	Log      *slog.Logger
}

// New returns the gateway's HTTP handler.
func New(d Deps) http.Handler {
	g := &gateway{Deps: d}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.Handle("GET /metrics", promhttp.HandlerFor(d.Gatherer, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /v1/models", g.withSource(g.handleModels))
	mux.HandleFunc("POST /v1/chat/completions", g.withSource(g.handleChat))
	mux.HandleFunc("GET /debug/admission", g.withSource(g.handleSnapshot))
	return mux
}

type gateway struct {
	Deps
}

// withSource lets a request through only if it carries a known key.
func (g *gateway) withSource(next func(http.ResponseWriter, *http.Request, core.Source)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		src, ok := g.Keys.Source(r)
		if !ok {
			openai.WriteError(w, http.StatusUnauthorized, openai.ErrAuthentication,
				"missing or unknown gateway key; send it as \"Authorization: Bearer <key>\"")
			return
		}
		next(w, r, src)
	}
}

func (g *gateway) handleModels(w http.ResponseWriter, _ *http.Request, _ core.Source) {
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	data := make([]model, 0, len(g.Models))
	for _, id := range g.Models {
		data = append(data, model{ID: id, Object: "model"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func (g *gateway) handleSnapshot(w http.ResponseWriter, r *http.Request, _ core.Source) {
	snap, err := g.Admitter.Snapshot(r.Context())
	if err != nil {
		openai.WriteError(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}

func (g *gateway) handleChat(w http.ResponseWriter, r *http.Request, src core.Source) {
	start := time.Now()
	id := newRequestID()
	w.Header().Set("X-Request-Id", id)
	log := g.Log.With("request_id", id, "source", src.Name)
	finish := func(outcome string) {
		g.Metrics.Requests.WithLabelValues(src.Name, outcome).Inc()
		g.Metrics.Duration.WithLabelValues(src.Name).Observe(time.Since(start).Seconds())
		log.Info("request finished", "outcome", outcome, "seconds", time.Since(start).Seconds())
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.MaxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		if tooBig := new(http.MaxBytesError); errors.As(err, &tooBig) {
			status = http.StatusRequestEntityTooLarge
		}
		openai.WriteError(w, status, openai.ErrInvalidRequest, "could not read the request body: "+err.Error())
		finish("bad_request")
		return
	}
	var req openai.ChatRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" || len(req.Messages) == 0 {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrInvalidRequest,
			"the body must be JSON with a model and messages")
		finish("bad_request")
		return
	}

	areq := admission.Request{
		ID:              id,
		Attempt:         1,
		Source:          src,
		Model:           req.Model,
		PromptTokens:    g.Estimator.PromptTokens(req),
		MaxOutputTokens: req.MaxOutputTokens(),
		Enqueued:        start,
	}
	lease, err := g.Admitter.Admit(r.Context(), areq)
	if err != nil {
		finish(g.refuse(w, r, err))
		return
	}
	g.Metrics.QueueWait.WithLabelValues(src.Priority.String()).Observe(time.Since(start).Seconds())
	server := lease.Server()
	log = log.With("server", server.ID)
	inFlight := g.Metrics.InFlight.WithLabelValues(server.ID)
	inFlight.Inc()

	// The slot goes back however this function ends. If the code below
	// panics, the deferred call frees it, and the result still says
	// ServerFailed because nothing better is known.
	res := admission.Result{Outcome: admission.ServerFailed, PromptTokens: areq.PromptTokens}
	release := sync.OnceFunc(func() {
		lease.Release(res)
		inFlight.Dec()
	})
	defer release()

	// Retries with backoff go here: on ServerFailed before any reply
	// text has reached the client, release, add the server to
	// areq.Avoid, raise areq.Attempt and admit again.
	res, cause := g.forward(w, r, server, body, areq, lease, start)

	release() // now, not at return: recording the outcome must not hold the slot
	g.Metrics.PromptTokens.WithLabelValues(src.Name).Add(float64(res.PromptTokens))
	g.Metrics.CachedTokens.WithLabelValues(src.Name).Add(float64(res.CachedTokens))
	g.Metrics.OutputTokens.WithLabelValues(src.Name).Add(float64(res.OutputTokens))
	if res.Outcome == admission.ServerFailed {
		log.Warn("model server failed", "cause", cause)
		// The slot is already free. Recording the failure must not be
		// cut short by the client having gone away.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := g.DeadLetters.Add(ctx, admission.DeadLetter{Request: areq, Reason: cause, FailedAt: time.Now()}); err != nil {
			log.Error("could not record dead letter", "error", err)
		}
	}
	finish(res.Outcome.String())
}

// refuse answers a request that never got a slot and names the outcome.
func (g *gateway) refuse(w http.ResponseWriter, r *http.Request, err error) string {
	switch {
	case r.Context().Err() != nil:
		return "canceled" // the client left the line; nobody is listening
	case errors.Is(err, admission.ErrTooLarge):
		openai.WriteError(w, http.StatusBadRequest, openai.ErrInvalidRequest,
			"the prompt is longer than any model server can hold")
		return "too_large"
	case errors.Is(err, admission.ErrNoServers):
		w.Header().Set("Retry-After", "5")
		openai.WriteError(w, http.StatusServiceUnavailable, openai.ErrOverloaded, "no model server is available")
		return "no_servers"
	default:
		g.Log.Error("admission failed", "error", err)
		openai.WriteError(w, http.StatusInternalServerError, "api_error", "the gateway could not queue the request")
		return "gateway_error"
	}
}

// forward sends the request to server and copies the reply to the client.
// It returns what happened and, for a server failure, why.
func (g *gateway) forward(w http.ResponseWriter, r *http.Request, server core.Server, body []byte, areq admission.Request, lease admission.Lease, start time.Time) (admission.Result, string) {
	res := admission.Result{PromptTokens: areq.PromptTokens}
	failed := func(cause string) (admission.Result, string) {
		res.Outcome = admission.ServerFailed
		openai.WriteError(w, http.StatusBadGateway, openai.ErrUpstream, "the model server failed: "+cause)
		return res, cause
	}

	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return failed(err.Error())
	}
	up.Header.Set("Content-Type", "application/json")
	up.Header.Set("X-Request-Id", areq.ID)
	resp, err := g.Upstream.Do(up)
	if err != nil {
		if r.Context().Err() != nil {
			res.Outcome = admission.Canceled
			return res, ""
		}
		return failed(err.Error())
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 500:
		return failed("it answered " + resp.Status)
	case resp.StatusCode >= 400:
		// The server says the request itself is wrong. Pass its answer on.
		res.Outcome = admission.Rejected
		copyHeader(w, resp, "Content-Type")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return res, ""
	}

	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "text/event-stream" {
		return g.stream(w, r, resp, areq, lease, start, res)
	}

	// A whole, unstreamed reply.
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		if r.Context().Err() != nil {
			res.Outcome = admission.Canceled
			return res, ""
		}
		return failed("its reply was cut off: " + err.Error())
	}
	var whole openai.Chunk
	if json.Unmarshal(reply, &whole) == nil {
		useServerCount(&res, whole.Usage)
	}
	copyHeader(w, resp, "Content-Type")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(reply)
	res.Outcome = admission.Completed
	return res, ""
}

// stream copies a streamed reply to the client one event at a time.
func (g *gateway) stream(w http.ResponseWriter, r *http.Request, resp *http.Response, areq admission.Request, lease admission.Lease, start time.Time, res admission.Result) (admission.Result, string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	_ = flusher.Flush()

	events := openai.NewEventReader(resp.Body)
	sawOutput := false
	for {
		data, err := events.Next()
		if err != nil {
			if r.Context().Err() != nil {
				res.Outcome = admission.Canceled
				return res, ""
			}
			// The client has already been told 200, so the failure
			// travels as an error event and the stream ends without
			// its closing [DONE].
			cause := "its reply was cut off: " + err.Error()
			fail, _ := json.Marshal(openai.ErrorBody{Error: openai.Error{
				Message: "the model server failed: " + cause, Type: openai.ErrUpstream, Code: http.StatusBadGateway,
			}})
			_ = openai.WriteEvent(w, fail)
			_ = flusher.Flush()
			res.Outcome = admission.ServerFailed
			return res, cause
		}

		done := string(data) == openai.Done
		var chunk openai.Chunk
		hasOutput := false
		if !done && json.Unmarshal(data, &chunk) == nil {
			hasOutput = len(chunk.Choices) > 0 && chunk.Choices[0].Delta.HasOutput()
			useServerCount(&res, chunk.Usage)
		}

		if err := openai.WriteEvent(w, data); err != nil {
			res.Outcome = admission.Canceled
			return res, ""
		}
		_ = flusher.Flush()

		if done {
			res.Outcome = admission.Completed
			return res, ""
		}
		if hasOutput {
			if chunk.Usage == nil {
				// Without the server's own count, one event with text
				// counts as one token.
				res.OutputTokens++
			}
			if !sawOutput {
				sawOutput = true
				g.Metrics.FirstToken.WithLabelValues(areq.Source.Name).Observe(time.Since(start).Seconds())
			}
			lease.Grow(res.OutputTokens)
		}
	}
}

// useServerCount replaces the gateway's estimates with the server's counts.
func useServerCount(res *admission.Result, u *openai.Usage) {
	if u == nil {
		return
	}
	res.PromptTokens, res.CachedTokens, res.OutputTokens = u.PromptTokens, u.Cached(), u.CompletionTokens
}

func copyHeader(w http.ResponseWriter, resp *http.Response, name string) {
	if v := resp.Header.Get(name); v != "" {
		w.Header().Set(name, v)
	}
}

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}
