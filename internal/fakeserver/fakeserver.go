// Package fakeserver is a stand-in for a vLLM model server. It speaks the
// same OpenAI-compatible API and produces made-up text at a set speed, so
// the gateway can be built and broken on a laptop with no GPU.
//
// Its behaviour can be changed while it runs, from Go (SetBehavior) or over
// HTTP (PUT /fake/behavior), so a test can make a server slow, failing,
// hanging or dying mid-reply at a chosen moment.
//
// It also models the two things about a GPU's memory that the gateway's
// design depends on (memory.go): a limit on how many tokens the running
// requests may hold, and a cache of prompts it has already read.
//
// A reply is a fixed run of pieces: some reasoning if asked for, then the
// text "tok0 tok1 ...", then a tool call if asked for. It is the same on
// every server, so a reply that was begun on one server and carried on by
// another can be checked piece by piece.
package fakeserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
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
	// ReplyTokens is how many tokens of text a reply has when the request
	// sets no cap. 0 means 64, or no text at all if the reply is a tool
	// call (ToolCallPieces), since a model often calls a tool without a
	// word.
	ReplyTokens int `json:"reply_tokens"`
	// FailStatus, if set, makes every request fail with this HTTP status
	// before any reply text.
	FailStatus int `json:"fail_status"`
	// DropAfterTokens, if above 0, cuts the connection after that many
	// reply tokens, as a server that dies mid-reply would.
	DropAfterTokens int `json:"drop_after_tokens"`
	// ErrorAfterTokens, if above 0, fails the reply after that many
	// tokens the way vLLM does when generation breaks: a streamed reply
	// gets an error event and then still ends with [DONE] on a healthy
	// connection. An unstreamed reply gets a 500.
	ErrorAfterTokens int `json:"error_after_tokens"`
	// StallAfterTokens, if above 0, sends nothing more after that many
	// reply tokens and keeps the connection open, as a server that hangs
	// would. The request ends only when the caller gives up. To hang
	// before the first token, set a very low PromptTokensPerSecond.
	StallAfterTokens int `json:"stall_after_tokens"`
	// ReasoningTokens, if above 0, opens every reply with that many
	// pieces of reasoning, sent the way vLLM sends a thinking model's
	// thoughts: in the delta's "reasoning" field, before any text.
	ReasoningTokens int `json:"reasoning_tokens"`
	// ToolCallPieces, if above 0, ends every reply with one tool call,
	// sent in that many events as vLLM streams one: first the call's ID
	// and name, then its arguments a fragment at a time. The reply then
	// finishes with "tool_calls".
	//
	// DropAfterTokens, ErrorAfterTokens and StallAfterTokens count
	// pieces of all three kinds, in the order they are sent.
	ToolCallPieces int `json:"tool_call_pieces"`
}

// Config is the server's fixed setup.
type Config struct {
	// Model is the model name the server reports and answers for.
	Model string
	// StartupDelay is how long the server answers "not ready" after it
	// is created, as a real server does while it loads its model.
	StartupDelay time.Duration
	// CacheTokens is how many tokens the running requests may hold in
	// memory together. 0 means no limit. See memory.go.
	CacheTokens int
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
	// Errored is replies the server failed itself, by ErrorAfterTokens.
	Errored int `json:"errored"`
	// Refused is requests answered with FailStatus. They are not counted
	// in Started.
	Refused int `json:"refused"`
	// Continued is how many of the started requests asked the server to
	// carry on a reply that another try had begun (continue_final_message).
	Continued int `json:"continued"`
	// InFlight is replies being generated now. A reply is counted out,
	// and counted as Completed or Errored, when the server has nothing
	// more to generate for it. That is just before the events that close
	// it are sent, so whoever reads the end of a reply finds it counted.
	InFlight int `json:"in_flight"`
	// PeakInFlight is the most replies that were being generated at the
	// same moment since the server started. The gateway promises to send
	// a server no more requests at once than it has slots, and this is
	// what the server itself saw of that.
	//
	// It can pass the slots for a moment when callers leave. The gateway
	// frees a slot the moment it drops its call, and the server stops the
	// reply only once it has noticed the caller is gone. The next request
	// can arrive in between.
	PeakInFlight int `json:"peak_in_flight"`
	// TokensHeld is how many tokens the running requests hold in memory
	// now.
	TokensHeld int `json:"tokens_held"`
	// Waited is how many requests could not start when they arrived,
	// because their prompt did not fit in memory beside the running
	// requests. They waited inside the server for room.
	Waited int `json:"waited"`
	// Preemptions is how many times a running request was stopped because
	// the replies outgrew memory. Each one costs that request a recompute
	// from the start. vLLM reports the same count as
	// vllm:num_preemptions_total.
	Preemptions int `json:"preemptions"`
	// PromptTokens is how many prompt tokens the server has taken in,
	// counted once the prompt has been read, and CachedPromptTokens is
	// how many of those it already held. GeneratedTokens is how many
	// reply tokens it has written, counted one by one. GET /metrics
	// reports the three under vLLM's names.
	PromptTokens       int `json:"prompt_tokens"`
	CachedPromptTokens int `json:"cached_prompt_tokens"`
	GeneratedTokens    int `json:"generated_tokens"`
}

// Server is one fake model server.
type Server struct {
	model   string
	readyAt time.Time
	mux     *http.ServeMux

	mu       sync.Mutex
	behavior Behavior
	stats    Stats
	memory   memory
	draining bool
}

// New creates a fake server. Serve it with Handler.
func New(cfg Config) *Server {
	if cfg.Model == "" {
		cfg.Model = "fake-model"
	}
	cfg.Behavior = cfg.Behavior.filled()
	s := &Server{
		model:    cfg.Model,
		readyAt:  time.Now().Add(cfg.StartupDelay),
		mux:      http.NewServeMux(),
		behavior: cfg.Behavior,
		memory:   memory{limit: cfg.CacheTokens},
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	s.mux.HandleFunc("GET /fake/stats", s.handleStats)
	s.mux.Handle("GET /metrics", s.metrics())
	s.mux.HandleFunc("PUT /fake/behavior", s.handleBehavior)
	s.mux.HandleFunc("PUT /fake/drain", s.handleDrain)
	return s
}

// Handler serves the fake server's API.
func (s *Server) Handler() http.Handler { return s.mux }

// SetBehavior changes how later requests are handled. Replies already
// being generated keep the behaviour they started with.
func (s *Server) SetBehavior(b Behavior) {
	b = b.filled()
	s.mu.Lock()
	s.behavior = b
	s.mu.Unlock()
}

// filled is the behaviour with the reply length it stands for when none
// was given.
func (b Behavior) filled() Behavior {
	if b.ReplyTokens <= 0 && b.ToolCallPieces <= 0 {
		b.ReplyTokens = 64
	}
	return b
}

// Stats returns the counters at this moment.
func (s *Server) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.TokensHeld, st.Waited, st.Preemptions = s.memory.held, s.memory.waited, s.memory.preemptions
	return st
}

// Ready reports whether the server has finished "loading its model" and
// answers requests.
func (s *Server) Ready() bool { return !time.Now().Before(s.readyAt) }

// Draining reports whether the server has been told to drain: to finish
// the replies it is writing and take no new ones. The server itself keeps
// answering whatever it is sent. It is the gateway that stops sending, once
// the server's heartbeats say "draining" (cmd/fakeserver).
func (s *Server) Draining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// Drain starts a drain, as PUT /fake/drain does.
func (s *Server) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = true
}

// handleDrain starts a drain, or with false calls it off.
func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Draining bool `json:"draining"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		openai.WriteError(w, http.StatusBadRequest, openai.ErrInvalidRequest, err.Error())
		return
	}
	s.mu.Lock()
	s.draining = body.Draining
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if !s.Ready() {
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
	if !s.Ready() {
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
		s.count(func(st *Stats) { st.Refused++ })
		openai.WriteError(w, b.FailStatus, "internal_error", "fake server told to fail")
		return
	}

	pieces, finish, err := plan(req, b)
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, "BadRequestError", err.Error())
		return
	}
	usage := &openai.Usage{PromptTokens: tokens.Rough{}.PromptTokens(req)}

	s.count(func(st *Stats) {
		st.Started++
		st.InFlight++
		st.PeakInFlight = max(st.PeakInFlight, st.InFlight)
		if req.ContinueFinalMessage {
			st.Continued++
		}
	})
	// over counts the reply out, once. generate calls it as soon as it
	// has nothing more to generate, which is before it sends the events
	// that close the reply. A caller that sends its next request the
	// moment it reads the end of this one then finds this one already
	// counted out, as it finds its memory free. The call after generate
	// covers every other way a reply ends.
	counted := false
	over := func(how outcome) {
		if counted {
			return
		}
		counted = true
		s.count(func(st *Stats) {
			st.InFlight--
			switch how {
			case completed:
				st.Completed++
			case canceled:
				st.Canceled++
			case dropped:
				st.Dropped++
			case errored:
				st.Errored++
			}
		})
	}
	outcome := s.generate(r.Context(), w, req, b, pieces, finish, usage, over)
	over(outcome)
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
	errored
)

// plan lays out the reply to a request as the pieces it will be sent in,
// and says how it will finish.
//
// A request can ask the server to carry on a reply that already exists in
// part. It does that the way vLLM takes it: the messages end with the
// partial reply as an assistant message, continue_final_message is true,
// and add_generation_prompt is false. The reply then holds only what comes
// after the part given, and no reasoning, because thinking comes before
// the text.
func plan(req openai.ChatRequest, b Behavior) (pieces []openai.Message, finish string, err error) {
	from := 0
	if req.ContinueFinalMessage {
		// Both refusals are vLLM's. add_generation_prompt is on unless
		// the request turns it off, and it cannot be on together with
		// continue_final_message.
		if req.AddGenerationPrompt == nil || *req.AddGenerationPrompt {
			return nil, "", errors.New("cannot set both continue_final_message and add_generation_prompt to true")
		}
		var messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(req.Messages, &messages) != nil || len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
			return nil, "", errors.New("continue_final_message is set but the final message is not an assistant message")
		}
		var written string
		_ = json.Unmarshal(messages[len(messages)-1].Content, &written)
		from = len(strings.Fields(written)) // each token of the text is one word
		// A real model writes on from whatever it is handed. The fake's
		// reply is fixed, so it can only write on from a start of that
		// reply, and it refuses anything else. This refusal is the
		// fake's own: it is what makes a test fail when a gateway hands
		// over text that is not exactly what the client holds, a space
		// short for example.
		if written != Reply(from) {
			return nil, "", fmt.Errorf("the fake server can only write on from a start of its own reply, and was handed %q", written)
		}
	} else {
		for i := range b.ReasoningTokens {
			pieces = append(pieces, openai.Message{Reasoning: thought(i)})
		}
	}
	for i := from; i < b.ReplyTokens; i++ {
		pieces = append(pieces, openai.Message{Content: word(i)})
	}
	finish = "stop"
	if b.ToolCallPieces > 0 {
		pieces = append(pieces, toolCall(b.ToolCallPieces)...)
		finish = "tool_calls"
	}
	// The client's cap counts every piece, as a real server's counts
	// every token it generates.
	if limit := req.MaxOutputTokens(); limit > 0 && limit < len(pieces) {
		pieces, finish = pieces[:limit], "length"
	}
	return pieces, finish, nil
}

// The tool call a reply ends with when ToolCallPieces is set.
const (
	ToolCallID        = "call_fake"
	ToolCallName      = "read_file"
	ToolCallArguments = `{"path":"docs/design.md","limit":200}`
)

// toolCall is that call cut into n events. The first names the call, and
// the others carry its arguments in fragments, which are not valid JSON
// until the last one has arrived.
func toolCall(n int) []openai.Message {
	type function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	}
	type call struct {
		Index    int      `json:"index"`
		ID       string   `json:"id,omitempty"`
		Type     string   `json:"type,omitempty"`
		Function function `json:"function"`
	}
	piece := func(c call) openai.Message {
		raw, _ := json.Marshal([]call{c})
		return openai.Message{ToolCalls: raw}
	}
	first := call{ID: ToolCallID, Type: "function", Function: function{Name: ToolCallName}}
	if n == 1 {
		first.Function.Arguments = ToolCallArguments
		return []openai.Message{piece(first)}
	}
	pieces := []openai.Message{piece(first)}
	rest := ToolCallArguments
	for left := n - 1; left > 0; left-- {
		cut := len(rest) / left
		pieces = append(pieces, piece(call{Function: function{Arguments: rest[:cut]}}))
		rest = rest[cut:]
	}
	return pieces
}

// generate produces the reply and reports how it ended.
func (s *Server) generate(ctx context.Context, w http.ResponseWriter, req openai.ChatRequest, b Behavior, pieces []openai.Message, finish string, usage *openai.Usage, over func(outcome)) outcome {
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
	// read is how long the server takes to compute that many prompt
	// tokens.
	read := func(tokens int) time.Duration {
		if b.PromptTokensPerSecond <= 0 {
			return 0
		}
		return time.Duration(float64(tokens) / b.PromptTokensPerSecond * float64(time.Second))
	}
	var perToken time.Duration
	if b.TokensPerSecond > 0 {
		perToken = time.Duration(float64(time.Second) / b.TokensPerSecond)
	}

	// The request's tokens are held in memory until its reply ends. On a
	// clean end they are freed before the last events are sent, so that a
	// caller who sends the next request the moment this one ends finds the
	// memory free.
	job := &job{}
	defer s.leave(job)

	// Only the part of the prompt that is not already cached takes time.
	cached := s.cachedPrefix(req.Messages, usage.PromptTokens)
	usage.PromptTokensDetails = &openai.PromptTokensDetails{CachedTokens: cached}
	if _, ok := s.hold(job, usage.PromptTokens, pause); !ok || !pause(read(usage.PromptTokens-cached)) {
		return canceled
	}
	s.remember(req.Messages)
	s.count(func(st *Stats) {
		st.PromptTokens += usage.PromptTokens
		st.CachedPromptTokens += cached
	})

	id := fmt.Sprintf("chatcmpl-fake-%d", time.Now().UnixNano())
	chunk := func(delta *openai.Message, finishReason *string) openai.Chunk {
		return openai.Chunk{
			ID: id, Object: "chat.completion.chunk", Created: time.Now().Unix(), Model: s.model,
			Choices: []openai.Choice{{Delta: delta, FinishReason: finishReason}},
		}
	}
	rc := http.NewResponseController(w)
	send := func(v any) {
		data, _ := json.Marshal(v)
		_ = openai.WriteEvent(w, data)
		_ = rc.Flush()
	}
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		send(chunk(&openai.Message{Role: "assistant"}, nil))
	}

	var text, thoughts strings.Builder // the reply so far, for an unstreamed request
	for i, piece := range pieces {
		switch {
		case b.DropAfterTokens > 0 && i == b.DropAfterTokens:
			return dropped
		case b.StallAfterTokens > 0 && i == b.StallAfterTokens:
			<-ctx.Done()
			return canceled
		case b.ErrorAfterTokens > 0 && i == b.ErrorAfterTokens:
			// The shape and the closing [DONE] are vLLM's own
			// (chat_completion/serving.py, checked 28 Dec 2026).
			failure := openai.ErrorBody{Error: openai.Error{
				Message: "fake server told to fail mid-reply", Type: "InternalServerError", Code: http.StatusInternalServerError,
			}}
			over(errored)
			if !req.Stream {
				openai.WriteError(w, http.StatusInternalServerError, failure.Error.Type, failure.Error.Message)
				return errored
			}
			send(failure)
			_ = openai.WriteEvent(w, []byte(openai.Done))
			_ = rc.Flush()
			return errored
		}
		// A request that was preempted computes everything it had
		// again before it goes on.
		recompute, ok := s.hold(job, 1, pause)
		if !ok || !pause(read(recompute)) || !pause(perToken) {
			return canceled
		}
		s.count(func(st *Stats) { st.GeneratedTokens++ })
		if req.Stream {
			send(chunk(&piece, nil))
		} else {
			text.WriteString(piece.Content)
			thoughts.WriteString(piece.Reasoning)
		}
	}

	s.leave(job)
	over(completed)
	usage.CompletionTokens, usage.TotalTokens = len(pieces), usage.PromptTokens+len(pieces)
	if !req.Stream {
		whole := &openai.Message{Role: "assistant", Content: text.String(), Reasoning: thoughts.String()}
		if finish == "tool_calls" {
			whole.ToolCalls = toolCall(1)[0].ToolCalls
		}
		writeJSON(w, openai.Chunk{
			ID: id, Object: "chat.completion", Created: time.Now().Unix(), Model: s.model,
			Choices: []openai.Choice{{Message: whole, FinishReason: &finish}},
			Usage:   usage,
		})
		return completed
	}
	send(chunk(&openai.Message{}, &finish))
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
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

// word is the i-th token of every reply's text. Replies are the same on
// every server, so a test can check that a reply arrived whole and in order.
func word(i int) string {
	return fmt.Sprintf("tok%d ", i)
}

// thought is the i-th piece of every reply's reasoning.
func thought(i int) string {
	return fmt.Sprintf("think%d ", i)
}

// Reply is the full text of a reply of n tokens.
func Reply(n int) string {
	var text strings.Builder
	for i := range n {
		text.WriteString(word(i))
	}
	return text.String()
}

// Reasoning is the full reasoning of a reply with n pieces of it.
func Reasoning(n int) string {
	var text strings.Builder
	for i := range n {
		text.WriteString(thought(i))
	}
	return text.String()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
