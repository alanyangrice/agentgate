package metrics_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/metrics"
)

// page is the /metrics text a gateway with that waiting line would serve.
func page(t *testing.T, line func(context.Context) (admission.Snapshot, error)) string {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(metrics.State{Line: line})
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	text, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics answered %d: %s", rec.Code, text)
	}
	return string(text)
}

// A gateway that shares its slot counts through Redis says whether Redis
// answers. A gateway with no Redis says nothing, because a 0 there would
// read as an outage and a 1 as a ledger that is not there.
func TestMetricsSayWhetherTheLedgerCanBeReached(t *testing.T) {
	with := func(state admission.LedgerState) string {
		return page(t, func(context.Context) (admission.Snapshot, error) { return admission.Snapshot{Ledger: state}, nil })
	}
	if got := with(admission.LedgerReachable); !strings.Contains(got, "\ngateway_ledger_reachable 1\n") {
		t.Errorf("with the ledger answering the page has no \"gateway_ledger_reachable 1\":\n%s", got)
	}
	if got := with(admission.LedgerUnreachable); !strings.Contains(got, "\ngateway_ledger_reachable 0\n") {
		t.Errorf("with the ledger down the page has no \"gateway_ledger_reachable 0\":\n%s", got)
	}
	if got := with(admission.LedgerNone); strings.Contains(got, "\ngateway_ledger_reachable ") {
		t.Errorf("a gateway with no ledger reports on one:\n%s", got)
	}
}

// A waiting line that cannot be read leaves its numbers off the page. The
// page itself is still served, so the other numbers are not lost with it.
func TestALineThatCannotBeReadLeavesItsNumbersOut(t *testing.T) {
	got := page(t, func(context.Context) (admission.Snapshot, error) {
		return admission.Snapshot{}, errors.New("no list of servers")
	})
	if strings.Contains(got, "gateway_waiting_requests") {
		t.Errorf("the page reports a line that could not be read:\n%s", got)
	}
}
