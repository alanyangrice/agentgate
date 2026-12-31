package learn

import (
	"bytes"
	_ "embed"
	"fmt"
)

// The conversations of BurstGPT's third release, one session in every
// five. data/README.md says where they come from and how the file is made.
//
//go:embed data/burstgpt.csv.gz
var burstGPT []byte

// BurstGPTKept is how many sessions the stored file skips for each one it
// keeps.
const BurstGPTKept = 5

// BurstGPT is the stored conversations: 110 days of people talking to
// ChatGPT and GPT-4 at a university, each with the second it was sent,
// how long the reply took and the two sizes.
func BurstGPT() []Conversation {
	convs, err := Read(bytes.NewReader(burstGPT), "b")
	if err != nil {
		panic(fmt.Sprintf("learn: the stored BurstGPT conversations cannot be read: %v", err))
	}
	return convs
}

// Every keeps one conversation in every k, to make a quieter load of the
// same people.
func Every(convs []Conversation, k int) []Conversation {
	var out []Conversation
	for i := 0; i < len(convs); i += k {
		out = append(out, convs[i])
	}
	return out
}
