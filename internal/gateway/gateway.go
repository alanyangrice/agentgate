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
//     event by event (attempt).
//  5. Release the slot. If the server failed before any reply text reached
//     the client, wait a moment and go back to step 3, avoiding that server.
//  6. Record what happened.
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
	mathrand "math/rand/v2"
	"mime"
	"net/http"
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
	// Heartbeats, if set, serves PUT /servers/{id}, where model servers
	// register themselves and say they are still alive.
	Heartbeats http.Handler
	// Models is the list of model names GET /v1/models reports.
	Models []string
	// MaxBodyBytes caps the size of a request body.
	MaxBodyBytes int64
	// Upstream is the HTTP client used to reach model servers.
	Upstream *http.Client
	// MaxAttempts is how many times one request may be tried on a model
	// server before the gateway gives up. Below 2 means one try.
	MaxAttempts int
	// RetryBackoff is the longest wait before the second try. The wait
	// doubles for each try after that.
	RetryBackoff time.Duration
	// IdleTimeout is how long a model server may send nothing during a
	// streamed reply before it counts as failed. 0 means no limit.
	IdleTimeout time.Duration
	Log         *slog.Logger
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
	if d.Heartbeats != nil {
		mux.Handle("PUT /servers/{id}", d.Heartbeats)
	}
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
	w.Header().Set("X-Request-Id", string(id))
	log := g.Log.With("request_id", id, "source", src.Name)
	finish := func(outcome string) {
		g.Metrics.Requests.WithLabelValues(string(src.Name), outcome).Inc()
		g.Metrics.Duration.WithLabelValues(string(src.Name)).Observe(time.Since(start).Seconds())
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
	areq.Prefixes, areq.Conversation = fingerprint(req)
	// Each pass of this loop is one try on one model server. A try that
	// fails before any of the reply has reached the client leaves no trace
	// the client can see, so the request goes back in line for another
	// server. Once reply text is out, the failure is the client's to see:
	// carrying a half-sent reply on to another server is phase 3.
	var (
		res   admission.Result
		cause string // why the last try failed, if it did
		sent  bool   // whether any of the reply has been written to the client
	)
	for {
		lease, err := g.Admitter.Admit(r.Context(), areq)
		if err != nil {
			finish(g.refuse(w, r, err))
			return
		}
		if areq.Attempt == 1 {
			g.Metrics.QueueWait.WithLabelValues(src.Priority.String()).Observe(time.Since(start).Seconds())
		}
		server := lease.Server()
		res, cause, sent = g.attempt(w, r, lease, body, req.Stream, areq, start)
		if res.Outcome != admission.ServerFailed {
			break
		}
		g.Metrics.ServerFailures.WithLabelValues(string(server.ID)).Inc()
		log.Warn("model server failed", "server", server.ID, "attempt", areq.Attempt, "cause", cause)
		if sent || areq.Attempt >= g.MaxAttempts {
			break
		}
		g.backoff(r.Context(), areq.Attempt)
		areq.Attempt++
		areq.Avoid = append(areq.Avoid, server.ID)
	}

	// The slot is already free here: recording the outcome must not hold it.
	g.Metrics.PromptTokens.WithLabelValues(string(src.Name)).Add(float64(res.PromptTokens))
	g.Metrics.CachedTokens.WithLabelValues(string(src.Name)).Add(float64(res.CachedTokens))
	g.Metrics.OutputTokens.WithLabelValues(string(src.Name)).Add(float64(res.OutputTokens))
	if res.Outcome == admission.ServerFailed {
		message := "the model server failed: " + cause
		if sent {
			// The client has already been told 200, so the failure
			// travels as an error event and the stream ends without
			// its closing [DONE].
			fail, _ := json.Marshal(openai.ErrorBody{Error: openai.Error{
				Message: message, Type: openai.ErrUpstream, Code: http.StatusBadGateway,
			}})
			_ = openai.WriteEvent(w, fail)
			_ = http.NewResponseController(w).Flush()
		} else {
			openai.WriteError(w, http.StatusBadGateway, openai.ErrUpstream, message)
		}
		// Recording the failure must not be cut short by the client
		// having gone away.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := g.DeadLetters.Add(ctx, admission.DeadLetter{Request: areq, Reason: cause, FailedAt: time.Now()}); err != nil {
			log.Error("could not record dead letter", "error", err)
		}
	}
	finish(res.Outcome.String())
}

// backoff waits before the next try. The wait doubles with each failed
// try. A random part of it is cut off, so that requests which failed
// together do not all return together and knock over the server that is
// still standing. If the client leaves, the wait ends at once and the next
// Admit sees that the client is gone.
func (g *gateway) backoff(ctx context.Context, failedTries int) {
	wait := g.RetryBackoff << (failedTries - 1)
	wait -= mathrand.N(wait/2 + 1)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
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

// errQuiet is why a try is dropped when the model server stops sending.
var errQuiet = errors.New("the model server went quiet")

// attempt runs the request once on the leased server and gives the slot
// back before it returns. It reports what happened, why the server failed
// if it did, and whether any of the reply was written to the client. Until
// something is written, the client knows nothing of this try.
func (g *gateway) attempt(w http.ResponseWriter, r *http.Request, lease admission.Lease, body []byte, streamed bool, areq admission.Request, start time.Time) (res admission.Result, cause string, sent bool) {
	server := lease.Server()
	inFlight := g.Metrics.InFlight.WithLabelValues(string(server.ID))
	inFlight.Inc()
	// The slot goes back however this function ends. If the code below
	// panics, the result still says ServerFailed because nothing better
	// is known.
	res = admission.Result{Outcome: admission.ServerFailed, PromptTokens: areq.PromptTokens}
	defer func() {
		lease.Release(res)
		inFlight.Dec()
	}()

	// ctx ends when the client leaves, when the server goes quiet, and
	// when this try is over. Ending it drops the call to the model server,
	// which then stops generating. So a try the gateway has given up on is
	// never left running beside its retry.
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	// The clock on the server's silence runs only while the gateway is
	// waiting to hear from it: listen starts it before each wait and heard
	// stops it after. In between the gateway is writing to the client,
	// and a client that reads slowly must not be held against the server.
	// An unstreamed reply is silent until it is complete, so silence says
	// nothing there and no clock runs.
	listen, heard := func() {}, func() {}
	if streamed && g.IdleTimeout > 0 {
		quiet := time.AfterFunc(g.IdleTimeout, func() { cancel(errQuiet) })
		defer quiet.Stop()
		listen = func() { quiet.Reset(g.IdleTimeout) }
		heard = func() { quiet.Stop() }
	}
	// broke names what went wrong when talking to the server failed.
	broke := func(what string, err error) string {
		switch {
		case r.Context().Err() != nil:
			res.Outcome = admission.Canceled
			return ""
		case context.Cause(ctx) == errQuiet:
			return "it sent nothing for " + g.IdleTimeout.String()
		default:
			return what + err.Error()
		}
	}

	up, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return res, err.Error(), false
	}
	up.Header.Set("Content-Type", "application/json")
	up.Header.Set("X-Request-Id", string(areq.ID))
	resp, err := g.Upstream.Do(up)
	heard()
	if err != nil {
		// broke may change res, so it is called before res is returned.
		cause = broke("", err)
		return res, cause, false
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 500:
		return res, "it answered " + resp.Status, false
	case resp.StatusCode >= 400:
		// The server says the request itself is wrong. Pass its answer on.
		res.Outcome = admission.Rejected
		copyHeader(w, resp, "Content-Type")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return res, "", true
	}

	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "text/event-stream" {
		events := openai.NewEventReader(resp.Body)
		next := func() ([]byte, error) {
			listen()
			defer heard()
			return events.Next()
		}
		cause, sent = g.stream(w, next, broke, lease, &res, areq.Source.Name, start)
		return res, cause, sent
	}

	// A whole, unstreamed reply.
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		cause = broke("its reply was cut off: ", err)
		return res, cause, false
	}
	var whole openai.Chunk
	if json.Unmarshal(reply, &whole) == nil {
		useServerCount(&res, whole.Usage)
	}
	copyHeader(w, resp, "Content-Type")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(reply)
	res.Outcome = admission.Completed
	return res, "", true
}

// stream copies a streamed reply to the client one event at a time. It
// writes the outcome to res, and reports why the server failed, if it did,
// and whether anything was written to the client.
func (g *gateway) stream(w http.ResponseWriter, next func() ([]byte, error), broke func(string, error) string, lease admission.Lease, res *admission.Result, source core.SourceName, start time.Time) (cause string, sent bool) {
	flusher := http.NewResponseController(w)
	// send writes one event to the client. The first call also sends the
	// headers, and from then on the reply cannot be taken back.
	send := func(data []byte) error {
		if !sent {
			sent = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
		}
		if err := openai.WriteEvent(w, data); err != nil {
			return err
		}
		_ = flusher.Flush()
		return nil
	}

	// A reply opens with events that carry nothing yet, such as the one
	// that only names the role. They are held back until the first event
	// that carries something. A server that fails before then has shown
	// the client nothing, so the request can still be retried elsewhere.
	var held [][]byte
	sawOutput, refused := false, false
	for {
		data, err := next()
		if err != nil {
			return broke("its reply was cut off: ", err), sent
		}

		done := string(data) == openai.Done
		var event struct {
			Choices []struct {
				Delta map[string]json.RawMessage `json:"delta"`
			} `json:"choices"`
			Usage *openai.Usage `json:"usage"`
			Error *openai.Error `json:"error"`
		}
		readable := json.Unmarshal(data, &event) == nil
		if event.Error != nil {
			// vLLM reports a failure in mid-reply as an error event,
			// and then still closes the stream with [DONE]. The
			// event's code is an HTTP status. In the 400s the server
			// is refusing the request, which is passed on like any
			// other event. Anything else is the server failing, and
			// the client must not be handed that [DONE].
			if code, _ := event.Error.Code.(float64); code < 400 || code >= 500 {
				return "it reported: " + event.Error.Message, sent
			}
			refused = true
		}
		// An event has output if its delta holds anything besides the
		// role and empty values. The gateway does not need to know the
		// field's name, so a kind of output it has never heard of, such
		// as a new name for reasoning, is passed on at once like text.
		hasOutput := false
		for _, choice := range event.Choices {
			for field, value := range choice.Delta {
				if v := string(value); field != "role" && v != `""` && v != "null" {
					hasOutput = true
				}
			}
		}
		useServerCount(res, event.Usage)

		if !sent && readable && !hasOutput && event.Error == nil {
			held = append(held, data)
			continue
		}
		for _, d := range append(held, data) {
			if send(d) != nil {
				res.Outcome = admission.Canceled
				return "", sent
			}
		}
		held = nil

		if done {
			res.Outcome = admission.Completed
			if refused {
				res.Outcome = admission.Rejected
			}
			return "", sent
		}
		if hasOutput {
			if event.Usage == nil {
				// Without the server's own count, one event with output
				// counts as one token.
				res.OutputTokens++
			}
			if !sawOutput {
				sawOutput = true
				g.Metrics.FirstToken.WithLabelValues(string(source)).Observe(time.Since(start).Seconds())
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

func newRequestID() admission.RequestID {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return admission.RequestID("req_" + hex.EncodeToString(b[:]))
}
