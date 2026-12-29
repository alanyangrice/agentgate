package control_test

import (
	"context"
	"github.com/alanyangrice/agentgate/internal/admission"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests read the autoscaler's /metrics page as Prometheus would, and
// hold it to what the autoscaler did.

// page is what GET /metrics answers for one autoscaler at this moment:
// each series, written as on the page with its labels in alphabetical
// order, and its value.
func page(t *testing.T, c *control.Controller) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c.Metrics())
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	text, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics answered %d: %s", rec.Code, text)
	}
	out := map[string]float64{}
	for _, line := range strings.Split(string(text), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		series, value, _ := strings.Cut(line, " ")
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatalf("the line %q has no number", line)
		}
		out[series] = v
	}
	return out
}

// shows checks one series of the page, to a cent.
func shows(t *testing.T, got map[string]float64, series string, want float64) {
	t.Helper()
	v, ok := got[series]
	if !ok {
		t.Errorf("the page has no %s", series)
	} else if math.Abs(v-want) > 0.01 {
		t.Errorf("%s is %v, want %v", series, v, want)
	}
}

// Before the first look there is nothing to report, and the page says
// nothing. Zeros would be drawn as "every server stopped, nothing spent".
func TestMetricsSayNothingBeforeTheFirstLook(t *testing.T) {
	b := newBench(t)
	if got := page(t, b.controller(t, nil, canned(t, oneAgent()))); len(got) != 0 {
		t.Errorf("before any look the page has %v, want nothing", got)
	}
}

// One server in each cloud runs for ten seconds, one at a dollar a second
// and one at two. The page shows the bill, each cloud's share of it, what
// each cloud charges and the cap, and they are the numbers the autoscaler
// itself goes by.
func TestMetricsShowTheBillInTotalAndByCloud(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.cfg.SpendingCap = 500
	b.start(t, "fake-1", "fake-2")
	c := b.controller(t, nil, bothServing(t))
	t0 := time.Now()
	c.Step(context.Background(), t0)
	st := c.Step(context.Background(), t0.Add(10*time.Second))

	got := page(t, c)
	shows(t, got, "gateway_autoscaler_spent_dollars_total", 30)
	shows(t, got, "gateway_autoscaler_spent_dollars_total", st.Spent)
	shows(t, got, `gateway_autoscaler_cloud_spent_dollars_total{cloud="aws"}`, 10)
	shows(t, got, `gateway_autoscaler_cloud_spent_dollars_total{cloud="azure"}`, 20)
	shows(t, got, `gateway_autoscaler_cloud_price_dollars_per_hour{cloud="aws"}`, 3600)
	shows(t, got, `gateway_autoscaler_cloud_price_dollars_per_hour{cloud="azure"}`, 7200)
	shows(t, got, "gateway_autoscaler_spending_cap_dollars", 500)
	shows(t, got, "gateway_autoscaler_last_look_timestamp_seconds", float64(t0.Add(10*time.Second).UnixNano())/1e9)
}

// What each cloud has cost is kept in the bill file with the total, so an
// autoscaler that is started again carries both on, and charges the time
// nobody was looking to the cloud whose server ran through it.
func TestTheBillByCloudSurvivesARestartOfTheAutoscaler(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.opt.BillFile = filepath.Join(b.dir, "bill")
	b.start(t, "fake-1", "fake-2")
	gateway := bothServing(t)
	t0 := time.Now()
	first := b.controller(t, nil, gateway)
	first.Step(context.Background(), t0)
	first.Step(context.Background(), t0.Add(5*time.Second))

	second := b.controller(t, nil, gateway)
	second.Step(context.Background(), t0.Add(15*time.Second))
	got := page(t, second)
	shows(t, got, "gateway_autoscaler_spent_dollars_total", 45)
	shows(t, got, `gateway_autoscaler_cloud_spent_dollars_total{cloud="aws"}`, 15)
	shows(t, got, `gateway_autoscaler_cloud_spent_dollars_total{cloud="azure"}`, 30)
}

// With no cloud named there is one group of servers, and its money is
// shown under a cloud with no name, so that the two numbers still agree.
func TestWithNoCloudNamedTheBillIsShownUnderNoName(t *testing.T) {
	b := newBench(t)
	b.cfg.PricePerHour = 3600
	b.start(t, "fake-1")
	c := b.controller(t, nil, canned(t, oneAgent(), listed("fake-1", anyServer(t), registry.Serving, 0)))
	t0 := time.Now()
	c.Step(context.Background(), t0)
	c.Step(context.Background(), t0.Add(4*time.Second))
	got := page(t, c)
	shows(t, got, "gateway_autoscaler_spent_dollars_total", 4)
	shows(t, got, `gateway_autoscaler_cloud_spent_dollars_total{cloud=""}`, 4)
	shows(t, got, `gateway_autoscaler_cloud_price_dollars_per_hour{cloud=""}`, 3600)
	shows(t, got, "gateway_autoscaler_spending_cap_dollars", 0)
}

// The page shows the state of every server, the ones that are stopped
// too, with a 1 for the state it is in and a 0 for each of the others, and
// what the autoscaler decided and why.
func TestMetricsShowEachServersStateAndTheDecision(t *testing.T) {
	b := newBench(t)
	twoClouds(&b.cfg, b.pool.InClouds)
	b.start(t, "fake-2")
	c := b.controller(t, nil, canned(t, oneAgent(), listed("fake-2", anyServer(t), registry.Serving, 0)))
	st := c.Step(context.Background(), time.Now())
	if st.Want != 1 || st.Reason != "steady" {
		t.Fatalf("with one agent and one server serving the autoscaler wants %d for %q, want 1 and steady", st.Want, st.Reason)
	}
	// A second look, so that the count of looks is seen to add up.
	if st = c.Step(context.Background(), time.Now()); st.Reason != "steady" {
		t.Fatalf("the second look gave the reason %q, want steady", st.Reason)
	}

	got := page(t, c)
	for state, on := range map[string]float64{"stopped": 0, "starting": 0, "ready": 1, "draining": 0} {
		shows(t, got, `gateway_autoscaler_server_state{cloud="aws",server="fake-2",state="`+state+`"}`, on)
	}
	for state, on := range map[string]float64{"stopped": 1, "starting": 0, "ready": 0, "draining": 0} {
		shows(t, got, `gateway_autoscaler_server_state{cloud="azure",server="fake-1",state="`+state+`"}`, on)
	}
	for reason, looks := range map[string]float64{"steady": 2, "grow": 0, "shrink": 0, "drain_under_way": 0, "stale_counts": 0, "cap_reached": 0} {
		shows(t, got, `gateway_autoscaler_looks_total{reason="`+reason+`"}`, looks)
	}
	shows(t, got, "gateway_autoscaler_servers_wanted", 1)
	shows(t, got, "gateway_autoscaler_servers_needed", float64(st.Need))
	shows(t, got, "gateway_autoscaler_active_agents", 1)
	shows(t, got, "gateway_autoscaler_waiting_requests", 0)
	shows(t, got, "gateway_autoscaler_startup_seconds", st.StartupSeconds)
	shows(t, got, "gateway_autoscaler_acting", 1)
	shows(t, got, "gateway_autoscaler_look_ok", 1)
	shows(t, got, "gateway_autoscaler_failed_steps", 0)
	shows(t, got, `gateway_autoscaler_cloud_closed{cloud="aws"}`, 0)
}

// What the rule asked for and what was decided are two numbers. With more
// agents than the servers allowed can hold they differ, and the page must
// not show one for the other.
func TestMetricsTellServersNeededFromServersWanted(t *testing.T) {
	b := newBench(t)
	b.start(t, "fake-2")
	var crowd admission.Snapshot
	for i := range 12 {
		crowd.Conversations = append(crowd.Conversations, admission.ConversationSeen{ID: uint64(i + 1), PromptTokens: 9_000, SecondsSinceSeen: 0.1})
	}
	c := b.controller(t, nil, canned(t, crowd, listed("fake-2", anyServer(t), registry.Serving, 0)))
	st := c.Step(context.Background(), time.Now())
	if st.Need <= st.Want {
		t.Fatalf("twelve large conversations need %d servers and %d are wanted; this test needs the limit to bite", st.Need, st.Want)
	}
	got := page(t, c)
	shows(t, got, "gateway_autoscaler_servers_needed", float64(st.Need))
	shows(t, got, "gateway_autoscaler_servers_wanted", float64(st.Want))
}

// A look that a gateway did not answer is shown as not ok and decided on
// stale counts. A cloud that refused a start is shown closed, and the
// refused start as a failed step.
func TestMetricsShowALookThatCouldNotSeeAndACloudThatRefused(t *testing.T) {
	b := newBench(t)
	twoClouds(&b.cfg, b.pool.InClouds)
	b.opt.Retry = time.Minute
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	blind := b.controller(t, nil, canned(t, oneAgent()), dead.URL)
	blind.Step(context.Background(), time.Now())
	got := page(t, blind)
	shows(t, got, "gateway_autoscaler_look_ok", 0)
	shows(t, got, `gateway_autoscaler_looks_total{reason="stale_counts"}`, 1)
	shows(t, got, `gateway_autoscaler_looks_total{reason="steady"}`, 0)
	shows(t, got, "gateway_autoscaler_acting", 1)

	full(t, b.dir, "aws")
	c := b.controller(t, nil, canned(t, oneAgent()))
	st := c.Step(context.Background(), time.Now())
	if len(st.Steps) != 1 || st.Steps[0].Error == "" {
		t.Fatalf("with aws full and an agent active the steps were %+v, want one refused start", st.Steps)
	}
	got = page(t, c)
	shows(t, got, "gateway_autoscaler_failed_steps", 1)
	shows(t, got, "gateway_autoscaler_look_ok", 1)
	// The cloud is closed from the next look on, which also starts the
	// server in the other cloud. The look after that sees it starting.
	c.Step(context.Background(), time.Now())
	c.Step(context.Background(), time.Now())
	got = page(t, c)
	shows(t, got, `gateway_autoscaler_cloud_closed{cloud="aws"}`, 1)
	shows(t, got, `gateway_autoscaler_cloud_closed{cloud="azure"}`, 0)
	shows(t, got, `gateway_autoscaler_server_state{cloud="azure",server="fake-1",state="starting"}`, 1)
}

// Of two autoscalers, the one standing by says so and reports no servers
// and no money. If it reported what it last saw, or zeros, a dashboard that
// adds the two up would show servers twice or the bill halved.
func TestAnAutoscalerStandingByReportsOnlyThatItIsNotActing(t *testing.T) {
	rdb := redistest.ClientDB(t, 5)
	b := newBench(t)
	b.start(t, "fake-1")
	gateway := canned(t, oneAgent(), listed("fake-1", anyServer(t), registry.Serving, 0))
	acts, stands := b.controller(t, claim(t, rdb, "one"), gateway), b.controller(t, claim(t, rdb, "two"), gateway)
	t0 := time.Now()
	acts.Step(context.Background(), t0)
	stands.Step(context.Background(), t0)
	acts.Step(context.Background(), t0.Add(time.Second))
	stands.Step(context.Background(), t0.Add(time.Second))

	shows(t, page(t, acts), "gateway_autoscaler_acting", 1)
	got := page(t, stands)
	shows(t, got, "gateway_autoscaler_acting", 0)
	shows(t, got, "gateway_autoscaler_look_ok", 1)
	for series := range got {
		for _, live := range []string{"spent_dollars", "server_state", "servers_wanted", "looks_total"} {
			if strings.Contains(series, live) {
				t.Errorf("the autoscaler standing by reports %s", series)
			}
		}
	}
	if _, ok := page(t, acts)[`gateway_autoscaler_server_state{cloud="",server="fake-1",state="ready"}`]; !ok {
		t.Error("the autoscaler that acts does not report its server")
	}
}

// claim is one autoscaler's claim to be the one that acts.
func claim(t *testing.T, rdb *redis.Client, name string) *leader.Lease {
	t.Helper()
	id, err := leader.ParseID(name)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := leader.New(rdb, id, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}
