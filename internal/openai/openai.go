// Package openai holds the small part of the OpenAI chat API that the
// gateway and the fake model server both need to agree on.
//
// The gateway forwards request and reply bodies as the bytes it received,
// so fields it does not know about pass through untouched. These types are
// only for the few fields it has to read.
package openai

import (
	"encoding/json"
	"net/http"
)

// ChatRequest is the part of a chat completion request the gateway reads.
type ChatRequest struct {
	Model    string          `json:"model"`
	Stream   bool            `json:"stream"`
	Messages json.RawMessage `json:"messages"`
	Tools    json.RawMessage `json:"tools,omitempty"`
	// MaxTokens and MaxCompletionTokens are the old and new names of the
	// client's cap on the reply.
	MaxTokens           int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
	StreamOptions       *StreamOptions `json:"stream_options,omitempty"`
	// ContinueFinalMessage and AddGenerationPrompt are vLLM's way to carry
	// on a reply that was cut off. The messages then end with the part of
	// the reply that exists, as an assistant message, and the server
	// writes on from there, sending only what is new. vLLM refuses the
	// request unless AddGenerationPrompt is also sent as false, because
	// it defaults to true and the two cannot both be on. No client sends
	// these. The gateway adds them when it moves a half-sent reply to
	// another server.
	ContinueFinalMessage bool  `json:"continue_final_message,omitempty"`
	AddGenerationPrompt  *bool `json:"add_generation_prompt,omitempty"`
}

// MaxOutputTokens is the client's cap on the reply, or 0 if it set none.
func (r ChatRequest) MaxOutputTokens() int {
	if r.MaxCompletionTokens > 0 {
		return r.MaxCompletionTokens
	}
	return r.MaxTokens
}

// StreamOptions are the client's choices for a streamed reply.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// Chunk is one event of a streamed reply. A whole, unstreamed reply has the
// same shape with Message set in place of Delta.
type Chunk struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice is one alternative reply. Model servers here always send one.
type Choice struct {
	Index        int      `json:"index"`
	Delta        *Message `json:"delta,omitempty"`
	Message      *Message `json:"message,omitempty"`
	FinishReason *string  `json:"finish_reason"`
}

// Message is reply text, whole or as one streamed piece.
type Message struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content"`
	Reasoning string          `json:"reasoning,omitempty"`
	ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
}

// HasOutput reports whether the piece carries any generated tokens.
func (m *Message) HasOutput() bool {
	return m != nil && (m.Content != "" || m.Reasoning != "" || len(m.ToolCalls) > 0)
}

// Usage is the server's own token count for one request.
type Usage struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// PromptTokensDetails says how much of the prompt the server already held.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// Cached is how many prompt tokens the server already held in its cache.
func (u *Usage) Cached() int {
	if u == nil || u.PromptTokensDetails == nil {
		return 0
	}
	return u.PromptTokensDetails.CachedTokens
}

// Error types the gateway itself produces. Model servers have their own.
const (
	ErrInvalidRequest = "invalid_request_error"
	ErrAuthentication = "authentication_error"
	ErrOverloaded     = "overloaded_error"
	ErrUpstream       = "upstream_error"
)

// Error is the body of a failed request, and of an error event inside a
// stream that has already started.
type Error struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

// ErrorBody is how an Error appears on the wire.
type ErrorBody struct {
	Error Error `json:"error"`
}

// WriteError sends an error reply in the OpenAI shape.
func WriteError(w http.ResponseWriter, status int, typ, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorBody{Error{Message: message, Type: typ, Code: status}})
}
