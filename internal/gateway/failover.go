package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/openai"
)

// This file is failover: what the gateway does so that a model server
// failing in the middle of a reply is not the client's problem.
//
// A client such as OpenCode treats a reply that is cut off as a final
// failure, and an unattended agent then stops until a person types
// "continue". So the gateway finishes the reply on another server and the
// client sees one whole reply, a little late.
//
// How it does that depends on how far the reply had got (stage):
//
//   - Nothing has reached the client. The request is simply sent again.
//
//   - Only reasoning has reached the client. The request is sent again
//     unchanged, and the model thinks again from the start. The client sees
//     the thinking twice and one answer. A half-finished thought cannot be
//     handed to another server to finish: the only way to pass reasoning
//     back makes the model treat it as complete.
//
//   - Reply text has reached the client. The next server gets the request
//     with that text attached as the start of the answer, and is asked to
//     write on from there (continue_final_message, which is vLLM's). It
//     sends only what is new, and the gateway joins it on.
//
//   - A tool call is never sent in part. From the first piece of one, the
//     gateway holds the events back until the reply's finish event, and
//     then sends them together. If the server dies in between, the client
//     has seen none of the call, and the next server writes it again. A
//     half tool call cannot be continued, and an agent that ran one would
//     run a command with half its arguments.
//
//   - The finish event has reached the client. The reply is whole, so the
//     gateway closes the stream itself.
//
// Events of a later try are changed in two small ways before they go out,
// so that the client cannot tell the reply came from two servers: they
// carry the first server's reply ID, and the token counts at the end
// describe the whole reply.
//
// Proven against the fake model servers only. Whether a real model writes
// on cleanly from a partial reply, with its reasoning and tool-call
// formats, is checked in phase 2 (docs/open-questions.md, question 15).

// stage is how far the reply to the client has got. It only moves forward.
type stage int

const (
	// unsent: the client has been sent nothing, not even the 200.
	unsent stage = iota
	// thinking: the client has reasoning and no reply text.
	thinking
	// writing: the client has reply text, which another server can be
	// asked to write on from.
	writing
	// opaque: the client has something the gateway cannot carry on from,
	// such as a kind of output it does not know or a second choice. A
	// failure from here on is the client's to see.
	opaque
	// finished: the client has the reply's finish event.
	finished
)

// delivered is what the client has been sent of one reply so far, by every
// try of the request together.
type delivered struct {
	stage stage
	// id is the "id" of the first try's events, as raw JSON. Later tries'
	// events are given the same one.
	id json.RawMessage
	// text and reasoning are the reply so far. reasoning holds only the
	// latest try's, because a try that starts over thinks afresh.
	text, reasoning strings.Builder
	// tokens estimates how many tokens of output the client has been
	// sent: one for each event with output.
	tokens int
	// words and thoughts are how many of those were reply text, and
	// reasoning of the latest try. They are what a server that is asked to
	// write on is handed. The thoughts of a try that died thinking were
	// sent to the client too, and are handed to nobody.
	words, thoughts int
}

// handed estimates how many tokens of the reply so far a server that is
// asked to write on is given as the start of its answer.
func (d *delivered) handed() int { return d.words + d.thoughts }

// event is what the gateway needs to know about one event of a reply.
type event struct {
	readable bool            // it is a JSON object
	id       json.RawMessage // the reply's ID
	text     string          // reply text in it
	thought  string          // reasoning in it
	toolCall bool            // it carries part of a tool call
	// other is true if it carries output the gateway cannot carry on
	// from: a field it does not know, or a choice besides the first.
	other  bool
	finish bool // it says how the reply finished
	usage  *openai.Usage
	err    *openai.Error
}

// output reports whether the event carries anything the model generated.
func (e event) output() bool {
	return e.text != "" || e.thought != "" || e.toolCall || e.other
}

// read takes one event apart. The gateway does not need to know a field's
// name to pass it on: anything in a delta besides the role and empty
// values counts as output, so a kind of output it has never heard of
// reaches the client at once like text.
func read(data []byte) event {
	var raw struct {
		ID      json.RawMessage `json:"id"`
		Choices []struct {
			Index        int                        `json:"index"`
			Delta        map[string]json.RawMessage `json:"delta"`
			FinishReason *string                    `json:"finish_reason"`
		} `json:"choices"`
		Usage *openai.Usage `json:"usage"`
		Error *openai.Error `json:"error"`
	}
	e := event{readable: json.Unmarshal(data, &raw) == nil}
	e.id, e.usage, e.err = raw.ID, raw.Usage, raw.Error
	for _, choice := range raw.Choices {
		e.finish = e.finish || choice.FinishReason != nil
		for field, value := range choice.Delta {
			switch v := string(value); v {
			case `""`, "null", "[]", "{}":
				continue
			}
			var s string
			isText := json.Unmarshal(value, &s) == nil
			switch {
			case field == "role":
			case choice.Index != 0:
				e.other = true
			case field == "content" && isText:
				e.text += s
			case field == "reasoning" && isText:
				e.thought = s
			case field == "reasoning_content" && isText:
				// The older name for reasoning. Some servers send
				// both names with the same text.
				if e.thought == "" {
					e.thought = s
				}
			case field == "tool_calls":
				e.toolCall = true
			default:
				e.other = true
			}
		}
	}
	return e
}

// stream copies a streamed reply to the client one event at a time. It
// writes the outcome to res, notes in out what the client was sent, and
// reports why the server failed, if it did.
//
// began is called when the server sends the first output of this try.
func (g *gateway) stream(w http.ResponseWriter, next func() ([]byte, error), broke func(string, error) string, began func(), lease admission.Lease, res *admission.Result, source core.SourceName, start time.Time, out *delivered) (cause string) {
	flusher := http.NewResponseController(w)
	// later is true when the client already has part of the reply from an
	// earlier try. before is how many tokens of it, and carried is how
	// many this try was sent as the start of its answer. The two differ
	// when a try died thinking: the client was sent its thoughts, and no
	// server is handed them.
	later, before, carried := out.stage != unsent, out.tokens, 0
	if out.stage == writing {
		carried = out.handed()
	}
	if out.stage == thinking {
		// This try thinks again from the start.
		out.reasoning.Reset()
		out.thoughts = 0
	}
	// Until the server reports its own counts, res holds estimates of the
	// whole reply as the client sees it.
	res.PromptTokens -= carried
	res.OutputTokens = before
	made := 0 // output tokens of this try

	// write sends one event to the client. The first call of the request
	// also sends the headers, and from then on the reply cannot be taken
	// back.
	wrote := later
	write := func(data []byte) error {
		if !wrote {
			wrote = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
		}
		if later {
			data = out.joined(data, before, carried)
		}
		if err := openai.WriteEvent(w, data); err != nil {
			return err
		}
		_ = flusher.Flush()
		return nil
	}
	// ended is called with the reason a try failed. If the client already
	// has the reply's finish event, the reply is whole and only the
	// closing [DONE] is missing, so the gateway sends that itself.
	ended := func(cause string) string {
		if cause == "" || out.stage != finished {
			return cause
		}
		res.Outcome = admission.Completed
		if write([]byte(openai.Done)) != nil {
			res.Outcome = admission.Canceled
		}
		return ""
	}

	// Two kinds of event are held back and not sent as they arrive.
	//
	// A reply opens with events that carry nothing yet, such as the one
	// that only names the role. They wait for the first event that
	// carries something. A server that fails before then has shown the
	// client nothing, so the request can be tried again unseen. On a
	// later try they are dropped: the client has had its opening.
	//
	// From the first piece of a tool call, every event waits for the
	// reply's finish event, so that the client never holds half a call.
	var held [][]byte
	begun, calling, refused := false, false, false
	output := false // something the model generated is among the events about to go out
	for {
		data, err := next()
		if err != nil {
			return ended(broke("its reply was cut off: ", err))
		}
		done := string(data) == openai.Done
		e := read(data)
		if e.err != nil {
			// vLLM reports a failure in mid-reply as an error event,
			// and then still closes the stream with [DONE]. The
			// event's code is an HTTP status. In the 400s the server
			// is refusing the request, which is passed on like any
			// other event. Anything else is the server failing, and
			// the client must not be handed that [DONE].
			code, _ := e.err.Code.(float64)
			switch {
			case code < 400 || code >= 500:
				return ended("it reported: " + e.err.Message)
			case later:
				// What is refused is the gateway's own request to
				// carry the reply on.
				res.Outcome = admission.Rejected
				return ended("it would not carry the reply on: it reported: " + e.err.Message)
			}
			refused = true
		}
		if u := e.usage; u != nil {
			// The server's own counts. A try that was asked to write
			// on counts the text it was given as prompt. For the
			// client that text is part of the reply.
			made = u.CompletionTokens
			res.PromptTokens, res.CachedTokens, res.OutputTokens = max(0, u.PromptTokens-carried), u.Cached(), before+u.CompletionTokens
		}
		if e.output() {
			if u := e.usage; u == nil {
				// Without the server's own count, one event with
				// output counts as one token.
				made++
				res.OutputTokens = before + made
			}
			if !begun {
				begun = true
				began()
			}
			lease.Grow(made)
		}

		calling = calling || e.toolCall
		output = output || e.output()
		opening := !begun && !e.finish && !done && e.readable && e.err == nil
		switch {
		case opening && later:
			continue
		case opening, calling && !e.finish && !done:
			held = append(held, data)
			continue
		}
		for _, d := range append(held, data) {
			if write(d) != nil {
				res.Outcome = admission.Canceled
				return ""
			}
		}
		held, calling = nil, false
		if done {
			res.Outcome = admission.Completed
			if refused {
				res.Outcome = admission.Rejected
			}
			return ""
		}
		if output && before == 0 && out.tokens == 0 && out.stage != finished {
			g.Metrics.FirstToken.WithLabelValues(string(source)).Observe(time.Since(start).Seconds())
		}
		output = false
		out.sent(e)
	}
}

// sent notes that an event has gone to the client.
func (d *delivered) sent(e event) {
	if d.id == nil {
		d.id = e.id
	}
	d.text.WriteString(e.text)
	d.reasoning.WriteString(e.thought)
	if e.output() {
		d.tokens++
	}
	switch {
	case e.text != "":
		d.words++
	case e.thought != "":
		d.thoughts++
	}
	switch {
	case e.finish:
		d.stage = finished
	case d.stage == finished, d.stage == opaque:
	case e.other, !e.readable, e.err != nil:
		d.stage = opaque
	case e.text != "":
		d.stage = writing
	case d.stage == unsent && e.thought != "":
		d.stage = thinking
	case d.stage == unsent:
		// Something went out that is neither text nor reasoning, and
		// the gateway cannot say what the client makes of it.
		d.stage = opaque
	}
}

// joined makes an event of a later try read as part of the reply the
// client already has. It gives the event the first try's reply ID, and it
// makes the server's token counts describe the whole reply: before is how
// many tokens the client already had, which are added to the reply's count,
// and carried is how many the server was sent as the start of its answer,
// which it counted as prompt. A count never goes below zero, whatever the
// server reports.
func (d *delivered) joined(data []byte, before, carried int) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return data
	}
	changed := false
	if d.id != nil && fields["id"] != nil {
		fields["id"], changed = d.id, true
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(fields["usage"], &usage) == nil && usage != nil {
		add := func(name string, n int) {
			var count int
			if json.Unmarshal(usage[name], &count) == nil {
				usage[name] = json.RawMessage(strconv.Itoa(max(0, count+n)))
			}
		}
		add("prompt_tokens", -carried)
		add("completion_tokens", before)
		add("total_tokens", before-carried)
		fields["usage"], changed = object(usage), true
	}
	if !changed {
		return data
	}
	return object(fields)
}

// carryOn is the request that asks a model server to write on from the
// part of the reply the client already has.
//
// It is the client's own request, edited as little as possible, so that
// every field the gateway does not know still reaches the server. Three
// things change. The reply so far is added to the messages as an assistant
// message. continue_final_message and add_generation_prompt tell vLLM to
// write on from that message and not to start a new one. And the client's
// cap on the reply, if it set one, is lowered by what is handed over. The
// thoughts of a try that died thinking do not count against the cap: the
// client then gets the reply one healthy server would have written.
func carryOn(body []byte, out *delivered) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	messages := bytes.TrimSpace(fields["messages"])
	if len(messages) < 2 || messages[0] != '[' || messages[len(messages)-1] != ']' {
		return nil, errors.New("the request's messages are not a list")
	}
	// The earlier messages are kept byte for byte, so that a server
	// that has read them before recognises them.
	earlier := bytes.TrimSpace(messages[:len(messages)-1])
	partial, _ := json.Marshal(openai.Message{Role: "assistant", Content: out.text.String(), Reasoning: out.reasoning.String()})
	var joined bytes.Buffer
	joined.Write(earlier)
	if len(earlier) > 1 {
		joined.WriteByte(',')
	}
	joined.Write(partial)
	joined.WriteByte(']')
	fields["messages"] = joined.Bytes()
	fields["continue_final_message"] = json.RawMessage("true")
	fields["add_generation_prompt"] = json.RawMessage("false")
	for _, name := range []string{"max_tokens", "max_completion_tokens"} {
		var limit int
		if json.Unmarshal(fields[name], &limit) == nil && limit > 0 {
			fields[name] = json.RawMessage(strconv.Itoa(max(1, limit-out.handed())))
		}
	}
	return object(fields), nil
}

// object writes a JSON object from its fields, each value exactly as
// given. json.Marshal would rewrite the values, for example escaping "<"
// in the client's messages.
func object(fields map[string]json.RawMessage) []byte {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(name)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(fields[name])
	}
	buf.WriteByte('}')
	return buf.Bytes()
}
