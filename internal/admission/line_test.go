package admission_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/admission/admissiontest"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

func TestMemoryConformance(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewMemory(registry.Static(servers), p)
	})
}

// downLedger is a ledger that can never be reached, like a stopped Redis.
type downLedger struct{}

func (downLedger) Sync(context.Context, string, []admission.Held, *admission.Take) (map[string]admission.Usage, bool, error) {
	return nil, false, errors.New("the ledger is down")
}

// The plan's rule for a Redis outage is that a gateway keeps serving from
// its own slot counts. So a line that cannot reach its ledger must keep
// every promise a lone gateway keeps, the order of the line included.
func TestALineThatCannotReachItsLedgerPassesTheSharedSuite(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewShared(registry.Static(servers), p, downLedger{}, 5*time.Millisecond, slog.New(slog.DiscardHandler))
	})
}
