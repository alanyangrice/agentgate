package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/link"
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
	go registry.Announce(ctx, c.gateway.URL, serverKey, self, serving, heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)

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

// One model server is beside the gateway and one is in another cloud, 10 ms
// away each way. A short question is answered by the one beside the gateway:
// reading it takes a millisecond on either, and the far one adds 20 ms. A
// long new conversation is another matter. If each of those went to the near
// server too, they would push one another out of its memory, and reading a
// conversation again costs more than the delay saved. So those are still
// spread over both.
func TestShortRequestsGoToTheNearerServerAndLongOnesAreStillSpread(t *testing.T) {
	c := startCluster(t, setup{servers: 1, policy: admission.Policy{
		ReplyReserveTokens: 100, Headroom: 0.1, PromptTokensPerSecond: 5000, MoveMargin: 3,
	}})
	near := c.fakes[0]

	// The far server and the gateway reach each other only through the
	// link, as two clouds do through their private network.
	far := fakeserver.New(fakeserver.Config{Model: model})
	ts := httptest.NewServer(far.Handler())
	c.running = append(c.running, ts)
	between := link.New(10 * time.Millisecond)
	t.Cleanup(between.Close)
	toGateway, err := between.Forward("127.0.0.1:0", strings.TrimPrefix(c.gateway.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	toFar, err := between.Forward("127.0.0.1:0", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	self := core.Server{ID: "far-1", URL: "http://" + toFar, Slots: serverSlots, CacheTokens: serverCacheTokens, Cloud: "azure"}
	serving := func() registry.State { return registry.Serving }
	// A heartbeat must be answered before the next is due, and the first
	// also opens the connection, which is two more crossings of the link.
	// So this server's heartbeats are further apart than the other tests'.
	go registry.Announce(ctx, "http://"+toGateway, serverKey, self, serving, 4*heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eventually(t, "the gateway shows far-1 at least 20 ms away", func() bool { return c.servers(t)["far-1"].DelayMS >= 20 })

	ask := func(body string) {
		t.Helper()
		resp := c.chat(t, context.Background(), laptopKey, body)
		defer func() { _ = resp.Body.Close() }()
		if got := readStream(t, resp.Body); resp.StatusCode != http.StatusOK || !got.done {
			t.Fatalf("the gateway answered %s, and the reply ended early", resp.Status)
		}
	}
	for i := range 12 {
		ask(question(i))
	}
	if n, f := near.Stats().Started, far.Stats().Started; n != 12 || f != 0 {
		t.Fatalf("of 12 short questions the near server answered %d and the far one %d, want all 12 on the near one", n, f)
	}

	// About 1,000 tokens each: 200 ms to read, ten times the delay.
	for i := range 12 {
		ask(fmt.Sprintf(`{"model":"fake-model","stream":true,"max_tokens":3,"messages":[{"role":"user","content":"Task %d. %s"}]}`,
			i, strings.Repeat("Read this file and say what it does. ", 110)))
	}
	if n, f := near.Stats().Started-12, far.Stats().Started; n == 0 || f == 0 {
		t.Fatalf("of 12 long new conversations the near server took %d and the far one %d, want some on each", n, f)
	}
}
