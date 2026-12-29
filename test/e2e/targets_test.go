package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// GET /debug/targets is the list Prometheus reads to learn which model
// servers to collect numbers from. It has every server the gateway knows,
// at the address the gateway reaches it, and a server that goes silent
// leaves it. The address is one that really serves /metrics. A server
// that is still starting is listed too, so that its numbers are there from
// its first minute, and one reached over https is listed as https.
func TestTargetsListsTheModelServersForPrometheus(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{})
	type target struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	read := func(key string) (int, map[string]target) {
		req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/targets", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, nil
		}
		if got := resp.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("the list is served as %q, and Prometheus takes only application/json", got)
		}
		var list []target
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			t.Fatalf("the list is not the JSON Prometheus reads: %v", err)
		}
		out := map[string]target{}
		for _, g := range list {
			out[g.Labels["server"]] = g
		}
		return resp.StatusCode, out
	}

	if status, _ := read(""); status != http.StatusUnauthorized {
		t.Errorf("without a gateway key the list answers %d, want 401: it gives away every server's address", status)
	}
	fake := fakeserver.New(fakeserver.Config{Model: model})
	ts := httptest.NewServer(fake.Handler())
	c.running = append(c.running, ts)
	ctx, silence := context.WithCancel(context.Background())
	t.Cleanup(silence)
	self := core.Server{ID: "far-1", URL: ts.URL, Slots: 1, CacheTokens: 1000, Cloud: "azure"}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	go registry.Announce(ctx, c.gateway.URL, serverKey, self, func() registry.State { return registry.Serving }, heartbeat, quiet, nil)
	// Nothing listens at this address. A starting server is sent no
	// request, so the gateway never finds out.
	starting := core.Server{ID: "far-2", URL: "https://gpu.example:8443", Slots: 1, CacheTokens: 1000, Cloud: "azure"}
	go registry.Announce(ctx, c.gateway.URL, serverKey, starting, func() registry.State { return registry.Starting }, heartbeat, quiet, nil)

	var list map[string]target
	eventually(t, "the list has all three servers", func() bool {
		_, list = read(laptopKey)
		return len(list) == 3
	})
	far, fixed := list["far-1"], list["fake-1"]
	if got := list["far-2"]; len(got.Targets) != 1 || got.Targets[0] != "gpu.example:8443" || got.Labels["__scheme__"] != "https" {
		t.Errorf("the starting server at https://gpu.example:8443 is listed as %+v, want that host and port and the scheme https", got)
	}
	if len(far.Targets) != 1 || "http://"+far.Targets[0] != ts.URL || far.Labels["cloud"] != "azure" || far.Labels["__scheme__"] != "http" {
		t.Errorf("far-1 is listed as %+v, want the one address %s, the cloud azure and the scheme http", far, ts.URL)
	}
	if len(fixed.Targets) != 1 || fixed.Labels["cloud"] != "" {
		t.Errorf("the server from the config file is listed as %+v, want one address and no cloud", fixed)
	}
	// What Prometheus does next: ask that address for /metrics.
	resp, err := http.Get(far.Labels["__scheme__"] + "://" + far.Targets[0] + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "vllm:num_requests_running{") {
		t.Errorf("the listed address answers /metrics with %s and no vllm:num_requests_running", resp.Status)
	}

	silence()
	eventually(t, "the silent servers have left the list", func() bool {
		_, list = read(laptopKey)
		return len(list) == 1 && len(list["fake-1"].Targets) == 1
	})
}

// With no model server at all the list is an empty JSON list, which
// Prometheus reads as "nothing to ask". "null" it would refuse.
func TestTargetsIsAnEmptyListWhenNoServerIsKnown(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{})
	req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/targets", nil)
	req.Header.Set("Authorization", "Bearer "+laptopKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if got := strings.TrimSpace(string(body)); resp.StatusCode != http.StatusOK || got != "[]" {
		t.Errorf("got %s %q, want 200 and []", resp.Status, got)
	}
}
