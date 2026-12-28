package fakeserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/openai"
)

const chatBody = `{"model":"fake-model","max_tokens":2,"messages":[{"role":"user","content":"hi"}]}`

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestNotReadyUntilStartupDelayPasses(t *testing.T) {
	ts := httptest.NewServer(New(Config{StartupDelay: 150 * time.Millisecond}).Handler())
	defer ts.Close()

	health, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	health.Body.Close()
	chat := post(t, ts.URL+"/v1/chat/completions", chatBody)
	if health.StatusCode != http.StatusServiceUnavailable || chat.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("while starting: health %s, chat %s; want 503 for both", health.Status, chat.Status)
	}

	time.Sleep(200 * time.Millisecond)
	if chat := post(t, ts.URL+"/v1/chat/completions", chatBody); chat.StatusCode != http.StatusOK {
		t.Fatalf("after starting: chat %s, want 200", chat.Status)
	}
}

func TestReplyStopsAtTheClientsCap(t *testing.T) {
	ts := httptest.NewServer(New(Config{}).Handler())
	defer ts.Close()

	var reply openai.Chunk
	if err := json.NewDecoder(post(t, ts.URL+"/v1/chat/completions", chatBody).Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	c := reply.Choices[0]
	if c.Message.Content != Reply(2) || *c.FinishReason != "length" || reply.Usage.CompletionTokens != 2 {
		t.Fatalf("got %q finish=%q usage=%+v, want 2 tokens cut by length", c.Message.Content, *c.FinishReason, reply.Usage)
	}
}

func TestBehaviorCanBeChangedOverHTTP(t *testing.T) {
	ts := httptest.NewServer(New(Config{}).Handler())
	defer ts.Close()
	put := func(body string) int {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/fake/behavior", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := put(`{"fail_status":503}`); got != http.StatusNoContent {
		t.Fatalf("PUT /fake/behavior answered %d, want 204", got)
	}
	if chat := post(t, ts.URL+"/v1/chat/completions", chatBody); chat.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after fail_status 503: chat %s, want 503", chat.Status)
	}
	if got := put(`{"fail_staus":503}`); got != http.StatusBadRequest {
		t.Fatalf("a misspelled setting answered %d, want 400", got)
	}

	var stats Stats
	resp, err := http.Get(ts.URL + "/fake/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil || stats.Started != 0 {
		t.Fatalf("stats %+v (%v), want no request started", stats, err)
	}
}

const streamBody = `{"model":"fake-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`

// events reads a streamed reply to the end of the connection and returns
// the data of each event.
func events(t *testing.T, resp *http.Response) []string {
	t.Helper()
	var all []string
	r := openai.NewEventReader(resp.Body)
	for {
		data, err := r.Next()
		if err != nil {
			return all
		}
		all = append(all, string(data))
	}
}

// This is how vLLM reports a failure in mid-reply. The connection stays
// healthy and the stream ends with [DONE], so only the error event tells a
// reader that the reply is not whole.
func TestMidReplyFailureIsAnErrorEventFollowedByDone(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReplyTokens: 10, ErrorAfterTokens: 2}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	got := events(t, post(t, ts.URL+"/v1/chat/completions", streamBody))
	if len(got) != 5 { // the opening event, two tokens, the error, [DONE]
		t.Fatalf("got %d events %q, want 5", len(got), got)
	}
	var failure openai.ErrorBody
	if err := json.Unmarshal([]byte(got[3]), &failure); err != nil || failure.Error.Type != "InternalServerError" || failure.Error.Code != float64(500) {
		t.Errorf("event before the last is %q, want an InternalServerError error with code 500", got[3])
	}
	if got[4] != openai.Done {
		t.Errorf("last event is %q, want [DONE]", got[4])
	}
	if s := fake.Stats(); s.Errored != 1 || s.Completed != 0 || s.InFlight != 0 {
		t.Errorf("stats %+v, want one errored reply and none completed", s)
	}

	whole := post(t, ts.URL+"/v1/chat/completions", chatBody)
	if whole.StatusCode != http.StatusOK {
		t.Fatalf("a 2-token unstreamed reply got %s, want 200: it ends before the failure point", whole.Status)
	}
	long := post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`)
	if long.StatusCode != http.StatusInternalServerError {
		t.Fatalf("an unstreamed reply that reaches the failure point got %s, want 500", long.Status)
	}
}

func TestStalledReplySendsNothingMoreUntilTheCallerLeaves(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReplyTokens: 10, StallAfterTokens: 2}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	resp := post(t, ts.URL+"/v1/chat/completions", streamBody)
	r := openai.NewEventReader(resp.Body)
	for range 3 { // the opening event and two tokens
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
	}
	next := make(chan error, 1)
	go func() { _, err := r.Next(); next <- err }()
	select {
	case err := <-next:
		t.Fatalf("the stream went on after the stall point (err %v), want silence", err)
	case <-time.After(200 * time.Millisecond):
	}
	if s := fake.Stats(); s.InFlight != 1 {
		t.Fatalf("stats %+v, want the stalled reply still in flight", s)
	}

	resp.Body.Close() // the caller gives up
	waitFor(t, "the server lets go of the stalled reply", func() bool {
		s := fake.Stats()
		return s.InFlight == 0 && s.Canceled == 1 && s.TokensHeld == 0
	})
}

// A gateway gives a slot to the next request the moment it reads the end
// of a reply. The server must have counted that reply out by then, or its
// own count would show one request too many for an instant.
func TestReplyIsCountedOutBeforeItsClosingEventIsSent(t *testing.T) {
	fake := countedAtDone(t, Behavior{ReplyTokens: 3}, func(s Stats) int { return s.Completed })
	if s := fake.Stats(); s.PeakInFlight != 1 {
		t.Fatalf("replies asked for one after another peaked at %d in flight, want 1", s.PeakInFlight)
	}
}

// The same for a reply that fails in the middle the way vLLM's do. The
// gateway frees the slot when it reads the error event.
func TestFailedReplyIsCountedOutBeforeItsErrorEventIsSent(t *testing.T) {
	countedAtDone(t, Behavior{ReplyTokens: 10, ErrorAfterTokens: 2}, func(s Stats) int { return s.Errored })
}

// countedAtDone asks for 200 streamed replies one after another and reads
// the server's stats the moment each [DONE] arrives, before the connection
// has ended. Each time nothing may be in flight, and ended, which picks the
// count the reply belongs in, must have gone up by one.
func countedAtDone(t *testing.T, b Behavior, ended func(Stats) int) *Server {
	t.Helper()
	fake := New(Config{Behavior: b})
	ts := httptest.NewServer(fake.Handler())
	t.Cleanup(ts.Close)
	for i := range 200 {
		resp := post(t, ts.URL+"/v1/chat/completions", streamBody)
		r := openai.NewEventReader(resp.Body)
		for {
			data, err := r.Next()
			if err != nil {
				t.Fatalf("reply %d ended without [DONE]: %v", i+1, err)
			}
			if string(data) == openai.Done {
				break
			}
		}
		s := fake.Stats()
		resp.Body.Close()
		if s.InFlight != 0 || ended(s) != i+1 {
			t.Fatalf("at the [DONE] of reply %d the server counts %d in flight and %d ended, want 0 and %d (%+v)", i+1, s.InFlight, ended(s), i+1, s)
		}
	}
	return fake
}

func TestStatsKeepTheMostRepliesGeneratedAtOnce(t *testing.T) {
	fake := New(Config{Behavior: Behavior{StallAfterTokens: 1}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	// Three replies that never end by themselves, so all three run at once.
	var replies []*http.Response
	for range 3 {
		replies = append(replies, post(t, ts.URL+"/v1/chat/completions", streamBody))
	}
	waitFor(t, "three replies are being generated", func() bool { return fake.Stats().InFlight == 3 })
	for _, resp := range replies {
		resp.Body.Close() // the caller gives up
	}
	waitFor(t, "the server has let go of all three", func() bool { return fake.Stats().InFlight == 0 })
	// One more, alone, must not lower the peak.
	fake.SetBehavior(Behavior{ReplyTokens: 2})
	post(t, ts.URL+"/v1/chat/completions", chatBody).Body.Close()

	resp, err := http.Get(ts.URL + "/fake/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var seen map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&seen); err != nil {
		t.Fatal(err)
	}
	if seen["peak_in_flight"] != 3.0 || seen["in_flight"] != 0.0 {
		t.Fatalf("GET /fake/stats says in_flight %v and peak_in_flight %v, want 0 and 3", seen["in_flight"], seen["peak_in_flight"])
	}
}

func TestUnstreamedReplyIsCutWhenTheServerDropsIt(t *testing.T) {
	ts := httptest.NewServer(New(Config{Behavior: Behavior{ReplyTokens: 10, DropAfterTokens: 2}}).Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`))
	if err == nil {
		resp.Body.Close()
		t.Fatalf("got %s, want the connection cut with no reply", resp.Status)
	}
}

func TestRefusedRequestsAreCounted(t *testing.T) {
	fake := New(Config{Behavior: Behavior{FailStatus: http.StatusInternalServerError}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	for range 3 {
		post(t, ts.URL+"/v1/chat/completions", chatBody)
	}
	if s := fake.Stats(); s.Refused != 3 || s.Started != 0 {
		t.Fatalf("stats %+v, want 3 refused and none started", s)
	}
}

// The second turn of a conversation repeats the first turn's messages. The
// server reports them as cached and spends time only on what is new.
func TestRepeatedStartOfAPromptIsCachedAndQuickToRead(t *testing.T) {
	// The 400-byte first message is about 100 tokens, so reading it at
	// 400 tokens a second takes about a quarter of a second.
	fake := New(Config{Behavior: Behavior{ReplyTokens: 1, PromptTokensPerSecond: 400}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	first := `{"role":"user","content":"` + strings.Repeat("word ", 80) + `"}`
	ask := func(messages string) (openai.Usage, time.Duration) {
		start := time.Now()
		var reply openai.Chunk
		resp := post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[`+messages+`]}`)
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.Usage == nil {
			t.Fatalf("reply has no usage (%v)", err)
		}
		return *reply.Usage, time.Since(start)
	}

	cold, coldTime := ask(first)
	if cold.Cached() != 0 {
		t.Errorf("first turn: %d cached tokens, want 0", cold.Cached())
	}
	warm, warmTime := ask(first + `,{"role":"assistant","content":"ok"},{"role":"user","content":"and then?"}`)
	if warm.Cached() < cold.PromptTokens-1 || warm.Cached() >= warm.PromptTokens {
		t.Errorf("second turn: %d of %d prompt tokens cached, want the first turn's %d and not the new messages",
			warm.Cached(), warm.PromptTokens, cold.PromptTokens)
	}
	if warmTime > coldTime/2 {
		t.Errorf("second turn took %v and the first %v, want the second much quicker", warmTime, coldTime)
	}
	other, _ := ask(`{"role":"system","content":"a different conversation"}`)
	if other.Cached() > 4 { // every prompt starts with the same few bytes of JSON
		t.Errorf("an unrelated prompt: %d cached tokens, want about none", other.Cached())
	}
}

// A server's cache is as large as its memory and no larger. A conversation
// that newer ones have pushed out is read from the start again.
func TestConversationPushedOutOfMemoryIsNoLongerCached(t *testing.T) {
	fake := New(Config{CacheTokens: 250, Behavior: Behavior{ReplyTokens: 1}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	// Each conversation opens with about 100 tokens, so two fit and three
	// do not.
	opening := func(name string) string {
		return `{"role":"user","content":"` + name + strings.Repeat(" word", 78) + `"}`
	}
	cached := func(messages string) int {
		var reply openai.Chunk
		resp := post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[`+messages+`]}`)
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.Usage == nil {
			t.Fatalf("reply has no usage (%v)", err)
		}
		return reply.Usage.Cached()
	}
	next := `,{"role":"assistant","content":"ok"},{"role":"user","content":"and then?"}`

	cached(opening("first"))
	cached(opening("second"))
	if n := cached(opening("second") + next); n < 90 {
		t.Fatalf("with two conversations in memory, the second one's next turn found %d tokens cached, want its opening", n)
	}
	cached(opening("third"))                          // the first conversation is the one used longest ago
	if n := cached(opening("first") + next); n > 10 { // every opening starts with the same few bytes of JSON
		t.Errorf("the conversation pushed out of memory still had %d tokens cached, want about none", n)
	}
}

// ask sends an unstreamed chat request with a prompt of about promptTokens
// tokens and a reply capped at replyTokens. The channel delivers the reply
// text, or the reason there was none.
func ask(url string, promptTokens, replyTokens int) <-chan string {
	// The messages are counted at four bytes a token, and the JSON around
	// the content is 33 bytes.
	content := strings.Repeat("x", max(0, promptTokens*4-33))
	body := fmt.Sprintf(`{"model":"fake-model","max_tokens":%d,"messages":[{"role":"user","content":%q}]}`, replyTokens, content)
	reply := make(chan string, 1)
	go func() {
		resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			reply <- err.Error()
			return
		}
		defer resp.Body.Close()
		var whole openai.Chunk
		if err := json.NewDecoder(resp.Body).Decode(&whole); err != nil || len(whole.Choices) != 1 {
			reply <- "no reply: " + resp.Status
			return
		}
		reply <- whole.Choices[0].Message.Content
	}()
	return reply
}

// wantWhole checks that each request got its whole reply.
func wantWhole(t *testing.T, replyTokens int, replies ...<-chan string) {
	t.Helper()
	for i, reply := range replies {
		if got := <-reply; got != Reply(replyTokens) {
			t.Errorf("request %d: reply is %q, want all %d tokens", i+1, got, replyTokens)
		}
	}
}

// Two requests fit when they start, and their replies then grow past the
// server's memory. The one that started second is preempted and computed
// again, and both replies still arrive whole.
func TestRepliesThatOutgrowMemoryPreemptTheNewestRequest(t *testing.T) {
	// Each request holds 10 prompt tokens and up to 60 reply tokens.
	fake := New(Config{CacheTokens: 100, Behavior: Behavior{TokensPerSecond: 400}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	first := ask(ts.URL, 10, 60)
	waitFor(t, "the first request is running", func() bool { return fake.Stats().TokensHeld >= 10 })
	second := ask(ts.URL, 10, 60)
	waitFor(t, "the replies outgrow memory", func() bool { return fake.Stats().Preemptions == 1 })

	// A third request would fit beside the first one, but the preempted
	// request is ahead of it in the line.
	third := ask(ts.URL, 10, 1)
	wantWhole(t, 60, first, second)
	wantWhole(t, 1, third)
	if s := fake.Stats(); s.Preemptions != 1 || s.Waited != 1 || s.Completed != 3 || s.TokensHeld != 0 {
		t.Errorf("stats %+v, want 1 preemption, 1 request that waited behind it, 3 completed replies and no tokens held", s)
	}
}

// A preempted request goes to the front of the line, ahead of a request
// that was already waiting there. It had started, so it is the older of
// the two, and vLLM serves it first.
func TestPreemptedRequestGoesAheadOfOneThatWasAlreadyWaiting(t *testing.T) {
	fake := New(Config{CacheTokens: 100, Behavior: Behavior{TokensPerSecond: 200}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	first := ask(ts.URL, 10, 60)
	waitFor(t, "the first request is running", func() bool { return fake.Stats().TokensHeld >= 10 })
	second := ask(ts.URL, 10, 60)
	waitFor(t, "the second request is running", func() bool { return fake.Stats().InFlight == 2 && fake.Stats().TokensHeld >= 20 })

	// The newcomer's prompt never fits beside another request, so it waits
	// from the moment it arrives.
	var whenItArrived Stats
	newcomer := ask(ts.URL, 90, 20)
	waitFor(t, "the newcomer waits", func() bool { whenItArrived = fake.Stats(); return whenItArrived.Waited == 1 })
	if whenItArrived.Preemptions != 0 {
		t.Fatal("the newcomer arrived after the preemption, so this run shows nothing about who goes first")
	}
	waitFor(t, "the replies outgrow memory", func() bool { return fake.Stats().Preemptions == 1 })

	wantWhole(t, 60, first)
	select {
	case <-newcomer:
		t.Fatal("the newcomer was answered before the preempted request")
	case got := <-second:
		if got != Reply(60) {
			t.Errorf("the preempted request: reply is %q, want all 60 tokens", got)
		}
	}
	wantWhole(t, 20, newcomer)
	if s := fake.Stats(); s.Preemptions != 1 || s.Waited != 1 || s.Completed != 3 || s.TokensHeld != 0 {
		t.Errorf("stats %+v, want 1 preemption, 1 request that waited, 3 completed replies and no tokens held", s)
	}
}

// A request whose prompt does not fit beside the running one waits inside
// the server. That is not a preemption, because it had not started. A
// smaller request behind it waits too, though it would fit.
func TestRequestThatDoesNotFitWaitsAndHoldsUpTheOnesBehindIt(t *testing.T) {
	fake := New(Config{CacheTokens: 150, Behavior: Behavior{TokensPerSecond: 20}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	running := ask(ts.URL, 90, 4)
	waitFor(t, "the first request is running", func() bool { return fake.Stats().TokensHeld >= 90 })
	large := ask(ts.URL, 90, 4) // 90 + 90 is more than 150
	waitFor(t, "the large request waits", func() bool { return fake.Stats().Waited == 1 })
	small := ask(ts.URL, 10, 4) // 90 + 10 would fit
	waitFor(t, "the small request waits behind it", func() bool { return fake.Stats().Waited == 2 })
	if s := fake.Stats(); s.TokensHeld > 94 {
		t.Errorf("stats %+v, want only the first request's tokens held while the others wait", s)
	}

	wantWhole(t, 4, running, large, small)
	if s := fake.Stats(); s.Preemptions != 0 || s.Completed != 3 || s.TokensHeld != 0 {
		t.Errorf("stats %+v, want no preemption, 3 completed replies and no tokens held", s)
	}
}

func TestRequestAloneOnTheServerRunsHoweverLargeItIs(t *testing.T) {
	fake := New(Config{CacheTokens: 50})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	wantWhole(t, 20, ask(ts.URL, 90, 20))
	if s := fake.Stats(); s.Preemptions != 0 || s.Waited != 0 || s.Completed != 1 {
		t.Errorf("stats %+v, want one completed reply that never waited and was never preempted", s)
	}
}

func TestRequestsWithinMemoryNeverWait(t *testing.T) {
	fake := New(Config{CacheTokens: 100})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	wantWhole(t, 30, ask(ts.URL, 10, 30), ask(ts.URL, 10, 30))
	if s := fake.Stats(); s.Preemptions != 0 || s.Waited != 0 || s.Completed != 2 {
		t.Errorf("stats %+v, want two completed replies, none preempted or kept waiting", s)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
