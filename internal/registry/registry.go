// Package registry answers one question: which model servers exist right now?
//
// Phase 1 uses a fixed list from the config file. Phase 3 replaces it with
// servers that register themselves and send heartbeats. Everything else asks
// through the Registry interface, so that swap touches nothing else.
package registry

import (
	"context"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Registry lists the model servers that may be given work.
type Registry interface {
	// Servers returns the servers that may be given work now. Callers must
	// not keep the slice across calls, because the set can change.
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
