package autoscale_test

import (
	"testing"
	"time"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

func TestTheTrackerMeasuresHowFastAConversationGrows(t *testing.T) {
	var tr Tracker
	// 3,000 tokens more every 30 seconds is 100 tokens a second.
	for i := range 5 {
		tr.Saw("a", Tokens(20_000+3_000*i), t0.Add(time.Duration(i)*30*time.Second))
	}
	got := tr.Agents(t0.Add(2*time.Minute), 10*time.Minute)
	if len(got) != 1 || got[0].Context != 32_000 || got[0].Growth != 100 {
		t.Errorf("agents = %+v, want one of 32,000 tokens growing by 100 a second", got)
	}
}

func TestTheTrackerMeasuresOverTheLastEightPromptsOnly(t *testing.T) {
	var tr Tracker
	at := t0
	// Fast at first, then slow: 1,000 a second for ten prompts, then 10
	// a second for eight.
	size := Tokens(0)
	for range 10 {
		at, size = at.Add(time.Second), size+1_000
		tr.Saw("a", size, at)
	}
	for range 8 {
		at, size = at.Add(10*time.Second), size+100
		tr.Saw("a", size, at)
	}
	got := tr.Agents(at, 10*time.Minute)
	if len(got) != 1 || got[0].Growth != 10 {
		t.Errorf("agents = %+v, want growth of 10 a second, the recent rate", got)
	}
}

func TestAQuietAgentStillCountsUntilItHasBeenQuietTooLong(t *testing.T) {
	var tr Tracker
	tr.Saw("a", 50_000, t0)
	tr.Saw("b", 50_000, t0.Add(9*time.Minute))

	if got := tr.Agents(t0.Add(10*time.Minute), 10*time.Minute); len(got) != 2 {
		t.Errorf("ten minutes after a's last prompt: %d agents, want 2", len(got))
	}
	if got := tr.Agents(t0.Add(10*time.Minute+time.Second), 10*time.Minute); len(got) != 1 {
		t.Errorf("a second later: %d agents, want 1", len(got))
	}
	// It is forgotten, not hidden: when it comes back it is a new one.
	tr.Saw("a", 60_000, t0.Add(11*time.Minute))
	got := tr.Agents(t0.Add(11*time.Minute), 10*time.Minute)
	if len(got) != 2 || got[0].Context != 60_000 || got[0].Growth != 0 {
		t.Errorf("after a came back: %+v, want a at 60,000 with no growth measured yet", got)
	}
}

func TestANewConversationIsExpectedToGrowLikeTheOthers(t *testing.T) {
	var tr Tracker
	tr.Saw("old-1", 10_000, t0)
	tr.Saw("old-1", 16_000, t0.Add(time.Minute)) // 100 a second
	tr.Saw("old-2", 10_000, t0)
	tr.Saw("old-2", 22_000, t0.Add(time.Minute)) // 200 a second
	tr.Saw("new", 20_000, t0.Add(time.Minute))

	got := tr.Agents(t0.Add(time.Minute), 10*time.Minute)
	if len(got) != 3 || got[0].Context != 20_000 || got[0].Growth != 150 {
		t.Errorf("agents = %+v, want the new one first, growing by the others' average of 150", got)
	}
}

func TestAConversationThatStartsAgainLosesItsOldGrowth(t *testing.T) {
	var tr Tracker
	tr.Saw("a", 100_000, t0)
	tr.Saw("a", 140_000, t0.Add(time.Minute))
	// The agent summarised its conversation and carried on.
	tr.Saw("a", 30_000, t0.Add(2*time.Minute))

	got := tr.Agents(t0.Add(2*time.Minute), 10*time.Minute)
	if len(got) != 1 || got[0].Context != 30_000 || got[0].Growth != 0 {
		t.Errorf("agents = %+v, want 30,000 tokens and no growth", got)
	}
}

func TestNoAgentsNoAnswer(t *testing.T) {
	var tr Tracker
	if got := tr.Agents(t0, time.Minute); len(got) != 0 {
		t.Errorf("agents = %+v, want none", got)
	}
}
