// These tests are about a model server that fails after the client has
// already been sent part of the reply. Each states what the client holds
// at the end, and what the next server was asked to do.
package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

// The three ways a model server fails in the middle of a reply, after its
// first two pieces of output.
func midReply(b fakeserver.Behavior) map[string]fakeserver.Behavior {
	cut, reports, silent := b, b, b
	cut.DropAfterTokens, reports.ErrorAfterTokens, silent.StallAfterTokens = 2, 2, 2
	return map[string]fakeserver.Behavior{
		"is cut off":                        cut,
		"reports a failure and then [DONE]": reports,
		"goes silent":                       silent,
	}
}

// The first server fails after two tokens of reply text have reached the
// client. The second server is asked to write on from those two tokens, and
// the client must hold one whole reply that reads as if one server wrote it.
func TestReplyCutOffAfterTextIsCarriedOnByAnotherServer(t *testing.T) {
	for how, sick := range midReply(fakeserver.Behavior{ReplyTokens: 5}) {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, fake(sick), healthy(5))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil || got.finish != "stop" {
				t.Errorf("got text %q finish=%q done=%v failure=%+v, want the whole reply, each token once, and [DONE]", got.text, got.finish, got.done, got.failure)
			}
			if got.events != 8 { // opening, 5 tokens, finish, [DONE]
				t.Errorf("the client saw %d events, want the 8 of one clean reply", got.events)
			}
			if len(got.ids) != 1 {
				t.Errorf("the reply's events carry the IDs %v, want one ID for the whole reply", got.ids)
			}

			asks := h.asks(1)
			if len(asks) != 1 {
				t.Fatalf("the second server was asked %d times, want 1", len(asks))
			}
			wantCarriedOn(t, asks[0], fakeserver.Reply(2), "")

			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
			h.wantMetric(t, `gateway_server_failures_total{server="s1"} 1`)
			h.wantMetric(t, `gateway_reply_resumes_total{source="laptop"} 1`)
			h.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 5`)
			// The two tokens handed to the second server are reply, not
			// prompt: the prompt counted is the client's own.
			var asked openai.ChatRequest
			if err := json.Unmarshal([]byte(streamed), &asked); err != nil {
				t.Fatal(err)
			}
			h.wantMetric(t, fmt.Sprintf(`gateway_prompt_tokens_total{source="laptop"} %d`, tokens.Rough{}.PromptTokens(asked)))
			h.wantMetric(t, `gateway_time_to_first_token_seconds_count{source="laptop"} 1`)
			if n := h.dead.count(); n != 0 {
				t.Errorf("a reply that was carried on left %d dead letters, want 0", n)
			}
		})
	}
}

// The request that asks a server to write on is the client's own request
// with the reply so far attached. Fields the gateway does not know must
// still be in it, and the earlier messages must be the same bytes, because a
// server finds a conversation in its cache by them.
func TestCarriedOnRequestIsTheClientsOwnWithTheReplySoFarAttached(t *testing.T) {
	const messages = `[{"role":"system","content":"be <b>brief</b> & kind"},{"role":"user","content":"hello"}`
	body := `{"model":"fake-model","stream":true,"temperature":0.2,"chat_template_kwargs":{"enable_thinking":true},"messages":` + messages + `]}`
	h := start(t, retrying, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), healthy(5))

	resp := h.chat(t, context.Background(), body)
	if got := readStream(t, resp.Body); got.text != fakeserver.Reply(5) || !got.done {
		t.Fatalf("got %q done=%v, want the whole reply", got.text, got.done)
	}
	asks := h.asks(1)
	if len(asks) != 1 {
		t.Fatalf("the second server was asked %d times, want 1", len(asks))
	}
	for _, want := range []string{
		`"temperature":0.2`,
		`"chat_template_kwargs":{"enable_thinking":true}`,
		`"model":"fake-model"`,
		`"stream":true`,
		`"messages":` + messages + `,{"role":"assistant","content":"tok0 tok1 "}]`,
	} {
		if !strings.Contains(asks[0], want) {
			t.Errorf("the request to write on is\n%s\nwant it to contain %s", asks[0], want)
		}
	}
}

// Every server fails two tokens into its own part. The client must hold
// each token once, in order, and then be told plainly that the reply is
// incomplete: an error event and no [DONE].
func TestReplyThatFailsOnEveryTryEndsWithAnErrorEvent(t *testing.T) {
	dying := fakeserver.Behavior{ReplyTokens: 20, DropAfterTokens: 2}
	h := start(t, retrying, fake(dying), fake(dying), fake(dying))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if resp.StatusCode != http.StatusOK || got.text != fakeserver.Reply(6) {
		t.Errorf("got %s %q, want 200 and the six tokens the three tries produced, each once", resp.Status, got.text)
	}
	if got.done {
		t.Error("the failed reply ended with [DONE], so a client would take it as complete")
	}
	if got.failure == nil || got.failure.Type != openai.ErrUpstream {
		t.Errorf("stream failure is %+v, want an upstream_error event", got.failure)
	}
	for i := range 3 {
		if n := h.tries(i); n != 1 {
			t.Errorf("server %d was tried %d times, want 1", i+1, n)
		}
	}

	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
	h.wantMetric(t, `gateway_reply_resumes_total{source="laptop"} 2`)
	h.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 6`)
	eventually(t, "the failure is recorded as one dead letter", func() bool { return h.dead.count() == 1 })
	if got := h.dead.all[0].Request.Attempt; got != retrying.MaxAttempts {
		t.Errorf("the dead letter says %d tries, want %d", got, retrying.MaxAttempts)
	}
}

// Two servers die in turn and the third finishes. The reply is still one
// whole reply.
func TestReplyIsCarriedOnMoreThanOnce(t *testing.T) {
	dying := fakeserver.Behavior{ReplyTokens: 7, DropAfterTokens: 2}
	h := start(t, retrying, fake(dying), fake(dying), healthy(7))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(7) || !got.done || got.failure != nil || got.events != 10 || len(got.ids) != 1 {
		t.Errorf("got %q in %d events with IDs %v, done=%v failure=%+v, want one clean 7-token reply", got.text, got.events, got.ids, got.done, got.failure)
	}
	if asks := h.asks(2); len(asks) != 1 {
		t.Fatalf("the third server was asked %d times, want 1", len(asks))
	} else {
		wantCarriedOn(t, asks[0], fakeserver.Reply(4), "")
	}
	h.wantIdle(t)
	h.wantMetric(t, `gateway_reply_resumes_total{source="laptop"} 2`)
	h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
}

// With one server, the reply is carried on by the server that failed, if it
// is well again.
func TestReplyIsCarriedOnByTheOnlyServer(t *testing.T) {
	sick, well := fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), healthy(5)
	calls := 0
	h := start(t, retrying, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			sick.ServeHTTP(w, r)
			return
		}
		well.ServeHTTP(w, r)
	}))

	resp := h.chat(t, context.Background(), streamed)
	if got := readStream(t, resp.Body); got.text != fakeserver.Reply(5) || !got.done || got.failure != nil {
		t.Errorf("got %q done=%v failure=%+v, want the whole reply", got.text, got.done, got.failure)
	}
	h.wantIdle(t)
}

// The client's cap on the reply covers the whole reply, so the server that
// writes on may only add what is left of it.
func TestCarriedOnReplyKeepsToTheClientsCap(t *testing.T) {
	for _, name := range []string{"max_tokens", "max_completion_tokens"} {
		t.Run(name, func(t *testing.T) {
			body := `{"model":"fake-model","stream":true,"` + name + `":4,"messages":[{"role":"user","content":"hello"}]}`
			h := start(t, retrying, fake(fakeserver.Behavior{ReplyTokens: 10, DropAfterTokens: 2}), healthy(10))

			resp := h.chat(t, context.Background(), body)
			got := readStream(t, resp.Body)
			if got.text != fakeserver.Reply(4) || got.finish != "length" || !got.done {
				t.Errorf("got %q finish=%q done=%v, want 4 tokens in all, finished by the cap", got.text, got.finish, got.done)
			}
			asks := h.asks(1)
			if len(asks) != 1 || !strings.Contains(asks[0], `"`+name+`":2`) {
				t.Errorf("the second server was asked %v, want one request with %s lowered to the 2 tokens left", asks, name)
			}
		})
	}
}

// The server dies when the client's cap is used up and before it has said
// so. The next server is asked for one token, never for none: a server
// refuses a cap of zero, and the client would get an error for a reply it
// already holds.
func TestCarriedOnReplyWithItsCapUsedUpAsksForOneTokenNotNone(t *testing.T) {
	const body = `{"model":"fake-model","stream":true,"max_tokens":2,"messages":[{"role":"user","content":"hello"}]}`
	h := start(t, retrying, plays(cut, opening, token("tok0 "), token("tok1 ")), healthy(10))

	resp := h.chat(t, context.Background(), body)
	got := readStream(t, resp.Body)
	if !got.done || got.failure != nil || got.finish != "length" {
		t.Errorf("got finish=%q done=%v failure=%+v, want the reply finished by the cap", got.finish, got.done, got.failure)
	}
	if asks := h.asks(1); len(asks) != 1 || !strings.Contains(asks[0], `"max_tokens":1,`) {
		t.Errorf("the second server was asked %v, want one request with max_tokens 1", asks)
	}
}

// The token counts at the end of a reply come from the last server, which
// counts the text it was handed as prompt. The client must be told counts
// for the whole reply: every token of it under "completion", and the prompt
// without the text handed over.
func TestCarriedOnReplyReportsTokenCountsForTheWholeReply(t *testing.T) {
	const body = `{"model":"fake-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`
	h := start(t, retrying, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), healthy(5))

	resp := h.chat(t, context.Background(), body)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(5) || !got.done || got.usage == nil {
		t.Fatalf("got %q done=%v usage=%+v, want the whole reply with its token counts", got.text, got.done, got.usage)
	}
	asks := h.asks(1)
	if len(asks) != 1 {
		t.Fatalf("the second server was asked %d times, want 1", len(asks))
	}
	var ask openai.ChatRequest
	if err := json.Unmarshal([]byte(asks[0]), &ask); err != nil {
		t.Fatal(err)
	}
	// The fake counts its prompt the way the rough estimator does.
	prompt := tokens.Rough{}.PromptTokens(ask) - 2
	if u := got.usage; u.CompletionTokens != 5 || u.PromptTokens != prompt || u.TotalTokens != prompt+5 {
		t.Errorf("the client was told %+v, want 5 reply tokens, %d prompt tokens and their sum", *u, prompt)
	}
	h.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 5`)
}

// thought is one event of reasoning. Some servers send it under the older
// name, reasoning_content.
func thought(name, text string) string {
	return `{"choices":[{"index":0,"delta":{"` + name + `":"` + text + `"},"finish_reason":null}]}`
}

// The thoughts of a try that died thinking were sent to the client and are
// handed to no server: the next try thinks again. So they are part of what
// the reply cost, and no part of what the last server read. Here the first
// server dies after 2 thoughts, the second thinks 3 and dies after 2 words,
// and the third is handed those 3 thoughts and 2 words and adds one word.
// It counts the 5 tokens it was handed as prompt, as a real server does.
func TestTokenCountsLeaveOutThoughtsThatWereThrownAway(t *testing.T) {
	const body = `{"model":"fake-model","stream":true,"max_tokens":20,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`
	counts := func(prompt int) string {
		return `{"id":"r3","choices":[],"usage":{"prompt_tokens":` + strconv.Itoa(prompt) + `,"completion_tokens":1,"total_tokens":` + strconv.Itoa(prompt+1) + `}}`
	}
	diesThinking := plays(cut, opening, thought("reasoning", "a "), thought("reasoning", "b "))
	diesWriting := plays(cut, opening, thought("reasoning_content", "c "), thought("reasoning_content", "d "), thought("reasoning_content", "e "), token("one "), token("two "))
	for name, c := range map[string]struct {
		lastCounts           int // prompt tokens the last server reports
		prompt, reply, total int // what the client must be told
	}{
		"a prompt of 100 tokens": {lastCounts: 105, prompt: 100, reply: 8, total: 108},
		// A server that counts less than it was handed must not make
		// the client's prompt count negative.
		"a server that reports fewer tokens than it was handed": {lastCounts: 3, prompt: 0, reply: 8, total: 6},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, retrying, diesThinking, diesWriting, plays(finish, opening, token("three "), stopped, counts(c.lastCounts), openai.Done))

			resp := h.chat(t, context.Background(), body)
			got := readStream(t, resp.Body)
			if got.text != "one two three " || got.reasoning != "a b c d e " || !got.done || got.failure != nil {
				t.Fatalf("got reasoning %q text %q done=%v failure=%+v, want both tries' thoughts, the text once and [DONE]", got.reasoning, got.text, got.done, got.failure)
			}
			if u := got.usage; u == nil || u.PromptTokens != c.prompt || u.CompletionTokens != c.reply || u.TotalTokens != c.total {
				t.Errorf("the client was told %+v, want prompt %d, reply %d (2 thoughts thrown away, 3 thoughts, 3 words) and total %d", u, c.prompt, c.reply, c.total)
			}

			// The third server is handed the thoughts that led to the
			// text, read under either name, and what is left of the cap
			// after the 5 tokens handed over. The thoughts thrown away
			// do not use the cap up.
			asks := h.asks(2)
			if len(asks) != 1 {
				t.Fatalf("the third server was asked %d times, want 1", len(asks))
			}
			wantCarriedOn(t, asks[0], "one two ", "c d e ")
			if !strings.Contains(asks[0], `"max_tokens":15`) {
				t.Errorf("the third server was asked %s, want max_tokens lowered from 20 to 15", asks[0])
			}
			// The waiting line is told the same: the third try reads 5
			// tokens more than the first and may add 15.
			tries := h.line.tries()
			if len(tries) != 3 || tries[1].PromptTokens != tries[0].PromptTokens || tries[1].MaxOutputTokens != 20 ||
				tries[2].PromptTokens != tries[0].PromptTokens+5 || tries[2].MaxOutputTokens != 15 {
				t.Errorf("the waiting line was asked for %+v, want the second try like the first, and the third with 5 more prompt tokens and a cap of 15", tries)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_prompt_tokens_total{source="laptop"} `+strconv.Itoa(c.prompt))
			h.wantMetric(t, `gateway_output_tokens_total{source="laptop"} 8`)
		})
	}
}

// A model that thinks before it answers sends its thoughts first. If the
// server dies while only thoughts have reached the client, the next server
// gets the request unchanged and thinks again from the start: a half thought
// cannot be handed over. The client sees the thinking start over, and one
// answer.
func TestServerDyingWhileThinkingMakesTheNextThinkAgain(t *testing.T) {
	thinker := fakeserver.Behavior{ReasoningTokens: 3, ReplyTokens: 5}
	for how, sick := range midReply(thinker) {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, fake(sick), fake(thinker))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil {
				t.Errorf("got text %q done=%v failure=%+v, want one whole answer", got.text, got.done, got.failure)
			}
			if want := fakeserver.Reasoning(2) + fakeserver.Reasoning(3); got.reasoning != want {
				t.Errorf("got reasoning %q, want the two thoughts of the failed try and then all three again: %q", got.reasoning, want)
			}
			if len(got.ids) != 1 {
				t.Errorf("the reply's events carry the IDs %v, want one", got.ids)
			}
			if asks := h.asks(1); len(asks) != 1 || asks[0] != streamed {
				t.Errorf("the second server was asked %q, want the client's request unchanged", asks)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
			h.wantMetric(t, `gateway_reply_resumes_total{source="laptop"} 1`)
		})
	}
}

// Once the answer has begun, the thinking is over. The next server is given
// the thoughts and the text so far, and writes on from the text.
func TestServerDyingAfterThinkingAndSomeTextIsCarriedOn(t *testing.T) {
	thinker := fakeserver.Behavior{ReasoningTokens: 2, ReplyTokens: 5}
	sick := thinker
	sick.DropAfterTokens = 4 // two thoughts and two tokens of text
	h := start(t, retrying, fake(sick), fake(thinker))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(5) || got.reasoning != fakeserver.Reasoning(2) || !got.done || got.failure != nil {
		t.Errorf("got reasoning %q text %q done=%v failure=%+v, want the thoughts once and the whole answer", got.reasoning, got.text, got.done, got.failure)
	}
	if asks := h.asks(1); len(asks) != 1 {
		t.Fatalf("the second server was asked %d times, want 1", len(asks))
	} else {
		wantCarriedOn(t, asks[0], fakeserver.Reply(2), fakeserver.Reasoning(2))
	}
	h.wantIdle(t)
}

// A try that thinks again replaces the thoughts of the try before it. When
// the reply is later carried on, the server is handed the thoughts that led
// to the text, and not those of the try that died thinking.
func TestCarriedOnReplyHandsOverOnlyTheThoughtsThatLedToTheText(t *testing.T) {
	thinker := fakeserver.Behavior{ReasoningTokens: 3, ReplyTokens: 5}
	diesThinking, diesWriting := thinker, thinker
	diesThinking.DropAfterTokens = 2 // two thoughts
	diesWriting.DropAfterTokens = 5  // three thoughts and two tokens of text
	h := start(t, retrying, fake(diesThinking), fake(diesWriting), fake(thinker))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil {
		t.Errorf("got text %q done=%v failure=%+v, want one whole answer", got.text, got.done, got.failure)
	}
	if asks := h.asks(2); len(asks) != 1 {
		t.Fatalf("the third server was asked %d times, want 1", len(asks))
	} else {
		wantCarriedOn(t, asks[0], fakeserver.Reply(2), fakeserver.Reasoning(3))
	}
}

// The pieces of a tool call as a model server streams one.
const (
	callNamed  = `{"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`
	callFirst  = `{"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]},"finish_reason":null}]}`
	callSecond = `{"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]},"finish_reason":null}]}`
	callDone   = `{"id":"r1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`
	// How a reply of plain text finishes.
	stopped = `{"id":"r1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
)

// A client that holds half a tool call when the server dies cannot use it
// and cannot have it completed. So no piece of a call may reach the client
// until the server has sent all of it. Text before the call is not held.
func TestToolCallReachesTheClientOnlyWhenItIsWhole(t *testing.T) {
	rest := make(chan struct{})
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{opening, token("I will read it. "), callNamed, callFirst} {
			_ = openai.WriteEvent(w, []byte(e))
		}
		_ = http.NewResponseController(w).Flush()
		select {
		case <-rest:
		case <-r.Context().Done():
			return
		}
		for _, e := range []string{callSecond, callDone, openai.Done} {
			_ = openai.WriteEvent(w, []byte(e))
		}
	})
	h := start(t, knobs{MaxAttempts: 1}, server)

	resp := h.chat(t, context.Background(), streamed)
	events := openai.NewEventReader(resp.Body)
	var got stream
	for range 2 { // the opening and the text arrive while the call is unfinished
		data, err := events.Next()
		if err != nil {
			t.Fatalf("reading the reply: %v", err)
		}
		got.add(t, data)
	}
	if got.text != "I will read it. " || len(got.calls) != 0 {
		t.Fatalf("got text %q and calls %+v, want the text and nothing of the call", got.text, got.calls)
	}
	early := make(chan []byte, 1)
	go func() {
		data, _ := events.Next()
		early <- data
	}()
	select {
	case data := <-early:
		t.Fatalf("the client was sent %q while the tool call was half written", data)
	case <-time.After(200 * time.Millisecond):
	}

	close(rest)
	for data := <-early; data != nil; data, _ = events.Next() {
		got.add(t, data)
	}
	wantOneCall(t, got, "call_1", "read_file", `{"path":"a.go"}`)
	if got.events != 7 || !got.done { // opening, text, 3 pieces, finish, [DONE]
		t.Errorf("the client saw %d events done=%v, want all 7 and [DONE]", got.events, got.done)
	}
	h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
}

// The server dies with a tool call half written, after some text. The
// client has the text and nothing of the call, so the next server writes on
// from the text and the call arrives once, whole.
func TestServerDyingInTheMiddleOfAToolCallIsCarriedOnFromTheText(t *testing.T) {
	caller := fakeserver.Behavior{ReplyTokens: 2, ToolCallPieces: 4}
	for how, sick := range midReply(caller) {
		// Two tokens of text, then two of the call's four pieces.
		sick.DropAfterTokens, sick.ErrorAfterTokens, sick.StallAfterTokens = 2*sick.DropAfterTokens, 2*sick.ErrorAfterTokens, 2*sick.StallAfterTokens
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, fake(sick), fake(caller))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.text != fakeserver.Reply(2) || !got.done || got.failure != nil {
				t.Errorf("got text %q done=%v failure=%+v, want the text once and [DONE]", got.text, got.done, got.failure)
			}
			wantOneCall(t, got, fakeserver.ToolCallID, fakeserver.ToolCallName, fakeserver.ToolCallArguments)
			if got.events != 9 { // opening, 2 tokens, 4 pieces, finish, [DONE]
				t.Errorf("the client saw %d events, want the 9 of one clean reply", got.events)
			}
			if asks := h.asks(1); len(asks) != 1 {
				t.Fatalf("the second server was asked %d times, want 1", len(asks))
			} else {
				wantCarriedOn(t, asks[0], fakeserver.Reply(2), "")
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
		})
	}
}

// The server that carries the reply on dies inside the tool call as well.
// Its pieces of the call must be held like the first server's: the client
// has none of them when it dies, and gets the call once, whole, from the
// third server.
func TestServerThatCarriesOnAndDiesInsideTheToolCallShowsTheClientNoneOfIt(t *testing.T) {
	first := plays(cut, opening, token("I will read it. "), callNamed, callFirst)
	for how, second := range map[string]http.Handler{
		"is cut off":                        plays(cut, opening, callNamed, callFirst),
		"reports a failure and then [DONE]": plays(finish, opening, callNamed, callFirst, engineDied, openai.Done),
		"goes silent":                       plays(hang, opening, callNamed, callFirst),
	} {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, first, second, plays(finish, opening, callNamed, callFirst, callSecond, callDone, openai.Done))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.text != "I will read it. " || !got.done || got.failure != nil {
				t.Errorf("got text %q done=%v failure=%+v, want the text once and [DONE]", got.text, got.done, got.failure)
			}
			wantOneCall(t, got, "call_1", "read_file", `{"path":"a.go"}`)
			if got.events != 7 { // opening, text, 3 pieces, finish, [DONE]
				t.Errorf("the client saw %d events, want the 7 of one clean reply", got.events)
			}
			for i := 1; i <= 2; i++ {
				if asks := h.asks(i); len(asks) != 1 {
					t.Errorf("server %d was asked %d times, want 1", i+1, len(asks))
				} else {
					wantCarriedOn(t, asks[0], "I will read it. ", "")
				}
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
		})
	}
}

// The reply is a tool call and nothing else, and the server dies half way
// through it. The client has been sent nothing, so the request goes to the
// next server as it came and the client cannot tell.
func TestServerDyingInAToolCallWithNoTextBeforeItIsRetriedUnseen(t *testing.T) {
	caller := fakeserver.Behavior{ToolCallPieces: 4}
	for how, sick := range midReply(caller) {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, fake(sick), fake(caller))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			wantOneCall(t, got, fakeserver.ToolCallID, fakeserver.ToolCallName, fakeserver.ToolCallArguments)
			if got.events != 7 || !got.done || got.failure != nil { // opening, 4 pieces, finish, [DONE]
				t.Errorf("the client saw %d events done=%v failure=%+v, want the 7 of one clean reply", got.events, got.done, got.failure)
			}
			if asks := h.asks(1); len(asks) != 1 || asks[0] != streamed {
				t.Errorf("the second server was asked %q, want the client's request unchanged", asks)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_time_to_first_token_seconds_count{source="laptop"} 1`)
			if page, _ := h.get("/metrics"); strings.Contains(page, "gateway_reply_resumes_total{") {
				t.Error("a retry the client saw nothing of was counted as a reply carried on")
			}
		})
	}
}

// The reply's finish event has reached the client, and then the server
// fails before its closing [DONE]. The reply is whole. The gateway must
// close it and must not send it anywhere again.
func TestFailureAfterTheFinishEventStillEndsTheReplyCleanly(t *testing.T) {
	sick := map[string]http.Handler{
		"is cut off":                         plays(cut, opening, token("one "), stopped),
		"reports a failure and then [DONE]":  plays(finish, opening, token("one "), stopped, engineDied, openai.Done),
		"goes silent":                        plays(hang, opening, token("one "), stopped),
		"is cut off after a whole tool call": plays(cut, opening, callNamed, callFirst, callSecond, callDone),
	}
	for how, first := range sick {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, first, healthy(5))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if !got.done || got.failure != nil {
				t.Errorf("got done=%v failure=%+v, want the reply closed with [DONE] and no error", got.done, got.failure)
			}
			if strings.Contains(how, "tool call") {
				wantOneCall(t, got, "call_1", "read_file", `{"path":"a.go"}`)
			} else if got.text != "one " {
				t.Errorf("got text %q, want %q", got.text, "one ")
			}
			if n := h.tries(1); n != 0 {
				t.Errorf("the second server was tried %d times, want 0", n)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
			if n := h.dead.count(); n != 0 {
				t.Errorf("a whole reply left %d dead letters, want 0", n)
			}
		})
	}
}

// The client holds output the gateway cannot hand to another server: a kind
// it does not know, or a second alternative reply. Sending the request again
// would give the client that output twice. So the failure is the client's to
// see: an error event, no [DONE], and no other server is tried.
func TestReplyTheGatewayCannotCarryOnEndsWithAnErrorEvent(t *testing.T) {
	const secondChoice = `{"choices":[{"index":1,"delta":{"content":"other "},"finish_reason":null}]}`
	sick := map[string]http.Handler{
		"output of an unknown kind":   plays(cut, opening, unknownOutput),
		"unknown output after text":   plays(cut, opening, token("one "), unknownOutput),
		"a second alternative reply":  plays(cut, opening, token("one "), secondChoice),
		"unknown output, then silent": plays(hang, opening, unknownOutput),
	}
	for how, first := range sick {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, first, healthy(5))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.done {
				t.Error("the failed reply ended with [DONE], so a client would take it as complete")
			}
			if got.failure == nil || got.failure.Type != openai.ErrUpstream {
				t.Errorf("stream failure is %+v, want an upstream_error event", got.failure)
			}
			if n := h.tries(1); n != 0 {
				t.Errorf("the second server was tried %d times, want 0", n)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
			h.wantMetric(t, `gateway_server_failures_total{server="s1"} 1`)
			eventually(t, "the failure is recorded as a dead letter", func() bool { return h.dead.count() == 1 })
		})
	}
}

// The next server refuses to write on from a partial reply, as one that
// does not know continue_final_message would. Every server like it would
// refuse too, so the client is told the reply failed and no third server is
// tried. The refusal is not held against the server: it is working.
func TestServerThatWillNotCarryTheReplyOnEndsItWithAnErrorEvent(t *testing.T) {
	refusing := map[string]http.Handler{
		"answers 400": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			openai.WriteError(w, http.StatusBadRequest, "BadRequestError", "unknown field continue_final_message")
		}),
		"refuses inside the stream": plays(finish, opening, badRequest, openai.Done),
	}
	for how, second := range refusing {
		t.Run(how, func(t *testing.T) {
			h := start(t, retrying, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), second, healthy(5))

			resp := h.chat(t, context.Background(), streamed)
			got := readStream(t, resp.Body)
			if got.text != fakeserver.Reply(2) || got.done {
				t.Errorf("got text %q done=%v, want the two tokens of the first try and no [DONE]", got.text, got.done)
			}
			if got.failure == nil || got.failure.Type != openai.ErrUpstream || !strings.Contains(got.failure.Message, "would not carry the reply on") {
				t.Errorf("stream failure is %+v, want an upstream_error event that says the reply could not be carried on", got.failure)
			}
			if n := h.tries(2); n != 0 {
				t.Errorf("the third server was tried %d times, want 0", n)
			}
			h.wantIdle(t)
			h.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
			h.wantMetric(t, `gateway_server_failures_total{server="s1"} 1`)
			if page, _ := h.get("/metrics"); strings.Contains(page, `gateway_server_failures_total{server="s2"}`) {
				t.Error("the server that refused was counted as failing")
			}
			eventually(t, "the failure is recorded as a dead letter", func() bool { return h.dead.count() == 1 })
		})
	}
}

// Part of the reply is with the client and no model server is left to
// write the rest. The client was told 200 long ago, so the failure must
// travel as an error event.
func TestNoServerLeftToCarryTheReplyOnEndsItWithAnErrorEvent(t *testing.T) {
	alone := retrying
	alone.Admits = 1
	h := start(t, alone, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), healthy(5))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if resp.StatusCode != http.StatusOK || got.text != fakeserver.Reply(2) || got.done {
		t.Errorf("got %s %q done=%v, want 200, the first two tokens and no [DONE]", resp.Status, got.text, got.done)
	}
	if got.failure == nil || got.failure.Type != openai.ErrUpstream {
		t.Errorf("stream failure is %+v, want an upstream_error event", got.failure)
	}
	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="server_failed",source="laptop"} 1`)
	eventually(t, "the failure is recorded as a dead letter", func() bool { return h.dead.count() == 1 })
}

// Once a reply has begun, a server is expected to keep sending, so silence
// is caught by the short limit (stall_timeout) and not by the long one that
// allows for reading a long prompt.
func TestSilenceInMidReplyIsCaughtByTheShortLimit(t *testing.T) {
	k := knobs{MaxAttempts: 3, RetryBackoff: 10 * time.Millisecond, IdleTimeout: time.Minute, StallTimeout: 200 * time.Millisecond}
	h := start(t, k, fake(fakeserver.Behavior{ReplyTokens: 5, StallAfterTokens: 2}), healthy(5))

	began := time.Now()
	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	// The test's client gives up after 5 seconds, so the long limit
	// would fail here.
	if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil {
		t.Errorf("got %q done=%v failure=%+v after %s, want the whole reply", got.text, got.done, got.failure, time.Since(began))
	}
	h.wantIdle(t)
}

// The short limit starts with the reply. A server that takes longer than it
// to read the prompt is not silent, and must not be given up on.
func TestSlowPromptReadIsNotCutByTheShortLimit(t *testing.T) {
	k := knobs{MaxAttempts: 3, RetryBackoff: 10 * time.Millisecond, IdleTimeout: 4 * time.Second, StallTimeout: 100 * time.Millisecond}
	// The prompt is about 9 tokens, so reading it takes about half a second.
	slow := fakeserver.New(fakeserver.Config{Behavior: fakeserver.Behavior{ReplyTokens: 5, PromptTokensPerSecond: 18}})
	h := start(t, k, slow.Handler(), healthy(5))

	began := time.Now()
	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(5) || !got.done {
		t.Errorf("got %q done=%v, want the whole reply", got.text, got.done)
	}
	if took := time.Since(began); took < 3*k.StallTimeout {
		t.Fatalf("the reply took %s, so the prompt was not read slowly enough for this test to mean anything", took)
	}
	if n := h.tries(1); n != 0 || slow.Stats().Started != 1 {
		t.Errorf("the slow server was tried %d times and the second server %d times, want 1 and 0", slow.Stats().Started, n)
	}
}

// The client goes away while the gateway waits to carry its reply on. The
// request must end there: no further try, nothing held, and it is the
// client's doing, not a failed request.
func TestClientLeavingWhileAReplyWaitsToBeCarriedOnHoldsNothing(t *testing.T) {
	patient := retrying
	patient.RetryBackoff = time.Minute
	h := start(t, patient, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), healthy(5))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := h.chat(t, ctx, streamed)
	events := openai.NewEventReader(resp.Body)
	var got stream
	for range 3 { // the opening and the two tokens of the first try
		data, err := events.Next()
		if err != nil {
			t.Fatalf("reading the reply: %v", err)
		}
		got.add(t, data)
	}
	if got.text != fakeserver.Reply(2) {
		t.Fatalf("got %q, want the first two tokens", got.text)
	}
	h.wantMetric(t, `gateway_server_failures_total{server="s1"} 1`)

	cancel()

	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="canceled",source="laptop"} 1`)
	if n := h.tries(1); n != 0 {
		t.Errorf("the second server was tried %d times after the client left, want 0", n)
	}
	if n := h.dead.count(); n != 0 {
		t.Errorf("a client going away produced %d dead letters, want 0", n)
	}
}

// A server that answers the request to write on with a whole, unstreamed
// reply has not done what was asked. Its answer must not be written into
// the stream the client is reading. It counts as a failed try, and the next
// server carries the reply on.
func TestUnstreamedAnswerToARequestToWriteOnIsNotPassedToTheClient(t *testing.T) {
	whole := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r2","choices":[{"index":0,"message":{"role":"assistant","content":"something else"},"finish_reason":"stop"}]}`))
	})
	h := start(t, retrying, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), whole, healthy(5))

	resp := h.chat(t, context.Background(), streamed)
	got := readStream(t, resp.Body)
	if got.text != fakeserver.Reply(5) || !got.done || got.failure != nil || got.events != 8 {
		t.Errorf("got %d events, text %q done=%v failure=%+v, want the 8 events of one clean reply", got.events, got.text, got.done, got.failure)
	}
	h.wantIdle(t)
	h.wantMetric(t, `gateway_server_failures_total{server="s2"} 1`)
	h.wantMetric(t, `gateway_requests_total{outcome="completed",source="laptop"} 1`)
}

// The client goes away while another server is carrying its reply on. That
// is the client's doing, as it is on a first try: the request counts as
// canceled, and the server that was writing is not counted as failed.
func TestClientLeavingDuringACarriedOnReplyIsNotHeldAgainstTheServer(t *testing.T) {
	patient := retrying
	patient.IdleTimeout = time.Minute
	h := start(t, patient, fake(fakeserver.Behavior{ReplyTokens: 5, DropAfterTokens: 2}), plays(hang, opening, token("tok2 ")), healthy(5))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := h.chat(t, ctx, streamed)
	events := openai.NewEventReader(resp.Body)
	var got stream
	for range 4 { // the opening, two tokens of the first try and one of the second
		data, err := events.Next()
		if err != nil {
			t.Fatalf("reading the reply: %v", err)
		}
		got.add(t, data)
	}
	if got.text != fakeserver.Reply(3) {
		t.Fatalf("got %q, want three tokens, the third from the second server", got.text)
	}

	cancel()

	h.wantIdle(t)
	h.wantMetric(t, `gateway_requests_total{outcome="canceled",source="laptop"} 1`)
	if page, _ := h.get("/metrics"); strings.Contains(page, `gateway_server_failures_total{server="s2"}`) {
		t.Error("the server that was carrying the reply on was counted as failed when the client left")
	}
	if n := h.tries(2); n != 0 {
		t.Errorf("the third server was tried %d times after the client left, want 0", n)
	}
	if n := h.dead.count(); n != 0 {
		t.Errorf("a client going away produced %d dead letters, want 0", n)
	}
}

// fake is a fake model server that behaves as told.
func fake(b fakeserver.Behavior) http.Handler {
	return fakeserver.New(fakeserver.Config{Behavior: b}).Handler()
}

// wantCarriedOn checks that a request asks a model server to write on from
// the given text, the way vLLM takes it, and hands over the given reasoning.
func wantCarriedOn(t *testing.T, body, text, reasoning string) {
	t.Helper()
	var ask struct {
		Continue  bool             `json:"continue_final_message"`
		AddPrompt *bool            `json:"add_generation_prompt"`
		Messages  []openai.Message `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &ask); err != nil {
		t.Fatalf("the request %q is not JSON: %v", body, err)
	}
	if !ask.Continue || ask.AddPrompt == nil || *ask.AddPrompt {
		t.Errorf("the request is %s, want continue_final_message true and add_generation_prompt false", body)
	}
	if len(ask.Messages) != 2 || ask.Messages[0].Role != "user" || ask.Messages[0].Content != "hello" {
		t.Fatalf("the request's messages are %+v, want the client's message and then the reply so far", ask.Messages)
	}
	if last := ask.Messages[1]; last.Role != "assistant" || last.Content != text || last.Reasoning != reasoning {
		t.Errorf("the reply so far was handed over as %+v, want an assistant message with text %q and reasoning %q", last, text, reasoning)
	}
}

// wantOneCall checks that a reply holds exactly one tool call, whole: one
// ID, one name, and arguments that are the given JSON.
func wantOneCall(t *testing.T, got stream, id, name, arguments string) {
	t.Helper()
	if len(got.calls) != 1 {
		t.Fatalf("the reply holds %d tool calls, want 1: %+v", len(got.calls), got.calls)
	}
	call := got.calls[0]
	if len(call.ids) != 1 || call.ids[0] != id || len(call.names) != 1 || call.names[0] != name || call.arguments != arguments {
		t.Errorf("the tool call is %+v, want ID %q and name %q once each, and the arguments %s", call, id, name, arguments)
	}
	if got.finish != "tool_calls" {
		t.Errorf("the reply finished with %q, want tool_calls", got.finish)
	}
}
