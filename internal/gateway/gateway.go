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
//  5. Release the slot. If the server failed, wait a moment and go back to
//     step 3, avoiding that server. What the next server is asked depends
//     on how much of the reply the client already has (failover.go).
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
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/auth"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/metrics"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/registry"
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
	// Servers, if set, is the list of model servers. The gateway tells it
	// how each try on a server went, so that a server that keeps failing
	// is set aside, and GET /debug/servers shows the list.
	Servers *registry.Live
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
	// StallTimeout is the same limit once the server has begun its
	// reply. A server reads a long prompt in silence, and never goes
	// silent for long between two pieces of a reply, so this one can be
	// much shorter. 0 means IdleTimeout applies throughout.
	StallTimeout time.Duration
	Log          *slog.Logger
}

// New returns the gateway's HTTP handler.
func New(d Deps) http.Handler {
	g := &gateway{Deps: d, running: make(map[core.ServerID]int)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.Handle("GET /metrics", promhttp.HandlerFor(d.Gatherer, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /v1/models", g.withSource(g.handleModels))
	mux.HandleFunc("POST /v1/chat/completions", g.withSource(g.handleChat))
	mux.HandleFunc("GET /debug/admission", g.withSource(g.handleSnapshot))
	if d.Heartbeats != nil {
		mux.Handle("PUT /servers/{id}", d.Heartbeats)
	}
	if d.Servers != nil {
		mux.HandleFunc("GET /debug/servers", g.withSource(g.handleServers))
		mux.HandleFunc("GET /debug/targets", g.withSource(g.handleTargets))
	}
	return mux
}

type gateway struct {
	Deps

	mu sync.Mutex
	// running counts, by server, the tries this gateway has in flight.
	running map[core.ServerID]int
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

// handleServers lists every model server the gateway knows of, with its
// state and how many tries this gateway has running on it. Unlike
// /debug/admission it includes servers that are given no requests: ones
// that are starting or draining, and ones set aside for failing.
func (g *gateway) handleServers(w http.ResponseWriter, _ *http.Request, _ core.Source) {
	type server struct {
		registry.Status
		Running int `json:"running"`
	}
	known := g.Servers.Known()
	servers := make([]server, len(known))
	g.mu.Lock()
	for i, s := range known {
		servers[i] = server{Status: s, Running: g.running[s.ID]}
	}
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"servers": servers})
}

// handleTargets lists the model servers in the form Prometheus reads to
// learn what to collect numbers from (its "HTTP service discovery": a JSON
// list of addresses, each with labels to put on everything read there).
//
// Model servers come and go as the autoscaler starts and stops them, so
// their addresses cannot be written into Prometheus's config. The gateway
// already knows every one of them from its heartbeats. A server that stops
// leaves this list when it leaves the gateway's, and Prometheus stops
// asking it, where a fixed list would show a stopped server as broken.
func (g *gateway) handleTargets(w http.ResponseWriter, _ *http.Request, _ core.Source) {
	type target struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	targets := []target{} // an empty list is "[]" to Prometheus, not "null"
	for _, s := range g.Servers.Known() {
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" {
			continue
		}
		targets = append(targets, target{
			Targets: []string{u.Host},
			Labels:  map[string]string{"__scheme__": u.Scheme, "server": string(s.ID), "cloud": string(s.Cloud)},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(targets)
}

// tried tells the list of servers how a try went and when it began, so
// that a server that keeps failing is set aside (registry.Live.Tried).
func (g *gateway) tried(server core.ServerID, began time.Time, outcome admission.Outcome) {
	if g.Servers == nil {
		return
	}
	switch outcome {
	case admission.ServerFailed:
		g.Servers.Tried(server, began, true)
	case admission.Completed, admission.Rejected:
		// A server that refuses a request as invalid is working.
		g.Servers.Tried(server, began, false)
	case admission.Canceled:
		// The client left. That says nothing about the server.
	}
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
	// fails is followed by another, on another server when there is one,
	// and the client is not told. How the next try is asked depends on
	// what the client already has of the reply (failover.go):
	//
	//   nothing         the same request again
	//   only reasoning  the same request again, so the model thinks again
	//   reply text      the request with that text attached, and the
	//                   server is asked to write on from it
	//
	// Only when every try has failed, or the reply cannot be carried on,
	// does the client see a failure.
	var (
		res     admission.Result
		cause   string    // why the last try failed, if it did
		out     delivered // what the client has been sent of the reply
		tryBody = body    // what the next try sends the model server
	)
	asked, limit := areq.PromptTokens, areq.MaxOutputTokens
	for {
		lease, err := g.Admitter.Admit(r.Context(), areq)
		if err != nil {
			if out.stage == unsent {
				finish(g.refuse(w, r, err))
				return
			}
			// Part of the reply is with the client, so this can no
			// longer be answered with an HTTP error.
			if r.Context().Err() != nil {
				res.Outcome, cause = admission.Canceled, ""
			} else {
				cause = "no model server could carry the reply on: " + err.Error()
			}
			break
		}
		server := lease.Server()
		if areq.Attempt == 1 {
			g.Metrics.QueueWait.WithLabelValues(src.Priority.String()).Observe(time.Since(start).Seconds())
		} else if out.stage != unsent {
			g.Metrics.Resumes.WithLabelValues(string(src.Name)).Inc()
			log.Info("carrying the reply on with another try", "server", server.ID, "attempt", areq.Attempt, "tokens_with_the_client", out.tokens)
		}
		res, cause = g.attempt(w, r, lease, tryBody, req.Stream, areq, start, &out)
		if res.Outcome != admission.ServerFailed {
			break
		}
		g.Metrics.ServerFailures.WithLabelValues(string(server.ID)).Inc()
		log.Warn("model server failed", "server", server.ID, "attempt", areq.Attempt, "cause", cause)
		if out.stage == opaque || areq.Attempt >= g.MaxAttempts {
			break
		}
		if out.stage == writing {
			if tryBody, err = carryOn(body, &out); err != nil {
				cause += "; and the reply cannot be carried on: " + err.Error()
				break
			}
			// The next server reads the prompt and the reply so far,
			// and what is left of the client's cap is what it may add.
			areq.PromptTokens = asked + out.handed()
			if limit > 0 {
				areq.MaxOutputTokens = max(1, limit-out.handed())
			}
		}
		g.backoff(r.Context(), areq.Attempt)
		areq.Attempt++
		areq.Avoid = append(areq.Avoid, server.ID)
	}

	// The slot is already free here: recording the outcome must not hold it.
	g.Metrics.PromptTokens.WithLabelValues(string(src.Name)).Add(float64(res.PromptTokens))
	g.Metrics.CachedTokens.WithLabelValues(string(src.Name)).Add(float64(res.CachedTokens))
	g.Metrics.OutputTokens.WithLabelValues(string(src.Name)).Add(float64(res.OutputTokens))
	if cause != "" {
		message := "the model server failed: " + cause
		if out.stage != unsent {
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
	outcome := res.Outcome
	if cause != "" {
		// The client was told the model server failed, whatever the
		// last try itself is put down as. A server that refuses to
		// carry a reply on is not counted as failing, for one.
		outcome = admission.ServerFailed
	}
	finish(outcome.String())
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

// errGone is why a try is dropped when the model server says nothing and
// its heartbeats have stopped too.
var errGone = errors.New("the model server's heartbeats stopped")

// attempt runs the request once on the leased server and gives the slot
// back before it returns. It reports what happened and, if the try failed,
// why. What it wrote to the client is noted in out. Until out says
// something was sent, the client knows nothing of this try.
func (g *gateway) attempt(w http.ResponseWriter, r *http.Request, lease admission.Lease, body []byte, streamed bool, areq admission.Request, start time.Time, out *delivered) (res admission.Result, cause string) {
	server := lease.Server()
	g.count(server.ID, 1)
	sent := time.Now()
	// The slot goes back however this function ends. If the code below
	// panics, the result still says ServerFailed because nothing better
	// is known.
	res = admission.Result{Outcome: admission.ServerFailed, PromptTokens: areq.PromptTokens}
	defer func() {
		// The list of servers hears how the try went before the slot
		// is free, so that the request which takes the slot next is
		// not sent to a server that has just been found failing.
		g.tried(server.ID, sent, res.Outcome)
		lease.Release(res)
		g.count(server.ID, -1)
	}()
	// later is true for a try that follows one the client has seen part
	// of. Its reply is joined onto that part.
	later := out.stage != unsent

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
	//
	// The limit is long until the reply begins, because a server reads a
	// long prompt in silence, and short from then on (began).
	limit := g.IdleTimeout
	// heardTimes counts how often the server has sent something.
	var heardTimes atomic.Int64
	listen, heard, began := func() {}, func() {}, func() {}
	if streamed {
		quiet := time.AfterFunc(time.Hour, func() { cancel(errQuiet) })
		quiet.Stop()
		defer quiet.Stop()
		listen = func() {
			if limit > 0 {
				quiet.Reset(limit)
			}
		}
		heard = func() {
			heardTimes.Add(1)
			quiet.Stop()
		}
		began = func() {
			if g.StallTimeout > 0 {
				limit = g.StallTimeout
			}
			if g.Servers != nil {
				g.Servers.Began(server.ID, sent)
			}
		}
	}
	// The limits above are long, because a healthy server is silent while
	// it reads a long prompt. A server that registered itself gives a
	// second sign of life, its heartbeats. When those have stopped and
	// the server says nothing on this try either, the server is gone or
	// the way to it is, as when the link between two clouds breaks: the
	// connection stays open and nothing arrives on it. Then the try is
	// given up within three times drop_after, and not after minutes.
	//
	// The list is asked once every drop_after, and it takes two answers
	// in a row that the heartbeats have stopped, with nothing heard on
	// the try in between. Two, because a gateway that was itself held up
	// for a few seconds finds every heartbeat late when it runs on, and
	// the heartbeats that arrive next put that right. A reply that keeps
	// arriving from a server whose heartbeats have stopped is left to
	// finish: that server is plainly alive. This holds for an unstreamed
	// reply too, which has no limit on its silence at all.
	if g.Servers != nil && g.Servers.DropAfter() > 0 {
		go func() {
			ask := time.NewTicker(g.Servers.DropAfter())
			defer ask.Stop()
			var stopped int
			var last int64
			for {
				select {
				case <-ctx.Done():
					return
				case <-ask.C:
				}
				now := heardTimes.Load()
				if g.Servers.Silent(server.ID) && now == last {
					stopped++
				} else {
					stopped = 0
				}
				last = now
				if stopped == 2 {
					cancel(errGone)
					return
				}
			}
		}()
	}
	// broke names what went wrong when talking to the server failed.
	broke := func(what string, err error) string {
		switch {
		case r.Context().Err() != nil:
			res.Outcome = admission.Canceled
			return ""
		case context.Cause(ctx) == errGone:
			return "its heartbeats stopped and it sent nothing"
		case context.Cause(ctx) == errQuiet:
			return "it sent nothing for " + limit.String()
		default:
			return what + err.Error()
		}
	}

	up, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return res, err.Error()
	}
	up.Header.Set("Content-Type", "application/json")
	up.Header.Set("X-Request-Id", string(areq.ID))
	listen()
	resp, err := g.Upstream.Do(up)
	heard()
	if err != nil {
		// broke may change res, so it is called before res is returned.
		cause = broke("", err)
		return res, cause
	}
	defer resp.Body.Close()

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case resp.StatusCode >= 500:
		return res, "it answered " + resp.Status
	case resp.StatusCode >= 400 && later:
		// The client already has part of the reply, so what is refused
		// here is the gateway's own request to carry it on. Another
		// server would refuse it too.
		res.Outcome = admission.Rejected
		return res, "it would not carry the reply on: it answered " + resp.Status
	case resp.StatusCode >= 400:
		// The server says the request itself is wrong. Pass its answer on.
		res.Outcome = admission.Rejected
		copyHeader(w, resp, "Content-Type")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return res, ""
	case mediaType == "text/event-stream":
		events := openai.NewEventReader(resp.Body)
		next := func() ([]byte, error) {
			listen()
			defer heard()
			return events.Next()
		}
		cause = g.stream(w, next, broke, began, lease, &res, areq.Source.Name, start, out)
		return res, cause
	case later:
		return res, "it answered a streamed request with an unstreamed reply"
	}

	// A whole, unstreamed reply.
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		cause = broke("its reply was cut off: ", err)
		return res, cause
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

// count adds n to the tries running on a server.
func (g *gateway) count(server core.ServerID, n int) {
	g.Metrics.InFlight.WithLabelValues(string(server)).Add(float64(n))
	g.mu.Lock()
	g.running[server] += n
	if g.running[server] == 0 {
		delete(g.running, server)
	}
	g.mu.Unlock()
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
