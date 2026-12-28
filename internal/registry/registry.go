// Package registry answers one question: which model servers exist right now?
//
// There are two answers. Static is a fixed list. Live (live.go) is a list
// that model servers join by sending heartbeats and drop out of when they
// stop. Everything else asks through the Registry interface and cannot tell
// which one it has.
package registry

import (
	"context"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Registry lists the model servers that may be given work.
type Registry interface {
	// Servers returns the servers that may be given work now, sorted by
	// ID or in a fixed order. Callers must not keep the slice across
	// calls, because the set can change: ask again for every decision.
	Servers(ctx context.Context) ([]core.Server, error)
}

// Static is a Registry with a fixed list of servers.
type Static []core.Server

// Servers returns a copy of the fixed list.
func (s Static) Servers(context.Context) ([]core.Server, error) {
	out := make([]core.Server, len(s))
	copy(out, s)
	return out, nil
}
