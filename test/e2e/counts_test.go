package e2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/openai"
)

// These tests cover what the gateway reports for an autoscaler to decide
// from: which conversations are active and how large each has grown, and
// how long the request at the front of the line has waited.

// say sends one whole turn of a conversation and reads the reply to its end.
func (c *cluster) say(t *testing.T, messages string) {
	t.Helper()
	resp := c.chat(t, context.Background(), laptopKey, `{"model":"fake-model","stream":true,"messages":[`+messages+`]}`)
	defer resp.Body.Close()
	if got := readStream(t, resp.Body); !got.done {
		t.Fatalf("the reply did not finish: %q", got.text)
	}
}

func TestGatewayReportsEachConversationWithTheSizeItHasGrownTo(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 3, TokensPerSecond: 1000})
	const (
		parser = `{"role":"system","content":"You are a coding agent."},{"role":"user","content":"Fix the parser."}`
		docs   = `{"role":"system","content":"You are a coding agent."},{"role":"user","content":"Write the docs."}`
	)

	c.say(t, parser)
	one := c.snapshot(t)
	if len(one.Conversations) != 1 {
		t.Fatalf("after one agent's first turn the gateway reports %d conversations, want 1", len(one.Conversations))
	}
	first := one.Conversations[0]

	// The same agent's next turn carries the whole conversation so far.
	c.say(t, parser+`,{"role":"assistant","content":"I will run the tests."},{"role":"user","content":"Tool result: `+strings.Repeat("ok ", 200)+`"}`)
	two := c.snapshot(t)
	if len(two.Conversations) != 1 || two.Conversations[0].ID != first.ID {
		t.Fatalf("after its second turn the gateway reports %+v, want the same one conversation %d", two.Conversations, first.ID)
	}
	if grown := two.Conversations[0].PromptTokens; grown <= first.PromptTokens+100 {
		t.Errorf("the conversation is reported at %d tokens after a turn that added 200 words, and was %d", grown, first.PromptTokens)
	}

	// Another agent with the same instructions is a conversation of its own.
	c.say(t, docs)
	if three := c.snapshot(t); len(three.Conversations) != 2 {
		t.Fatalf("with a second agent the gateway reports %d conversations, want 2", len(three.Conversations))
	}

	// The ID is a string in the JSON itself, so that no reader rounds it.
	req, _ := http.NewRequest(http.MethodGet, c.gateway.URL+"/debug/admission", nil)
	req.Header.Set("Authorization", "Bearer "+laptopKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(page), `"conversations":[{"id":"`) || !strings.Contains(string(page), `"seconds_since_seen":`) {
		t.Errorf("/debug/admission does not list conversations with a string id and the time since each was seen: %s", page)
	}
}

func TestGatewayReportsHowLongTheFrontOfTheLineHasWaited(t *testing.T) {
	c := start(t, 1, fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200})
	if got := c.snapshot(t).LongestWaitSeconds; got != 0 {
		t.Fatalf("with nobody in line the longest wait is %.2f s, want 0", got)
	}

	firstCtx, endFirst := context.WithCancel(context.Background())
	defer endFirst()
	first := c.chat(t, firstCtx, laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"first"}]}`)
	defer first.Body.Close()
	if _, err := openai.NewEventReader(first.Body).Next(); err != nil {
		t.Fatal(err)
	}

	secondCtx, endSecond := context.WithCancel(context.Background())
	defer endSecond()
	go func() {
		if resp, err := c.do(secondCtx, laptopKey, `{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"second"}]}`); err == nil {
			resp.Body.Close()
		}
	}()
	eventually(t, "the second request is waiting in line", func() bool { return c.snapshot(t).Waiting == 1 })
	time.Sleep(300 * time.Millisecond)
	if got := c.snapshot(t).LongestWaitSeconds; got < 0.3 || got > 5 {
		t.Errorf("the longest wait is %.2f s after the request waited at least 0.3 s", got)
	}

	// Both clients leave. Nobody waits, so there is no wait to report.
	endSecond()
	endFirst()
	eventually(t, "the line is empty", func() bool { s := c.snapshot(t); return s.Waiting == 0 && s.LongestWaitSeconds == 0 })
	c.wantIdle(t)
}
