// These tests state which model servers the list offers for new requests
// (Servers) and what it shows of every server it knows (Known), as servers
// report their state and as tries on them fail.
package registry_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// rest is how long a server is set aside the first time in these tests.
const rest = 200 * time.Millisecond

var limits = registry.Limits{DropAfter: time.Minute, SetAsideAfter: 3, SetAsideFor: rest}

func server(id string) core.Server {
	return core.Server{ID: core.ServerID(id), URL: "http://" + id + ":8000", Slots: 4, CacheTokens: 1000}
}

// list is a list that the servers s1, s2 and so on have joined as serving.
func list(t *testing.T, l registry.Limits, n int) *registry.Live {
	t.Helper()
	live := registry.NewLive(nil, l, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for i := range n {
		if err := live.Heartbeat(server("s"+string(rune('1'+i))), registry.Serving); err != nil {
			t.Fatal(err)
		}
	}
	return live
}

// offered is the servers the list would give a new request, as "id:slots".
func offered(t *testing.T, live *registry.Live) string {
	t.Helper()
	servers, err := live.Servers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range servers {
		out = append(out, string(s.ID)+":"+string(rune('0'+s.Slots)))
	}
	return strings.Join(out, " ")
}

// known is every server the list knows of, as "id:state".
func known(live *registry.Live) string {
	var out []string
	for _, s := range live.Known() {
		out = append(out, string(s.ID)+":"+string(s.State))
	}
	return strings.Join(out, " ")
}

// fail reports tries on a server that begin now and fail at once.
func fail(live *registry.Live, id string, times int) {
	for range times {
		live.Tried(core.ServerID(id), time.Now(), true)
	}
}

// works reports a try on a server that begins now and ends well.
func works(live *registry.Live, id string) {
	live.Tried(core.ServerID(id), time.Now(), false)
}

// A heartbeat says what state the server is in. Only a serving server is
// offered for requests, and every server is shown with its state.
func TestOnlyAServingServerIsOfferedAndEveryServerIsShown(t *testing.T) {
	live := list(t, limits, 1)
	beat := func(state registry.State) {
		t.Helper()
		if err := live.Heartbeat(server("s2"), state); err != nil {
			t.Fatal(err)
		}
	}

	beat(registry.Starting)
	if got, all := offered(t, live), known(live); got != "s1:4" || all != "s1:serving s2:starting" {
		t.Errorf("while s2 starts: offered %q, known %q; want only s1 offered and s2 shown as starting", got, all)
	}
	beat(registry.Serving)
	if got, all := offered(t, live), known(live); got != "s1:4 s2:4" || all != "s1:serving s2:serving" {
		t.Errorf("once s2 serves: offered %q, known %q; want both", got, all)
	}
	beat(registry.Draining)
	if got, all := offered(t, live), known(live); got != "s1:4" || all != "s1:serving s2:draining" {
		t.Errorf("while s2 drains: offered %q, known %q; want only s1 offered and s2 shown as draining", got, all)
	}
	beat(registry.Serving) // the drain is called off
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Errorf("after the drain is called off: offered %q, want both", got)
	}
}

// The state travels in the heartbeat's body. A body without one is from a
// server that serves, so a server that knows nothing of states still joins.
// A server cannot call itself set aside: that is the gateway's verdict.
func TestHeartbeatCarriesTheStateOverHTTP(t *testing.T) {
	live := list(t, limits, 0)
	mux := http.NewServeMux()
	mux.Handle("PUT /servers/{id}", live.Handler("server-key"))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	put := func(id, state string) int {
		t.Helper()
		body := `{"url":"http://` + id + `:8000","slots":4,"cache_tokens":1000` + state + `}`
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/servers/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer server-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for id, state := range map[string]string{"a": "", "b": `,"state":"serving"`, "c": `,"state":"starting"`, "d": `,"state":"draining"`} {
		if got := put(id, state); got != http.StatusNoContent {
			t.Errorf("a heartbeat with %q answered %d, want 204", state, got)
		}
	}
	if got, all := offered(t, live), known(live); got != "a:4 b:4" || all != "a:serving b:serving c:starting d:draining" {
		t.Errorf("offered %q, known %q; want a and b offered and each server shown in the state it sent", got, all)
	}
	for _, state := range []string{`,"state":"set_aside"`, `,"state":"resting"`, `,"state":3`} {
		if got := put("e", state); got != http.StatusBadRequest {
			t.Errorf("a heartbeat with %q answered %d, want 400", state, got)
		}
	}
	if all := known(live); strings.Contains(all, "e:") {
		t.Errorf("known %q, want nothing of the server whose heartbeats were refused", all)
	}
}

// A server whose heartbeats arrive and whose requests all fail must stop
// being offered. It takes three failed tries in a row, so that one bad
// request cannot take a server out, and a try that works in between starts
// the count again.
func TestServerIsSetAsideAfterThreeFailedTriesInARow(t *testing.T) {
	live := list(t, limits, 2)

	fail(live, "s1", 2)
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Errorf("after two failures: offered %q, want both servers still", got)
	}
	works(live, "s1")
	fail(live, "s1", 2)
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Errorf("after two failures, a success and two more failures: offered %q, want both servers still", got)
	}
	fail(live, "s1", 1)
	if got, all := offered(t, live), known(live); got != "s2:4" || all != "s1:set_aside s2:serving" {
		t.Errorf("after three failures in a row: offered %q, known %q; want only s2 offered and s1 shown as set aside", got, all)
	}
}

// When its time aside is over, nobody knows whether the server works again.
// It is offered with one slot, so that one request finds out. If that
// request works, the server is back in full.
func TestServerSetAsideIsTriedAgainWithOneSlotAndComesBackWhenThatWorks(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)

	time.Sleep(rest / 2)
	if got := offered(t, live); got != "s2:4" {
		t.Errorf("half way through its time aside: offered %q, want only s2", got)
	}
	time.Sleep(rest)
	if got, all := offered(t, live), known(live); got != "s1:1 s2:4" || all != "s1:set_aside s2:serving" {
		t.Errorf("after its time aside: offered %q, known %q; want s1 offered with one slot and still shown as set aside", got, all)
	}
	works(live, "s1")
	if got, all := offered(t, live), known(live); got != "s1:4 s2:4" || all != "s1:serving s2:serving" {
		t.Errorf("after a request on it worked: offered %q, known %q; want s1 back in full", got, all)
	}
	fail(live, "s1", 2)
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Errorf("two failures after it came back: offered %q, want both servers, as the count started again", got)
	}
}

// If the request that tries the server fails too, the server is set aside
// again, for twice as long: a server that stays broken is tried less and
// less often.
func TestServerThatFailsItsTrialIsSetAsideForTwiceAsLong(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s1:1 s2:4" {
		t.Fatalf("after its time aside: offered %q, want s1 with one slot", got)
	}

	fail(live, "s1", 1)
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s2:4" {
		t.Errorf("one time aside after the failed trial: offered %q, want only s2, as s1 now rests twice as long", got)
	}
	time.Sleep(rest)
	if got := offered(t, live); got != "s1:1 s2:4" {
		t.Errorf("two times aside after the failed trial: offered %q, want s1 with one slot again", got)
	}
}

// Requests that were already running on a server when it was set aside may
// fail after it. They are the same fault, and must not make the server rest
// longer: not while it is aside, and not when they fail after its time
// aside is over, while the one request that tries it is still running.
func TestFailuresOfRequestsAlreadyRunningDoNotLengthenTheTimeAside(t *testing.T) {
	live := list(t, limits, 2)
	before := time.Now()
	fail(live, "s1", 3)
	for range 4 { // the others that were running there
		live.Tried("s1", before, true)
	}
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s1:1 s2:4" {
		t.Errorf("after one time aside: offered %q, want s1 with one slot", got)
	}
	live.Tried("s1", before, true) // one more of them, later still
	if got := offered(t, live); got != "s1:1 s2:4" {
		t.Errorf("after an old request failed during the trial: offered %q, want s1 still offered with one slot", got)
	}
}

// A reply can run for minutes. One that began while the server was well
// can end well after the server broke and was set aside. That is old
// evidence: the server stays set aside, and its time aside still doubles
// when the request that tries it fails.
func TestReplyThatBeganBeforeTheServerWasSetAsideDoesNotPutItBack(t *testing.T) {
	live := list(t, limits, 2)
	longAgo := time.Now()
	fail(live, "s1", 3)

	live.Began("s1", longAgo)        // an old reply that was slow to start sends its first token
	live.Tried("s1", longAgo, false) // and ends well
	if got, all := offered(t, live), known(live); got != "s2:4" || all != "s1:set_aside s2:serving" {
		t.Errorf("after a reply that began before the failures ended well: offered %q, known %q; want s1 still set aside", got, all)
	}

	time.Sleep(rest + rest/4)
	fail(live, "s1", 1)              // the request that tries it fails
	live.Tried("s1", longAgo, false) // another old reply ends well
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s2:4" {
		t.Errorf("one time aside after the failed trial: offered %q, want only s2: the old replies must not start the doubling over", got)
	}
}

// "Before the server was set aside" means before the last time it was. A
// server on probation has all its slots, so several replies begin there.
// When one of them fails, the server is set aside again, and the others
// that began on probation are now old evidence too.
func TestReplyThatBeganBeforeTheSecondTimeAsideDoesNotPutTheServerBack(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)
	time.Sleep(rest + rest/4)
	onProbation := time.Now()
	live.Began("s1", onProbation) // the request that tries it begins a reply
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Fatalf("on probation: offered %q, want s1 with all its slots", got)
	}
	time.Sleep(time.Millisecond)
	fail(live, "s1", 1) // another reply fails: set aside for the second time

	live.Tried("s1", onProbation, false) // a reply that began on probation ends well
	if got, all := offered(t, live), known(live); got != "s2:4" || all != "s1:set_aside s2:serving" {
		t.Errorf("after a reply from before the second time aside ended well: offered %q, known %q; want s1 still set aside", got, all)
	}
}

// When every server is set aside, all are offered. A try that begins on a
// server during its time aside is new evidence: if it ends well, the server
// is back.
func TestReplyThatBeginsDuringTheTimeAsideAndEndsWellPutsTheServerBack(t *testing.T) {
	live := list(t, limits, 1)
	fail(live, "s1", 3)
	if all := known(live); all != "s1:set_aside" {
		t.Fatalf("known %q, want s1 set aside", all)
	}
	time.Sleep(time.Millisecond)
	works(live, "s1")
	if got, all := offered(t, live), known(live); got != "s1:4" || all != "s1:serving" {
		t.Errorf("after a reply that began during the time aside ended well: offered %q, known %q; want s1 serving", got, all)
	}
}

// When every server is set aside, all are offered, so new tries begin on a
// server during its time aside. If they fail, the time does not grow.
func TestFailuresDuringTheTimeAsideDoNotLengthenIt(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)
	fail(live, "s1", 4)
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s1:1 s2:4" {
		t.Errorf("after one time aside: offered %q, want s1 with one slot", got)
	}
}

// A reply can run for minutes. A server on trial that has begun a reply is
// given its other slots back at once. It is on probation until a reply has
// ended well: a server can begin every reply and finish none, and then one
// more failure sets it aside again, for longer.
func TestServerOnTrialThatBeginsAReplyGetsItsSlotsBackOnProbation(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)
	time.Sleep(rest + rest/4)

	live.Began("s1", time.Now())
	if got, all := offered(t, live), known(live); got != "s1:4 s2:4" || all != "s1:serving s2:serving" {
		t.Errorf("after the trial began a reply: offered %q, known %q; want s1 back in full", got, all)
	}
	fail(live, "s1", 1)
	if got := offered(t, live); got != "s2:4" {
		t.Errorf("after that reply failed: offered %q, want s1 set aside again at once", got)
	}
	time.Sleep(rest + rest/4)
	if got := offered(t, live); got != "s2:4" {
		t.Errorf("one time aside later: offered %q, want s1 still aside, as it now rests twice as long", got)
	}

	// A server that was never set aside is not put on probation by
	// beginning a reply: two failures still leave it on the list.
	live.Began("s2", time.Now())
	fail(live, "s2", 2)
	if got := offered(t, live); !strings.Contains(got, "s2:4") {
		t.Errorf("after s2 began a reply and failed twice: offered %q, want s2 still offered", got)
	}
}

// If every server is failing, leaving them all out would refuse every
// request for certain. Trying one may work, so all are offered.
func TestWhenEveryServerIsSetAsideAllAreOffered(t *testing.T) {
	live := list(t, limits, 2)
	fail(live, "s1", 3)
	fail(live, "s2", 3)
	if got, all := offered(t, live), known(live); got != "s1:4 s2:4" || all != "s1:set_aside s2:set_aside" {
		t.Errorf("offered %q, known %q; want both offered and both shown as set aside", got, all)
	}

	// A server that is draining was taken out on purpose, and stays out.
	if err := live.Heartbeat(server("s3"), registry.Draining); err != nil {
		t.Fatal(err)
	}
	if got := offered(t, live); got != "s1:4 s2:4" {
		t.Errorf("with a draining server on the list: offered %q, want the draining one left out", got)
	}
}

// A server named in the config file sends no heartbeats and is never
// dropped. Being set aside is the only way it stops getting requests when
// it is broken.
func TestServerFromTheConfigFileIsSetAsideToo(t *testing.T) {
	live := registry.NewLive([]core.Server{server("fixed1"), server("fixed2")}, limits, slog.New(slog.NewTextHandler(io.Discard, nil)))
	fail(live, "fixed1", 3)
	if got, all := offered(t, live), known(live); got != "fixed2:4" || all != "fixed1:set_aside fixed2:serving" {
		t.Errorf("offered %q, known %q; want only fixed2 offered", got, all)
	}
}

// A list made with no limit never sets a server aside. That is for programs
// and tests that want no breaker. The gateway's config file cannot ask for
// it: there, set_aside_after 0 means the default.
func TestServersAreNeverSetAsideWhenTheLimitIsZero(t *testing.T) {
	live := list(t, registry.Limits{DropAfter: time.Minute}, 1)
	fail(live, "s1", 50)
	if got, all := offered(t, live), known(live); got != "s1:4" || all != "s1:serving" {
		t.Errorf("offered %q, known %q; want the server still offered", got, all)
	}
}

// A report about a server that has left the list in the meantime is
// ignored.
func TestReportAboutAServerThatHasLeftIsIgnored(t *testing.T) {
	live := list(t, limits, 1)
	fail(live, "gone", 5)
	live.Began("gone", time.Now())
	if all := known(live); all != "s1:serving" {
		t.Errorf("known %q, want only s1", all)
	}
}
