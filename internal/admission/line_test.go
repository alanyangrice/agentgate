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

// hungLedger is a ledger that accepts a call and never answers, like a
// Redis that is frozen or behind a network that drops packets. The caller's
// own time limit is the only thing that ends a call.
type hungLedger struct{}

func (hungLedger) Sync(ctx context.Context, _ string, _ []admission.Held, _ *admission.Take) (map[string]admission.Usage, bool, error) {
	<-ctx.Done()
	return nil, false, ctx.Err()
}

func TestAHungLedgerDelaysOneRequestAndNoneAfterIt(t *testing.T) {
	servers := []core.Server{{ID: "a", URL: "http://a", Slots: 2, CacheTokens: 1000}}
	every := 10 * time.Millisecond // the line tries the ledger again this often
	line := admission.NewShared(registry.Static(servers), admission.Policy{}, hungLedger{}, every, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = line.Close() })
	admitAndRelease := func() time.Duration {
		start := time.Now()
		l, err := line.Admit(context.Background(), admission.Request{ID: "r", PromptTokens: 1})
		if err != nil {
			t.Fatal(err)
		}
		l.Release(admission.Result{})
		return time.Since(start)
	}

	// The request that finds the ledger hung pays for finding out.
	if took := admitAndRelease(); took > 3*time.Second {
		t.Fatalf("the first request waited %v for a ledger that never answers", took)
	}
	// From then on the line is alone. Its attempts to reach the ledger
	// again, one every 10 ms here, must not hold requests up.
	for range 50 {
		if took := admitAndRelease(); took > 200*time.Millisecond {
			t.Fatalf("a request waited %v while the line was trying a hung ledger again", took)
		}
		time.Sleep(every)
	}
}

// The plan's rule for a Redis outage is that a gateway keeps serving from
// its own slot counts. So a line that cannot reach its ledger must keep
// every promise a lone gateway keeps, the order of the line included.
func TestALineThatCannotReachItsLedgerPassesTheSharedSuite(t *testing.T) {
	admissiontest.Run(t, func(_ *testing.T, servers []core.Server, p admission.Policy) admission.Admitter {
		return admission.NewShared(registry.Static(servers), p, downLedger{}, 5*time.Millisecond, slog.New(slog.DiscardHandler))
	})
}
