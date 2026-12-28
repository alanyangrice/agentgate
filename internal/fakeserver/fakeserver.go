// Package fakeserver is a stand-in for a vLLM model server. It speaks the
// same OpenAI-compatible API and produces made-up text at a set speed, so
// the gateway can be built and broken on a laptop with no GPU.
//
// Its behaviour can be changed while it runs, from Go (SetBehavior) or over
// HTTP (PUT /fake/behavior), so a test can make a server slow, failing or
// dying mid-reply at a chosen moment.
package fakeserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

// Behavior is how the server acts on each request. Zero values mean
// "instant" or "off".
type Behavior struct {
	// TokensPerSecond is how fast reply tokens are produced. 0 means no
	// delay between tokens.
	TokensPerSecond float64 `json:"tokens_per_second"`
	// PromptTokensPerSecond is how fast the prompt is read before the
	// first reply token. 0 means the prompt is read instantly.
	PromptTokensPerSecond float64 `json:"prompt_tokens_per_second"`
	// ReplyTokens is the reply length when the request sets no cap.
	ReplyTokens int `json:"reply_tokens"`
	// FailStatus, if set, makes every request fail with this HTTP status
	// before any reply text.
	FailStatus int `json:"fail_status"`
	// DropAfterTokens, if above 0, cuts the connection after that many
	// reply tokens, as a server that dies mid-reply would.
	DropAfterTokens int `json:"drop_after_tokens"`
}

// Config is the server's fixed setup.
type Config struct {
	// Model is the model name the server reports and answers for.
	Model string
	// StartupDelay is how long the server answers "not ready" after it
	// is created, as a real server does while it loads its model.
	StartupDelay time.Duration
	// Behavior is the starting behaviour.
	Behavior Behavior
}

// Stats counts what has happened to the server's chat requests.
type Stats struct {
	// Started is requests accepted for generation.
	Started int `json:"started"`
	// Completed is replies sent in full.
	Completed int `json:"completed"`
	// Canceled is replies stopped because the caller went away.
	Canceled int `json:"canceled"`
	// Dropped is replies the server cut itself, by DropAfterTokens.
	Dropped int `json:"dropped"`
	// InFlight is replies being generated now.
	InFlight int `json:"in_flight"`
}

// Server is one fake model server.
type Server struct {
	model   string
	readyAt time.Time
	mux     *http.ServeMux

	mu       sync.Mutex
	behavior Behavior
	stats    Stats
}

// New creates a fake server. Serve it with Handler.
func New(cfg Config) *Server {
	if cfg.Model == "" {
		cfg.Model = "fake-model"
	}
	if cfg.Behavior.ReplyTokens <= 0 {
		cfg.Behavior.ReplyTokens = 64
	}
	s := &Server{
		model:    cfg.Model,
		readyAt:  time.Now().Add(cfg.StartupDelay),
		mux:      http.NewServeMux(),
		behavior: cfg.Behavior,
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	s.mux.HandleFunc("GET /fake/stats", s.handleStats)
	s.mux.HandleFunc("PUT /fake/behavior", s.handleBehavior)
	return s
}

// Handler serves the fake server's API.
func (s *Server) Handler() http.Handler { return s.mux }

// SetBehavior changes how later requests are handled. Replies already
// being generated keep the behaviour they started with.
func (s *Server) SetBehavior(b Behavior) {
	if b.ReplyTokens <= 0 {
		b.ReplyTokens = 64
	}
	s.mu.Lock()
	s.behavior = b
	s.mu.Unlock()
}

// Stats returns the counters at this moment.
func (s *Server) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

func (s *Server) ready() bool { return !time.Now().Before(s.readyAt) }

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if !s.ready() {
		http.Error(w, "loading model", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"object": "list",
		"data":   []map[string]any{{"id": s.model, "object": "model", "owned_by": "fake"}},
	})
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.Stats())
}

func (s *Server) handleBehavior(w http.ResponseWriter, r *http.Request) {
	var b Behavior
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrInvalidRequest, err.Error())
		return
	}
	s.SetBehavior(b)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if !s.ready() {
		openai.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "loading model")
		return
	}
	var req openai.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrInvalidRequest, "bad JSON: "+err.Error())
		return
	}
	if req.Model != s.model {
		openai.WriteError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("the model %q does not exist", req.Model))
		return
	}

	s.mu.Lock()
	b := s.behavior
	s.mu.Unlock()
	if b.FailStatus != 0 {
		openai.WriteError(w, b.FailStatus, "internal_error", "fake server told to fail")
		return
	}

	n, finish := b.ReplyTokens, "stop"
	if limit := req.MaxOutputTokens(); limit > 0 && limit < n {
		n, finish = limit, "length"
	}
	usage := &openai.Usage{PromptTokens: tokens.Rough{}.PromptTokens(req)}

	s.count(func(st *Stats) { st.Started++; st.InFlight++ })
	outcome := s.generate(r.Context(), w, req, b, n, finish, usage)
	s.count(func(st *Stats) {
		st.InFlight--
		switch outcome {
		case completed:
			st.Completed++
		case canceled:
			st.Canceled++
		case dropped:
			st.Dropped++
		}
	})
	if outcome == dropped {
		// Closes the connection without finishing the reply.
		panic(http.ErrAbortHandler)
	}
}

type outcome int

const (
	completed outcome = iota
	canceled
	dropped
)

// generate produces the reply and reports how it ended.
func (s *Server) generate(ctx context.Context, w http.ResponseWriter, req openai.ChatRequest, b Behavior, n int, finish string, usage *openai.Usage) outcome {
	// pause waits for d and reports false if the caller went away first.
	pause := func(d time.Duration) bool {
		if d <= 0 {
			return ctx.Err() == nil
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}

	var perToken time.Duration
	if b.TokensPerSecond > 0 {
		perToken = time.Duration(float64(time.Second) / b.TokensPerSecond)
	}
	if b.PromptTokensPerSecond > 0 {
		reading := time.Duration(float64(usage.PromptTokens) / b.PromptTokensPerSecond * float64(time.Second))
		if !pause(reading) {
			return canceled
		}
	}

	id := fmt.Sprintf("chatcmpl-fake-%d", time.Now().UnixNano())
	chunk := func(delta *openai.Message, finishReason *string) openai.Chunk {
		return openai.Chunk{
			ID: id, Object: "chat.completion.chunk", Created: time.Now().Unix(), Model: s.model,
			Choices: []openai.Choice{{Delta: delta, FinishReason: finishReason}},
		}
	}

	if !req.Stream {
		text := ""
		for i := range n {
			if !pause(perToken) {
				return canceled
			}
			text += word(i)
		}
		usage.CompletionTokens, usage.TotalTokens = n, usage.PromptTokens+n
		writeJSON(w, openai.Chunk{
			ID: id, Object: "chat.completion", Created: time.Now().Unix(), Model: s.model,
			Choices: []openai.Choice{{Message: &openai.Message{Role: "assistant", Content: text}, FinishReason: &finish}},
			Usage:   usage,
		})
		return completed
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	send := func(v any) {
		data, _ := json.Marshal(v)
		_ = openai.WriteEvent(w, data)
		_ = rc.Flush()
	}

	send(chunk(&openai.Message{Role: "assistant"}, nil))
	for i := range n {
		if b.DropAfterTokens > 0 && i == b.DropAfterTokens {
			return dropped
		}
		if !pause(perToken) {
			return canceled
		}
		send(chunk(&openai.Message{Content: word(i)}, nil))
	}
	send(chunk(&openai.Message{}, &finish))
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		usage.CompletionTokens, usage.TotalTokens = n, usage.PromptTokens+n
		last := chunk(nil, nil)
		last.Choices, last.Usage = []openai.Choice{}, usage
		send(last)
	}
	_ = openai.WriteEvent(w, []byte(openai.Done))
	_ = rc.Flush()
	return completed
}

func (s *Server) count(f func(*Stats)) {
	s.mu.Lock()
	f(&s.stats)
	s.mu.Unlock()
}

// word is the i-th token of every reply. Replies are the same on every
// server, so a test can check that a reply arrived whole and in order.
func word(i int) string {
	return fmt.Sprintf("tok%d ", i)
}

// Reply is the full text of a reply of n tokens.
func Reply(n int) string {
	text := ""
	for i := range n {
		text += word(i)
	}
	return text
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
