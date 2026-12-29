package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests are about the numbers a dashboard reads from GET /metrics
// that say what the gateway looks like right now: who is in line, which
// model servers it knows, how full each one is. The counts of finished
// requests and tokens are checked by the tests of what they count.

// metric reads one line of the gateway's /metrics page, as Prometheus
// would, and reports whether the page has it. series is the name with its
// labels in alphabetical order, such as `gateway_servers{cloud="",state="serving"}`.
func (c *cluster) metric(t *testing.T, series string) (value float64, found bool) {
	t.Helper()
	resp, err := http.Get(c.gateway.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(page), "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(rest, 64)
			if err != nil {
				t.Fatalf("%s is %q, not a number", series, rest)
			}
			return v, true
		}
	}
	return 0, false
}

// wantValue waits until the page shows the series at that value.
func (c *cluster) wantValue(t *testing.T, series string, want float64) {
	t.Helper()
	var got float64
	var found bool
	eventually(t, series+" is "+strconv.FormatFloat(want, 'g', -1, 64), func() bool {
		got, found = c.metric(t, series)
		return found && got == want
	})
}

// One request runs on the only slot and a second one waits behind it. The
// page shows the one in line, how long it has waited so far, and the slot
// and tokens the first one holds. When both are done it shows none of it.
func TestMetricsShowTheLineAndTheSlotsAsTheyAreNow(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answers := make(chan *http.Response, 2)
	ask := func() {
		go func() {
			resp, err := c.do(ctx, laptopKey, hello)
			if err == nil {
				answers <- resp
			}
		}()
	}

	c.wantValue(t, "gateway_waiting_requests", 0)
	c.wantValue(t, "gateway_longest_wait_seconds", 0)
	ask()
	c.wantValue(t, `gateway_server_slots_in_use{server="fake-1"}`, 1)
	ask()
	c.wantValue(t, "gateway_waiting_requests", 1)
	if reserved, _ := c.metric(t, `gateway_server_tokens_reserved{server="fake-1"}`); reserved < 100 {
		t.Errorf("%v tokens shown reserved for one running request, want at least the 100 kept for its reply", reserved)
	}
	// The wait of a request that is still in line is on the page, and
	// it grows. The histogram of waits cannot show this: a wait is put
	// there only when it has ended.
	var first float64
	eventually(t, "the longest wait is above zero", func() bool {
		first, _ = c.metric(t, "gateway_longest_wait_seconds")
		return first > 0
	})
	eventually(t, "the longest wait grows while the request waits", func() bool {
		later, _ := c.metric(t, "gateway_longest_wait_seconds")
		return later > first
	})
	if n, _ := c.metric(t, `gateway_queue_wait_seconds_count{priority="interactive"}`); n != 1 {
		t.Errorf("%v waits are in the histogram while one request runs and one waits, want only the one that got its slot", n)
	}

	cancel() // both clients leave
	c.wantValue(t, "gateway_waiting_requests", 0)
	c.wantValue(t, "gateway_longest_wait_seconds", 0)
	c.wantValue(t, `gateway_server_slots_in_use{server="fake-1"}`, 0)
	c.wantValue(t, `gateway_server_tokens_reserved{server="fake-1"}`, 0)
}

// Servers are counted by cloud and by state, and every state is on the
// page also when it counts nothing: an alert for "no server is serving"
// can only fire on a 0 that is there.
func TestMetricsCountTheServersByCloudAndState(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{})
	for _, state := range []string{"starting", "serving", "draining", "set_aside"} {
		c.wantValue(t, `gateway_servers{cloud="",state="`+state+`"}`, 0)
	}

	announce := func(id core.ServerID, cloud core.CloudName) (*fakeserver.Server, func()) {
		fake := fakeserver.New(fakeserver.Config{Model: model})
		ts := httptest.NewServer(fake.Handler())
		c.running = append(c.running, ts)
		ctx, silence := context.WithCancel(context.Background())
		t.Cleanup(silence)
		self := core.Server{ID: id, URL: ts.URL, Slots: 3, CacheTokens: 7000, Cloud: cloud}
		state := func() registry.State {
			if fake.Draining() {
				return registry.Draining
			}
			return registry.Serving
		}
		go registry.Announce(ctx, c.gateway.URL, serverKey, self, state, heartbeat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
		return fake, silence
	}
	_, _ = announce("aws-1", "aws")
	azure1, _ := announce("azure-1", "azure")
	_, silence := announce("azure-2", "azure")

	c.wantValue(t, `gateway_servers{cloud="aws",state="serving"}`, 1)
	c.wantValue(t, `gateway_servers{cloud="azure",state="serving"}`, 2)
	c.wantValue(t, `gateway_servers{cloud="azure",state="draining"}`, 0)
	c.wantValue(t, `gateway_server_slots{cloud="azure",server="azure-1"}`, 3)
	c.wantValue(t, `gateway_server_cache_tokens{cloud="azure",server="azure-1"}`, 7000)
	if _, found := c.metric(t, `gateway_servers{cloud="",state="serving"}`); found {
		t.Error("the page still counts servers with no cloud, and every server named one")
	}

	drain(t, azure1, true)
	c.wantValue(t, `gateway_servers{cloud="azure",state="draining"}`, 1)
	c.wantValue(t, `gateway_servers{cloud="azure",state="serving"}`, 1)
	// A draining server is still running and still paid for, so its size
	// stays on the page. It is given no requests, so its slots in use do
	// not.
	c.wantValue(t, `gateway_server_slots{cloud="azure",server="azure-1"}`, 3)
	if _, found := c.metric(t, `gateway_server_slots_in_use{server="azure-1"}`); found {
		t.Error("the page shows slots in use for a draining server, which is given no requests")
	}

	// A server that is gone leaves the page. It is not shown at its last
	// value, which would have a dashboard draw a dead server.
	silence()
	c.wantValue(t, `gateway_servers{cloud="azure",state="serving"}`, 0)
	eventually(t, "azure-2 has left the page", func() bool {
		_, found := c.metric(t, `gateway_server_slots{cloud="azure",server="azure-2"}`)
		return !found
	})
}

// A conversation whose server is taken out of service has its next turn
// answered by the other server, which has to read all of it again. The
// page counts that move, and counts nothing for a turn that stays.
func TestMetricsCountAConversationThatChangesServer(t *testing.T) {
	c := start(t, 0, fakeserver.Behavior{ReplyTokens: 2})
	one, _ := c.join(t, "fake-1")
	two, _ := c.join(t, "fake-2")

	c.send(t, conversation("mover", 1, true))
	c.send(t, conversation("mover", 2, true))
	c.wantValue(t, "gateway_conversation_moves_total", 0)
	home, other := one, two
	if two.Stats().Started == 2 {
		home, other = two, one
	}
	if home.Stats().Started != 2 {
		t.Fatalf("the first two turns were not answered by one server: %+v and %+v", one.Stats(), two.Stats())
	}

	drain(t, home, true)
	eventually(t, "the gateway shows the conversation's server draining", func() bool {
		for _, s := range c.servers(t) {
			if s.State == registry.Draining {
				return true
			}
		}
		return false
	})
	c.send(t, conversation("mover", 3, true))
	if other.Stats().Started != 1 {
		t.Fatalf("the third turn was not answered by the other server: %+v", other.Stats())
	}
	c.wantValue(t, "gateway_conversation_moves_total", 1)
	c.send(t, conversation("mover", 4, true))
	c.wantValue(t, "gateway_conversation_moves_total", 1)
}
