// Package core holds the few types every other package shares.
//
// It has no dependencies and no behaviour, so any package can import it
// without creating an import cycle. Changing a type here changes the contract
// between the three pieces of phase 1 (see docs/design.md), so treat
// edits as an interface change and not as a local refactor.
package core

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The gateway handles five kinds of name: a model server's, a cloud's, a
// source's, a gateway's and a request's. All are short strings, and passing one where
// another is wanted would compile and misroute. So each has its own type,
// and the compiler refuses the mix-up. A plain string becomes one of them
// in a single place, where it enters the program: the config file, a
// heartbeat, or the code that makes up a new ID.

// ServerID names one model server, such as "fake-1". It is unique and does
// not change while the server lives.
type ServerID string

// ParseServerID checks a server's name where it enters the program.
func ParseServerID(s string) (ServerID, error) {
	if s == "" {
		return "", errors.New("a model server needs an id")
	}
	return ServerID(s), nil
}

// CloudName names the place a model server runs in, such as "aws" or
// "azure". Servers in one place cost the same, take as long to start, and
// are reached over the same network path, so two regions of one provider
// are two names. The empty name means the server did not say.
type CloudName string

// ParseCloudName checks a cloud's name where it enters the program. The
// name is used in file names and metric labels, so it is kept to lower-case
// letters, digits and dashes.
func ParseCloudName(s string) (CloudName, error) {
	if s == "" || len(s) > 32 || strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return "", fmt.Errorf("cloud name %q must be 1 to 32 lower-case letters, digits or dashes, such as aws or azure-eastus", s)
	}
	return CloudName(s), nil
}

// SourceName names where requests come from, such as "laptop" or "swarm".
type SourceName string

// ParseSourceName checks a source's name where it enters the program.
func ParseSourceName(s string) (SourceName, error) {
	if s == "" {
		return "", errors.New("a source needs a name")
	}
	return SourceName(s), nil
}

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
	Name SourceName
	// Priority is the level every request from this source gets.
	Priority Priority
}

// Server is one model server the gateway can send requests to. In phase 1
// it is a fake server on the laptop. Later it is vLLM on a GPU machine.
type Server struct {
	// ID is unique and stable, such as "fake-1".
	ID ServerID
	// URL is the base address, such as "http://localhost:9001". The
	// OpenAI-compatible API lives under URL + "/v1".
	URL string
	// Slots is how many requests the server runs at once.
	Slots int
	// CacheTokens is how many tokens of conversation the server can hold
	// in memory across all of its running requests.
	CacheTokens int
	// Cloud is the place the server runs in, when it said so.
	Cloud CloudName
	// Delay is how long a message takes to reach the server and come
	// back, as the server last measured it with its heartbeats. A reply
	// from there starts that much later than one from next door. Zero
	// means not measured.
	Delay time.Duration
}
