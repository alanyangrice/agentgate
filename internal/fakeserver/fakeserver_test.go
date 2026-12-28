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
