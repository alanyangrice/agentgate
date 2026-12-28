// Package tokens estimates how long a prompt is before any model server has
// seen it. The waiting line needs that number to decide whether a request
// fits.
package tokens

import "github.com/alanyangrice/agentgate/internal/openai"

// Estimator guesses the number of prompt tokens in a request.
type Estimator interface {
	PromptTokens(req openai.ChatRequest) int
}

// Rough estimates one token per four bytes of messages and tool
// definitions. It is fast and needs no model files, and it is wrong by a
// wide margin for code and non-English text. How to count exactly is an
// open design question (docs/open-questions.md).
type Rough struct{}

// PromptTokens implements Estimator.
func (Rough) PromptTokens(req openai.ChatRequest) int {
	return (len(req.Messages) + len(req.Tools) + 3) / 4
}
