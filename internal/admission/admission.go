// Package admission is the contract between the gateway's request handler
// and the waiting line.
//
// The handler asks one question: "may this request run, and on which
// server?" It calls Admit, which waits in line for as long as it takes, and
// gets back a Lease on one slot of one server. When the reply is finished,
// cut off or failed, the handler releases the lease.
//
// Everything about the line is hidden behind this interface: the order
// requests are served in, how a server is chosen, where the bookkeeping is
// stored and how a crashed gateway's slots free themselves. The handler
// never learns whether the answer came from Redis or from memory.
//
// This package ships one implementation, Line. It keeps the line of waiting
// requests in the gateway process and decides their order (order.go). It
// can also record the slots it holds in a Ledger that other gateways share;
// the Redis one is in package redisstore. With or without a ledger, a line
// must pass the same tests (package admissiontest).
package admission

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Errors that Admit can return. Any other error means the waiting line
// itself is broken.
var (
	// ErrTooLarge means the request can never fit on any server, however
	// long it waits.
	ErrTooLarge = errors.New("admission: request is larger than any server can hold")
	// ErrNoServers means no server is listed to take the request. With
	// Policy.WaitForServer set, it means none appeared in that time.
	ErrNoServers = errors.New("admission: no model servers available")
)

// RequestID names one client request. It stays the same across the
// gateway's tries of that request.
type RequestID string

// LeaseID names one slot held on one server. A request that is tried three
// times has one RequestID and up to three LeaseIDs.
type LeaseID string

// GatewayID names one running gateway in the shared ledger. A gateway that
// restarts gets a new one.
type GatewayID string

// Request is what the waiting line needs to know about one attempt to run
// a request. It carries no prompt text, only fingerprints of it.
type Request struct {
	// ID identifies the client's request. It stays the same when the
	// gateway retries the request on another server.
	ID RequestID
	// Attempt counts tries of this request, starting at 1.
	Attempt int
	// Source is who sent the request, taken from the gateway key.
	Source core.Source
	// Model is the model name the client asked for.
	Model string
	// PromptTokens is the gateway's estimate of the prompt length.
	PromptTokens int
	// MaxOutputTokens is the client's own cap on the reply, or 0 if it
	// set none. The line may use it to bound its guess of the reply
	// length. It is never changed or sent anywhere by the line.
	MaxOutputTokens int
	// Avoid lists server IDs that just failed this request. The line
	// should place the request elsewhere when it can.
	Avoid []core.ServerID
	// Enqueued is when the request first joined the line. It is kept
	// across attempts so that waiting time is counted from the start.
	Enqueued time.Time
	// Prefixes fingerprints the prompt, one entry per message and in the
	// messages' order, so that the line can tell how much of the prompt a
	// server has already read. Empty means unknown, and the line then
	// treats the prompt as new to every server.
	Prefixes []Prefix
	// Conversation names the conversation the request belongs to. It is
	// the Hash in Prefixes at the first message from the user, so it
	// stays the same on every turn, and two agents that share their
	// instructions and nothing else get different names. 0 means unknown.
	Conversation uint64
}

// Prefix stands for the start of a prompt, up to the end of one message.
type Prefix struct {
	// Hash names everything up to there. Two prompts that begin with the
	// same messages have the same Hash at the end of each of them.
	Hash uint64
	// Tokens is the estimated length of the prompt up to there.
	Tokens int
}

// Admitter is the waiting line.
type Admitter interface {
	// Admit waits until the request may run and returns a Lease on one
	// slot of one server.
	//
	// It returns when a slot is granted, when ctx ends (the request then
	// leaves the line and holds nothing), or when the request can never
	// be served (ErrTooLarge, ErrNoServers).
	Admit(ctx context.Context, req Request) (Lease, error)

	// Snapshot reports the line's current state, for tests, dashboards
	// and the debug endpoint. It must be safe to call at any time.
	Snapshot(ctx context.Context) (Snapshot, error)

	// Close stops background work such as lease renewal. Leases still
	// held are left to run out by themselves.
	Close() error
}

// Lease is the right to run one request on one server. The implementation
// keeps the lease alive for as long as the gateway process lives. If the
// gateway crashes, the lease runs out and the slot frees itself.
type Lease interface {
	// ID identifies this lease in logs and snapshots.
	ID() LeaseID

	// Server is where the request must be sent.
	Server() core.Server

	// Grow tells the line how many reply tokens have been produced so
	// far, so it can raise the reservation when a reply runs longer than
	// guessed. It is bookkeeping only: it never blocks and never fails a
	// request. The gateway calls it for every piece of a reply, so it
	// must be cheap.
	//
	// The tokens already exist on the server, so the line records them
	// even when that takes the server past what may be reserved. New
	// requests then wait until the server is back under its limit.
	Grow(outputTokens int)

	// Release gives the slot back. It is safe to call more than once, and
	// only the first call counts. It takes no context on purpose: a slot
	// must be freed even when the request's own context is already
	// canceled.
	Release(result Result)
}

// Outcome says how a leased request ended.
type Outcome int

const (
	// Completed means the server answered and the whole reply reached the
	// client.
	Completed Outcome = iota
	// Canceled means the client went away or canceled.
	Canceled
	// ServerFailed means the model server failed, died or sent a cut-off
	// reply.
	ServerFailed
	// Rejected means the model server refused the request as invalid, so
	// trying again would not help.
	Rejected
)

func (o Outcome) String() string {
	switch o {
	case Completed:
		return "completed"
	case Canceled:
		return "canceled"
	case ServerFailed:
		return "server_failed"
	case Rejected:
		return "rejected"
	default:
		return "unknown"
	}
}

// Result is what the handler learned by the time it released the lease.
// The line uses it to improve its guess of reply lengths.
type Result struct {
	Outcome Outcome
	// PromptTokens, CachedTokens and OutputTokens are the server's own
	// counts when it reported them, and the gateway's estimates otherwise.
	PromptTokens int
	CachedTokens int
	OutputTokens int
}

// Snapshot is the state of the line at one moment.
type Snapshot struct {
	// Waiting is how many requests are in line without a slot.
	Waiting int `json:"waiting"`
	// LongestWaitSeconds is how long the request that has been in line
	// longest has waited, and 0 when nobody waits. An autoscaler reads
	// it: a long wait means the servers that are on are not enough.
	LongestWaitSeconds float64 `json:"longest_wait_seconds"`
	// Conversations has one entry per conversation that sent a request
	// through this line in the last half hour, sorted by ID. An
	// autoscaler adds up their sizes to see how much memory the agents
	// need, including agents that are quiet because they are running a
	// tool. With two gateways each reports only what it saw itself.
	Conversations []ConversationSeen `json:"conversations"`
	// Servers has one entry per known server, sorted by ID.
	Servers []ServerUsage `json:"servers"`
	// ConversationsMoved counts, since this line was made, the requests
	// that were given a server other than the one their conversation's
	// request before was given. Each is a conversation the new server
	// reads again from the start, so a count that climbs is time and
	// GPU work being spent twice. A retry that goes to another server
	// counts. Agents that open with the same first user message are one
	// conversation here (Request.Conversation), so a swarm of them looks
	// like one conversation that keeps moving.
	ConversationsMoved int `json:"conversations_moved"`
	// Ledger says whether the shared count of slots can be reached.
	Ledger LedgerState `json:"ledger"`
}

// LedgerState says where a line's slot counts are kept right now. The
// names are part of what GET /debug/admission shows.
type LedgerState string

const (
	// LedgerNone: the line has no ledger. It is the only gateway's line.
	LedgerNone LedgerState = "none"
	// LedgerReachable: the line's slots are recorded in the ledger, and
	// it sees what other gateways hold.
	LedgerReachable LedgerState = "reachable"
	// LedgerUnreachable: the ledger does not answer, so the line serves
	// from its own counts and cannot see another gateway's slots.
	LedgerUnreachable LedgerState = "unreachable"
)

// ConversationSeen is the latest that is known about one conversation.
type ConversationSeen struct {
	// ID is Request.Conversation. It is written as a string in JSON,
	// because a 64-bit number does not survive readers that keep numbers
	// as floating point.
	ID uint64 `json:"id,string"`
	// PromptTokens is the size of the prompt on its latest request.
	PromptTokens int `json:"prompt_tokens"`
	// SecondsSinceSeen is how long ago that request joined the line.
	SecondsSinceSeen float64 `json:"seconds_since_seen"`
}

// ServerUsage is how full one server is.
type ServerUsage struct {
	ID             core.ServerID `json:"id"`
	Slots          int           `json:"slots"`
	SlotsInUse     int           `json:"slots_in_use"`
	CacheTokens    int           `json:"cache_tokens"`
	TokensReserved int           `json:"tokens_reserved"`
}

// DeadLetter is a request the gateway gave up on after its last retry.
type DeadLetter struct {
	Request  Request
	Reason   string
	FailedAt time.Time
}

// DeadLetters stores requests that failed every retry, so a person can look
// at them later. Nothing reads them back automatically.
type DeadLetters interface {
	Add(ctx context.Context, d DeadLetter) error
}

// LoggedDeadLetters is a DeadLetters that only writes each one to the log.
// It stands in until the Redis-backed store exists.
type LoggedDeadLetters struct {
	Log *slog.Logger
}

// Add implements DeadLetters.
func (d LoggedDeadLetters) Add(_ context.Context, dl DeadLetter) error {
	d.Log.Warn("dead letter", "request_id", dl.Request.ID, "source", dl.Request.Source.Name,
		"attempts", dl.Request.Attempt, "reason", dl.Reason)
	return nil
}
