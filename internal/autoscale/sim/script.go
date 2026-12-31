package sim

import (
	"math/rand"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
)

// Turn is one request of an agent's script.
type Turn struct {
	// Prompt and Reply are the sizes of the request and of its reply.
	Prompt, Reply autoscale.Tokens
	// Pause is how long the agent waits after the reply before its next
	// request.
	Pause time.Duration
}

// Script is the requests the agent sends in a run, in order. The sizes and
// pauses come from the agent's seed alone, and not from when its requests
// are answered, so the same script can be played against the real programs
// and the two runs compared request for request.
//
// It draws from the seed in the order Run does. A test holds the two
// together. An agent with recorded turns sends exactly those.
func Script(a Agent) []Turn {
	if len(a.Recorded) > 0 {
		return a.Recorded
	}
	rng := rand.New(rand.NewSource(a.Seed))
	turns := make([]Turn, 0, a.Turns)
	var context autoscale.Tokens
	for range a.Turns {
		t := Turn{Reply: between(rng, a.Reply), Prompt: a.First}
		if context > 0 {
			t.Prompt = context + between(rng, a.Add)
			if a.Limit > 0 {
				t.Prompt = min(t.Prompt, a.Limit)
			}
		}
		context = t.Prompt + t.Reply
		if a.Limit > 0 {
			context = min(context, a.Limit)
		}
		t.Pause = between(rng, a.Pause)
		turns = append(turns, t)
	}
	return turns
}
