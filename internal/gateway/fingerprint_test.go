package gateway

import (
	"encoding/json"
	"testing"

	"github.com/alanyangrice/agentgate/internal/openai"
)

// The fingerprint is what routing knows about a prompt. These are the four
// things it relies on.
func TestFingerprint(t *testing.T) {
	const (
		system = `{"role":"system","content":"You are a coding agent. Follow the rules."}`
		askA   = `{"role":"user","content":"Fix the login page"}`
		askB   = `{"role":"user","content":"Write the release notes"}`
		reply  = `{"role":"assistant","content":"Done."}`
		more   = `{"role":"user","content":"Now add a test"}`
		tools1 = `[{"type":"function","function":{"name":"read_file"}}]`
		tools2 = `[{"type":"function","function":{"name":"run_tests"}}]`
	)
	request := func(tools string, messages ...string) openai.ChatRequest {
		list := "["
		for i, m := range messages {
			if i > 0 {
				list += ","
			}
			list += m
		}
		req := openai.ChatRequest{Messages: json.RawMessage(list + "]")}
		if tools != "" {
			req.Tools = json.RawMessage(tools)
		}
		return req
	}

	firstTurn, conversation := fingerprint(request(tools1, system, askA))
	if len(firstTurn) != 2 || firstTurn[0].Tokens <= 0 || firstTurn[1].Tokens <= firstTurn[0].Tokens {
		t.Fatalf("a prompt of two messages got %+v, want two entries of growing length", firstTurn)
	}

	t.Run("the next turn starts with the same entries and keeps its conversation", func(t *testing.T) {
		next, same := fingerprint(request(tools1, system, askA, reply, more))
		if len(next) != 4 || next[0] != firstTurn[0] || next[1] != firstTurn[1] {
			t.Errorf("the next turn got %+v, want it to start with %+v", next, firstTurn)
		}
		if same != conversation {
			t.Errorf("the next turn is conversation %d, the first was %d", same, conversation)
		}
	})

	t.Run("two agents share their instructions and nothing else", func(t *testing.T) {
		other, otherConversation := fingerprint(request(tools1, system, askB))
		if other[0] != firstTurn[0] {
			t.Errorf("the same instructions got %+v and %+v", other[0], firstTurn[0])
		}
		if other[1].Hash == firstTurn[1].Hash || otherConversation == conversation {
			t.Error("two agents with different first questions were taken for one conversation")
		}
		if conversation != firstTurn[1].Hash {
			t.Error("the conversation is not named at its first user message")
		}
	})

	t.Run("a different tool list shares nothing", func(t *testing.T) {
		// The model's prompt puts the tools first, so a server cannot
		// reuse anything it read under another tool list.
		other, otherConversation := fingerprint(request(tools2, system, askA))
		if other[0].Hash == firstTurn[0].Hash || otherConversation == conversation {
			t.Error("requests with different tools were taken to share the start of their prompt")
		}
	})

	t.Run("messages that are not a list are unknown", func(t *testing.T) {
		prefixes, c := fingerprint(openai.ChatRequest{Messages: json.RawMessage(`"hello"`)})
		if prefixes != nil || c != 0 {
			t.Errorf("got %+v and conversation %d, want nothing", prefixes, c)
		}
	})
}
