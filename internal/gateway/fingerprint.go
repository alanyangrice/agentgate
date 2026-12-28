package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/openai"
)

// fingerprint describes a prompt to the waiting line without handing it the
// text. The line uses it to tell how much of the prompt a model server has
// already read, and which conversation the request belongs to.
//
// A model server's cache works on the start of a prompt: it can reuse what
// it has read only as far as the new prompt is the same, token for token.
// A client sends the whole conversation on every turn and adds new
// messages at the end. So there is one fingerprint per message, and each
// is a hash of everything up to the end of that message. Two prompts share
// their first three fingerprints exactly when they begin with the same
// three messages.
//
// The tool list comes first, because a model's prompt template puts the
// tools ahead of the messages: two requests with different tools share
// nothing a server could reuse.
//
// The conversation is named by the fingerprint at the first message from
// the user. Everything before that is instructions, which every agent
// sends alike, so it cannot tell two agents apart. The first thing the
// user asked can.
func fingerprint(req openai.ChatRequest) (prefixes []admission.Prefix, conversation uint64) {
	var messages []json.RawMessage
	if json.Unmarshal(req.Messages, &messages) != nil {
		return nil, 0 // not a list: forwarded as it is, and routed as unknown
	}
	sum := sha256.New()
	sum.Write(req.Tools)
	size := len(req.Tools)
	for _, message := range messages {
		sum.Write(message)
		size += len(message)
		hash := binary.LittleEndian.Uint64(sum.Sum(nil))
		// Four bytes to a token, as tokens.Rough counts.
		prefixes = append(prefixes, admission.Prefix{Hash: hash, Tokens: size / 4})
		var m struct {
			Role string `json:"role"`
		}
		if conversation == 0 && json.Unmarshal(message, &m) == nil && m.Role == "user" {
			conversation = hash
		}
	}
	if conversation == 0 && len(prefixes) > 0 {
		conversation = prefixes[len(prefixes)-1].Hash
	}
	return prefixes, conversation
}
