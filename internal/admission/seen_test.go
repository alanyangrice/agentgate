package admission

import (
	"context"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests are inside the package because they need to say when a
// request was seen. Half an hour is too long to wait for in a test.

func TestAConversationSilentForHalfAnHourIsNoLongerReported(t *testing.T) {
	m := NewMemory(registry.Static{{ID: "a", URL: "http://a", Slots: 1, CacheTokens: 1000}}, Policy{})
	t.Cleanup(func() { _ = m.Close() })
	now := time.Now()
	m.note(Request{Conversation: 7, PromptTokens: 50}, now.Add(-31*time.Minute))
	m.note(Request{Conversation: 3, PromptTokens: 20}, now.Add(-29*time.Minute))

	// No request has come since, and the old one must still drop out.
	snap, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Conversations) != 1 || snap.Conversations[0].ID != 3 {
		t.Fatalf("conversations are %+v, want only 3: 7 was last seen 31 minutes ago", snap.Conversations)
	}
	if age := snap.Conversations[0].SecondsSinceSeen; age < 29*60 || age > 30*60 {
		t.Errorf("conversation 3 is reported as seen %.0f s ago, want about 29 minutes", age)
	}
}

func TestSilentConversationsDoNotPileUpInMemory(t *testing.T) {
	m := NewMemory(registry.Static(nil), Policy{})
	t.Cleanup(func() { _ = m.Close() })
	start := time.Now().Add(-2 * time.Hour)
	for i := range 1000 {
		m.note(Request{Conversation: uint64(i + 1), PromptTokens: 10}, start.Add(time.Duration(i)*time.Second))
	}
	// A request an hour later finds a thousand conversations that have
	// all been silent for more than half an hour.
	m.note(Request{Conversation: 5000, PromptTokens: 10}, start.Add(time.Hour))
	m.mu.Lock()
	kept := len(m.seen)
	m.mu.Unlock()
	if kept != 1 {
		t.Errorf("the line still remembers %d conversations, want only the one just seen", kept)
	}
}
