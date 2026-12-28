package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// A model server that registers says which cloud it is in, and its
// heartbeats measure how far from the gateway it is. An operator reads both
// in GET /debug/servers. A server from the config file says neither, and is
// shown with no cloud and a delay of zero.
func TestGatewayShowsEachServersCloudAndItsMeasuredDelay(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})
	fake := fakeserver.New(fakeserver.Config{Model: model})
	ts := httptest.NewServer(fake.Handler())
	c.running = append(c.running, ts)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	self := core.Server{ID: "far-1", URL: ts.URL, Slots: serverSlots, CacheTokens: serverCacheTokens, Cloud: "azure"}
	serving := func() registry.State { return registry.Serving }
	go registry.Announce(ctx, c.gateway.URL, serverKey, self, serving, heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// where is the cloud and the delay the page shows for each server.
	// The cloud is nil for a server shown without one.
	type place struct {
		ID      core.ServerID `json:"id"`
		Cloud   *string       `json:"cloud"`
		DelayMS float64       `json:"delay_ms"`
	}
	where := func() map[core.ServerID]place {
		req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/servers", nil)
		req.Header.Set("Authorization", "Bearer "+laptopKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var page struct {
			Servers []place `json:"servers"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); resp.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("GET /debug/servers answered %s (%v)", resp.Status, err)
		}
		out := map[core.ServerID]place{}
		for _, s := range page.Servers {
			out[s.ID] = s
		}
		return out
	}

	// The first heartbeat has timed nothing yet, so the delay appears
	// with the second.
	eventually(t, "the gateway shows far-1 in azure with a delay above zero", func() bool {
		far, ok := where()["far-1"]
		return ok && far.Cloud != nil && *far.Cloud == "azure" && far.DelayMS > 0
	})
	// Both run on this machine, so a heartbeat takes a few milliseconds
	// at the very most.
	if far := where()["far-1"]; far.DelayMS > 500 {
		t.Errorf("the delay shown for a server on this machine is %g ms", far.DelayMS)
	}
	fixed, ok := where()["fake-1"]
	if !ok || fixed.Cloud != nil || fixed.DelayMS != 0 {
		t.Errorf("the server from the config file is shown as %+v, want it listed with no cloud and a delay of 0", fixed)
	}
}
