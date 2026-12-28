// Package core holds the few types every other package shares.
//
// It has no dependencies and no behaviour, so any package can import it
// without creating an import cycle. Changing a type here changes the contract
// between the three pieces of phase 1 (see docs/interfaces.md), so treat
// edits as an interface change and not as a local refactor.
package core

import "fmt"

// Priority is how urgent a request is. The waiting line serves a lower
// number first.
type Priority int

const (
	// Interactive is a person waiting for an answer.
	Interactive Priority = iota
	// Background is unattended work, such as an agent swarm.
	Background
)

func (p Priority) String() string {
	switch p {
	case Interactive:
		return "interactive"
	case Background:
		return "background"
	default:
		return fmt.Sprintf("priority(%d)", int(p))
	}
}

// ParsePriority reads the names used in the config file.
func ParsePriority(s string) (Priority, error) {
	switch s {
	case "interactive":
		return Interactive, nil
	case "background":
		return Background, nil
	default:
		return 0, fmt.Errorf("unknown priority %q (want interactive or background)", s)
	}
}

// Source says where a request came from. Each gateway key maps to one
// source, so the gateway can tell a phone from a swarm even when both run
// on the same machine.
type Source struct {
	// Name is a short label such as "laptop", "phone" or "swarm". Requests
	// with the same name share one turn in the fairness rule.
	Name string
	// Priority is the level every request from this source gets.
	Priority Priority
}

// Server is one model server the gateway can send requests to. In phase 1
// it is a fake server on the laptop. Later it is vLLM on a GPU machine.
type Server struct {
	// ID is unique and stable, such as "fake-1".
	ID string
	// URL is the base address, such as "http://localhost:9001". The
	// OpenAI-compatible API lives under URL + "/v1".
	URL string
	// Slots is how many requests the server runs at once.
	Slots int
	// CacheTokens is how many tokens of conversation the server can hold
	// in memory across all of its running requests.
	CacheTokens int
}
