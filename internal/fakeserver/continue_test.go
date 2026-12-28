package fakeserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/openai"
)

// writeOn is a request to carry on a reply whose first two tokens exist,
// asked the way vLLM takes it.
const writeOn = `{"model":"fake-model","stream":true,"continue_final_message":true,"add_generation_prompt":false,` +
	`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"tok0 tok1 "}]}`

// reply is a streamed reply put together from its events.
type reply struct {
	text, reasoning string
	arguments       string   // of the tool call, joined from its pieces
	order           []string // the kind of each piece of output, in the order sent
	finish          string
	done            bool
}

func read(t *testing.T, resp *http.Response) reply {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got %s, want 200", resp.Status)
	}
	var r reply
	for _, data := range events(t, resp) {
		if data == openai.Done {
			r.done = true
			continue
		}
		var chunk openai.Chunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("event %q is not a chunk: %v", data, err)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if reason := chunk.Choices[0].FinishReason; reason != nil {
			r.finish = *reason
		}
		delta := chunk.Choices[0].Delta
		var calls []struct {
			Function struct {
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		switch {
		case delta.Reasoning != "":
			r.reasoning += delta.Reasoning
			r.order = append(r.order, "reasoning")
		case delta.Content != "":
			r.text += delta.Content
			r.order = append(r.order, "text")
		case len(delta.ToolCalls) > 0:
			if err := json.Unmarshal(delta.ToolCalls, &calls); err != nil || len(calls) != 1 {
				t.Fatalf("tool call piece %s is not one call (%v)", delta.ToolCalls, err)
			}
			r.arguments += calls[0].Function.Arguments
			r.order = append(r.order, "call")
		}
	}
	return r
}

// The gateway moves a half-sent reply to another server by asking that
// server to write on from the part that exists. The server must then send
// only what comes after that part.
func TestServerAskedToWriteOnSendsOnlyTheRestOfTheReply(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReplyTokens: 5}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	got := read(t, post(t, ts.URL+"/v1/chat/completions", writeOn))
	if got.text != "tok2 tok3 tok4 " || got.finish != "stop" || !got.done {
		t.Errorf("streamed: got %q finish=%q done=%v, want the three tokens after the two given", got.text, got.finish, got.done)
	}

	var whole openai.Chunk
	unstreamed := strings.Replace(writeOn, `"stream":true,`, "", 1)
	if err := json.NewDecoder(post(t, ts.URL+"/v1/chat/completions", unstreamed).Body).Decode(&whole); err != nil {
		t.Fatal(err)
	}
	if text := whole.Choices[0].Message.Content; text != "tok2 tok3 tok4 " || whole.Usage.CompletionTokens != 3 {
		t.Errorf("unstreamed: got %q and usage %+v, want the three tokens after the two given", text, whole.Usage)
	}
	if s := fake.Stats(); s.Continued != 2 || s.Started != 2 {
		t.Errorf("stats %+v, want two requests, both counted as asked to write on", s)
	}
}

// vLLM refuses a request to write on unless add_generation_prompt is sent
// as false and the last message is the assistant's. The fake must refuse the
// same requests, or a gateway that asks wrongly would pass every test here
// and fail on a real server.
func TestRequestToWriteOnIsRefusedWhereVLLMRefusesIt(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReplyTokens: 5}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	refused := map[string]string{
		"add_generation_prompt left out":    strings.Replace(writeOn, `"add_generation_prompt":false,`, "", 1),
		"add_generation_prompt true":        strings.Replace(writeOn, `"add_generation_prompt":false`, `"add_generation_prompt":true`, 1),
		"the last message is the user's":    strings.Replace(writeOn, `,{"role":"assistant","content":"tok0 tok1 "}`, "", 1),
		"there is no message to write from": strings.Replace(writeOn, `[{"role":"user","content":"hi"},{"role":"assistant","content":"tok0 tok1 "}]`, `[]`, 1),
	}
	for why, body := range refused {
		t.Run(why, func(t *testing.T) {
			resp := post(t, ts.URL+"/v1/chat/completions", body)
			var failure openai.ErrorBody
			_ = json.NewDecoder(resp.Body).Decode(&failure)
			if resp.StatusCode != http.StatusBadRequest || failure.Error.Type != "BadRequestError" {
				t.Errorf("got %s %+v, want 400 BadRequestError", resp.Status, failure.Error)
			}
		})
	}
	if s := fake.Stats(); s.Started != 0 {
		t.Errorf("the refused requests were started %d times, want 0", s.Started)
	}
}

// A real model writes on from whatever text it is handed. The fake's reply
// is fixed, so it refuses text that is not an exact start of it. That makes
// every test that carries a reply on a check of the text handed over: a
// gateway that drops the last space, or hands over something the client
// does not hold, gets a refusal and not a reply that happens to look right.
func TestServerRefusesToWriteOnFromTextThatIsNotAStartOfItsReply(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReplyTokens: 5}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	for why, text := range map[string]string{
		"the last space is missing": "tok0 tok1",
		"a word is different":       "tok0 tik1 ",
		"a space too many":          "tok0  tok1 ",
	} {
		t.Run(why, func(t *testing.T) {
			resp := post(t, ts.URL+"/v1/chat/completions", strings.Replace(writeOn, `"content":"tok0 tok1 "`, `"content":"`+text+`"`, 1))
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("handed %q the server answered %s, want 400", text, resp.Status)
			}
		})
	}
	if s := fake.Stats(); s.Started != 0 {
		t.Errorf("the refused requests were started %d times, want 0", s.Started)
	}
}

// A thinking model's thoughts arrive before its answer, in their own field.
// A server asked to write on from the answer does not think again.
func TestReasoningComesBeforeTheTextAndNotAgainWhenWritingOn(t *testing.T) {
	ts := httptest.NewServer(New(Config{Behavior: Behavior{ReasoningTokens: 3, ReplyTokens: 2}}).Handler())
	defer ts.Close()

	got := read(t, post(t, ts.URL+"/v1/chat/completions", streamBody))
	if got.reasoning != Reasoning(3) || got.text != Reply(2) || strings.Join(got.order, " ") != "reasoning reasoning reasoning text text" {
		t.Errorf("got reasoning %q, text %q in the order %v, want three thoughts and then two tokens", got.reasoning, got.text, got.order)
	}

	var whole openai.Chunk
	if err := json.NewDecoder(post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`).Body).Decode(&whole); err != nil {
		t.Fatal(err)
	}
	if m := whole.Choices[0].Message; m.Reasoning != Reasoning(3) || m.Content != Reply(2) || whole.Usage.CompletionTokens != 5 {
		t.Errorf("unstreamed: got %+v and usage %+v, want the thoughts and the text, 5 tokens in all", m, whole.Usage)
	}

	on := strings.Replace(writeOn, `"tok0 tok1 "`, `"tok0 "`, 1)
	if got := read(t, post(t, ts.URL+"/v1/chat/completions", on)); got.reasoning != "" || got.text != "tok1 " {
		t.Errorf("asked to write on: got reasoning %q and text %q, want no reasoning and the one token left", got.reasoning, got.text)
	}
}

// A tool call is streamed as vLLM streams one: the call's ID and name
// first, then its arguments in fragments. The fragments are JSON only when
// all of them are joined, which is why half a call is of no use to a client.
func TestToolCallIsStreamedInPiecesThatAreOnlyUsableTogether(t *testing.T) {
	ts := httptest.NewServer(New(Config{Behavior: Behavior{ReplyTokens: 2, ToolCallPieces: 4}}).Handler())
	defer ts.Close()

	resp := post(t, ts.URL+"/v1/chat/completions", streamBody)
	all := events(t, resp)
	if len(all) != 10 { // opening, 2 tokens, 4 pieces, finish, usage, [DONE]
		t.Fatalf("got %d events %q, want 10", len(all), all)
	}
	type call struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	var joined string
	for i, data := range all[3:7] {
		var chunk openai.Chunk
		var calls []call
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(chunk.Choices[0].Delta.ToolCalls, &calls); err != nil || len(calls) != 1 {
			t.Fatalf("piece %d is %q, want one tool call piece", i, data)
		}
		c := calls[0]
		if named := c.ID == ToolCallID && c.Type == "function" && c.Function.Name == ToolCallName; named != (i == 0) {
			t.Errorf("piece %d is %+v, want the ID and name in the first piece only", i, c)
		}
		joined += c.Function.Arguments
		if i < 3 && json.Valid([]byte(joined)) {
			t.Errorf("the arguments are already valid JSON after piece %d: %q", i, joined)
		}
	}
	if joined != ToolCallArguments || !json.Valid([]byte(joined)) {
		t.Errorf("the joined arguments are %q, want %s", joined, ToolCallArguments)
	}
	var last openai.Chunk
	if err := json.Unmarshal([]byte(all[7]), &last); err != nil || last.Choices[0].FinishReason == nil || *last.Choices[0].FinishReason != "tool_calls" {
		t.Errorf("the finish event is %q, want finish_reason tool_calls", all[7])
	}

	var whole openai.Chunk
	if err := json.NewDecoder(post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[{"role":"user","content":"hi"}]}`).Body).Decode(&whole); err != nil {
		t.Fatal(err)
	}
	var calls []call
	if err := json.Unmarshal(whole.Choices[0].Message.ToolCalls, &calls); err != nil || len(calls) != 1 || calls[0].Function.Arguments != ToolCallArguments || calls[0].ID != ToolCallID {
		t.Errorf("unstreamed: the tool call is %s, want the whole call", whole.Choices[0].Message.ToolCalls)
	}
}

// A model often calls a tool without a word of text first.
func TestReplyCanBeAToolCallAndNothingElse(t *testing.T) {
	fake := New(Config{})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	fake.SetBehavior(Behavior{ToolCallPieces: 1})

	got := read(t, post(t, ts.URL+"/v1/chat/completions", streamBody))
	if got.text != "" || got.arguments != ToolCallArguments || len(got.order) != 1 || got.finish != "tool_calls" {
		t.Errorf("got text %q, arguments %q in %d pieces, finish %q; want no text and the whole call in one piece", got.text, got.arguments, len(got.order), got.finish)
	}
}

// The client's cap is on everything the model generates, thoughts and tool
// calls included, and on a reply that is being written on it covers only
// what this server adds.
func TestClientsCapCountsEveryKindOfOutput(t *testing.T) {
	ts := httptest.NewServer(New(Config{Behavior: Behavior{ReasoningTokens: 2, ReplyTokens: 5, ToolCallPieces: 2}}).Handler())
	defer ts.Close()

	capped := strings.Replace(streamBody, `"stream":true,`, `"stream":true,"max_tokens":4,`, 1)
	if got := read(t, post(t, ts.URL+"/v1/chat/completions", capped)); got.reasoning != Reasoning(2) || got.text != Reply(2) || got.finish != "length" {
		t.Errorf("got reasoning %q text %q finish %q, want two thoughts, two tokens and a reply cut by length", got.reasoning, got.text, got.finish)
	}

	on := strings.Replace(writeOn, `"stream":true,`, `"stream":true,"max_tokens":2,`, 1)
	if got := read(t, post(t, ts.URL+"/v1/chat/completions", on)); got.text != "tok2 tok3 " || got.finish != "length" {
		t.Errorf("asked to write on with a cap of 2: got %q finish %q, want the next two tokens, cut by length", got.text, got.finish)
	}
}

// drop_after_tokens and its like count what this request itself sends. A
// server asked to write on that fails "after 2 tokens" has added two.
func TestFailurePointCountsWhatThisRequestItselfSent(t *testing.T) {
	fake := New(Config{Behavior: Behavior{ReasoningTokens: 1, ReplyTokens: 9, ErrorAfterTokens: 2}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	fresh := events(t, post(t, ts.URL+"/v1/chat/completions", streamBody))
	if len(fresh) != 5 || !strings.Contains(fresh[1], "think0") || !strings.Contains(fresh[2], "tok0") { // opening, a thought, a token, the error, [DONE]
		t.Errorf("a fresh reply was %q, want it to fail after one thought and one token", fresh)
	}
	on := events(t, post(t, ts.URL+"/v1/chat/completions", writeOn))
	if len(on) != 5 || !strings.Contains(on[1], "tok2") || !strings.Contains(on[2], "tok3") {
		t.Errorf("a reply written on was %q, want it to fail after adding tok2 and tok3", on)
	}
}

// A drain is started and called off over HTTP. The server itself keeps
// answering: it is the gateway that stops sending to it.
func TestDrainIsStartedAndCalledOffOverHTTP(t *testing.T) {
	fake := New(Config{})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	put := func(body string) int {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/fake/drain", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if fake.Draining() {
		t.Fatal("a new server is draining")
	}
	if got := put(`{"draining":true}`); got != http.StatusNoContent || !fake.Draining() {
		t.Fatalf("PUT /fake/drain true answered %d and draining is %v, want 204 and true", got, fake.Draining())
	}
	if chat := post(t, ts.URL+"/v1/chat/completions", chatBody); chat.StatusCode != http.StatusOK {
		t.Errorf("a draining server answered a request with %s, want 200", chat.Status)
	}
	if got := put(`{"drain":true}`); got != http.StatusBadRequest || !fake.Draining() {
		t.Errorf("a misspelt body answered %d and draining is %v, want 400 and no change", got, fake.Draining())
	}
	if got := put(`{"draining":false}`); got != http.StatusNoContent || fake.Draining() {
		t.Errorf("PUT /fake/drain false answered %d and draining is %v, want 204 and false", got, fake.Draining())
	}
}
