package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/openai"
)

// These tests are about which model server a request is sent to. The rule
// itself is tested on the waiting line (package admissiontest). Here the
// whole path is real: the gateway reads real requests, and the fake model
// servers keep a real cache and report what they found in it.

// instructions stands for the long opening every agent sends alike.
var instructions = strings.Repeat("You are a coding agent. Follow the rules of this repository. ", 40)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// conversation is the body of one turn of an agent's conversation: the
// shared instructions, the agent's own task, and then a reply and a tool
// result for every turn before this one, as a client sends them.
func conversation(agent string, turn int, stream bool) string {
	messages := []message{{"system", instructions}, {"user", "Task for " + agent + ": fix the failing test."}}
	for i := 1; i < turn; i++ {
		messages = append(messages,
			message{"assistant", fmt.Sprintf("Step %d: I will run the tests. ", i) + strings.Repeat("Looking at the code. ", 20)},
			message{"user", fmt.Sprintf("Tool result %d. ", i) + strings.Repeat("ok ", 100)})
	}
	body, _ := json.Marshal(map[string]any{
		"model": model, "stream": stream, "max_tokens": 3, "messages": messages,
		"stream_options": map[string]any{"include_usage": true},
	})
	if !stream {
		body, _ = json.Marshal(map[string]any{"model": model, "max_tokens": 3, "messages": messages})
	}
	return string(body)
}

// send runs one turn to its end and returns the model server's own count of
// the prompt, which says how much of it the server found in its cache.
func (c *cluster) send(t *testing.T, body string) *openai.Usage {
	t.Helper()
	resp := c.chat(t, context.Background(), laptopKey, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the gateway answered %s", resp.Status)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		got := readStream(t, resp.Body)
		if !got.done || got.usage == nil {
			t.Fatalf("the reply ended with done=%v usage=%+v, want it whole and counted", got.done, got.usage)
		}
		return got.usage
	}
	var whole openai.Chunk
	if err := json.NewDecoder(resp.Body).Decode(&whole); err != nil || whole.Usage == nil {
		t.Fatalf("the unstreamed reply has no usage: %v", err)
	}
	return whole.Usage
}

// The agents all start on the only server there is. Then a second, empty
// server joins. Nothing but the cache says the agents should stay where
// they are: the old server is the busier one, and a hash of the
// conversation would send about half of them to the new one.
func TestNextTurnGoesToTheServerThatHoldsTheConversation(t *testing.T) {
	c := startCluster(t, setup{
		servers:  1,
		slots:    4,
		behavior: fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 200, PromptTokensPerSecond: 20_000},
		policy:   admission.Policy{ReplyReserveTokens: 100, Headroom: 0.1, PromptTokensPerSecond: 20_000},
	})
	const agents = 8
	var firstTurn [agents]int // each agent's first prompt, in tokens
	for i := range agents {
		// Streamed and unstreamed replies take different paths through
		// the gateway, and both must leave the conversation on record.
		firstTurn[i] = c.send(t, conversation(fmt.Sprintf("agent %d", i), 1, i%2 == 0)).PromptTokens
	}
	// One long reply keeps a slot of the first server taken throughout.
	busyCtx, endBusy := context.WithCancel(context.Background())
	defer endBusy()
	busy := c.chat(t, busyCtx, laptopKey, strings.Replace(conversation("busy agent", 1, true), `"max_tokens":3,`, "", 1))
	defer busy.Body.Close()
	eventually(t, "the long reply is running on the first server", func() bool { return c.fakes[0].Stats().InFlight == 1 })

	joined, _ := c.join(t, "fake-2")
	for i := range agents {
		usage := c.send(t, conversation(fmt.Sprintf("agent %d", i), 2, true))
		// The server must have found the whole first turn in its cache,
		// give or take the bracket that closed it.
		if usage.Cached() < firstTurn[i]-2 {
			t.Errorf("agent %d: the model server found %d prompt tokens in its cache, want the %d of the first turn", i, usage.Cached(), firstTurn[i])
		}
	}
	if n := joined.Stats().Started; n != 0 {
		t.Errorf("%d of %d second turns went to the server that had never seen the conversations, want 0", n, agents)
	}
}

// Every agent's prompt starts with the same instructions. If the gateway
// told conversations apart by how they start, it would take every agent
// for the same one and send them all to one server.
func TestAgentsThatShareTheirInstructionsAreSpreadOverTheServers(t *testing.T) {
	// The routing numbers are left at zero, so reading counts as instant
	// and nothing but the conversation's own name chooses between two
	// servers with room.
	c := startCluster(t, setup{servers: 2, behavior: fakeserver.Behavior{ReplyTokens: 3}})
	const agents = 16
	var firstTurn [agents]int // each agent's first prompt, in tokens
	for i := range agents {
		firstTurn[i] = c.send(t, conversation(fmt.Sprintf("agent %d", i), 1, true)).PromptTokens
	}
	first, second := c.fakes[0].Stats().Started, c.fakes[1].Stats().Started
	if first == 0 || second == 0 {
		t.Fatalf("%d new agents were placed %d and %d, want some on each server", agents, first, second)
	}
	// Each agent's next turn finds its own server again. The other server
	// has the instructions too, but not the agent's task.
	for i := range agents {
		if usage := c.send(t, conversation(fmt.Sprintf("agent %d", i), 2, true)); usage.Cached() < firstTurn[i]-2 {
			t.Errorf("agent %d: its second turn found %d tokens cached, want the %d of its first turn", i, usage.Cached(), firstTurn[i])
		}
	}
}
