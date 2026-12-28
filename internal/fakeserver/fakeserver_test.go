package fakeserver

import (
	"encoding/json"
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

// Two requests that together need more memory than the server has. The
// one that arrived second is paused and computed again, and both replies
// still arrive whole.
func TestRequestsBeyondMemoryArePausedAndStillFinishWhole(t *testing.T) {
	// Each request holds about 5 prompt tokens and 40 reply tokens. The
	// limit fits one of them and not two.
	fake := New(Config{CacheTokens: 60, Behavior: Behavior{ReplyTokens: 40, TokensPerSecond: 400}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	replies := make(chan string, 2)
	for range 2 {
		go func() {
			var reply openai.Chunk
			resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				replies <- err.Error()
				return
			}
			defer resp.Body.Close()
			if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || len(reply.Choices) != 1 {
				replies <- "no reply"
				return
			}
			replies <- reply.Choices[0].Message.Content
		}()
	}
	for range 2 {
		if got := <-replies; got != Reply(40) {
			t.Errorf("reply is %q, want all 40 tokens", got)
		}
	}
	if s := fake.Stats(); s.Preemptions == 0 || s.Completed != 2 || s.TokensHeld != 0 {
		t.Errorf("stats %+v, want at least one preemption, both replies completed and no tokens held", s)
	}
}

func TestRequestsWithinMemoryAreNeverPaused(t *testing.T) {
	fake := New(Config{CacheTokens: 100, Behavior: Behavior{ReplyTokens: 40}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	done := make(chan struct{})
	for range 2 {
		go func() {
			defer func() { done <- struct{}{} }()
			resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`))
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	<-done
	<-done
	if s := fake.Stats(); s.Preemptions != 0 || s.Completed != 2 {
		t.Errorf("stats %+v, want two completed replies and no preemption", s)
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
