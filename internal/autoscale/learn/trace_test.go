package learn

import (
	"bytes"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

const burstHead = "Timestamp,Session ID,Elapsed time,Model,Request tokens,Response tokens,Total tokens,Log Type\n"

func TestBurstGPTRowsBecomeConversations(t *testing.T) {
	// The first row is 110 s into a day. Times are kept from midnight of
	// that day, so the hour of a request is the trace's own.
	file := burstHead +
		"864110.0,s-one,43,GPT-4,906,446,1352,Conversation log\n" +
		"864120.0,,19,GPT-4,1386,2058,3444,API log\n" +
		"864161.0,s-two,2,ChatGPT,36,29,65,Conversation log\n" +
		"864400.5,s-one,5,GPT-4,1500,100,1600,Conversation log\n"
	convs, err := ReadBurstGPT(strings.NewReader(file), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []Conversation{
		{Name: "b00000", Turns: []Recorded{
			{At: 110 * time.Second, Prompt: 906, Reply: 446, Took: 43 * time.Second},
			{At: 400*time.Second + 500*time.Millisecond, Prompt: 1500, Reply: 100, Took: 5 * time.Second},
		}},
		{Name: "b00001", Turns: []Recorded{{At: 161 * time.Second, Prompt: 36, Reply: 29, Took: 2 * time.Second}}},
	}
	if !reflect.DeepEqual(convs, want) {
		t.Errorf("got  %+v\nwant %+v", convs, want)
	}
}

func TestABurstGPTFileWithoutSessionsIsRefused(t *testing.T) {
	// The first two releases have no session column, and a file read
	// without it would make every request its own conversation.
	old := "Timestamp,Model,Request tokens,Response tokens,Total tokens,Log Type\n5,ChatGPT,472,18,490,Conversation log\n"
	if _, err := ReadBurstGPT(strings.NewReader(old), 1); err == nil {
		t.Error("a file with no session IDs was read without complaint")
	}
}

func TestKeepingOneSessionInFiveKeepsWholeSessions(t *testing.T) {
	var file strings.Builder
	file.WriteString(burstHead)
	for i := range 400 {
		// 100 sessions of four requests each, interleaved.
		fmt.Fprintf(&file, "%d.0,session-%d,1,GPT-4,10,10,20,Conversation log\n", 864000+i, i%100)
	}
	convs, err := ReadBurstGPT(strings.NewReader(file.String()), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) < 8 || len(convs) > 40 {
		t.Errorf("kept %d of 100 sessions, want about a fifth", len(convs))
	}
	for _, c := range convs {
		if len(c.Turns) != 4 {
			t.Errorf("%s kept %d of its four requests: a session is kept whole or not at all", c.Name, len(c.Turns))
		}
	}
}

func TestWhatIsWrittenIsReadBack(t *testing.T) {
	convs := []Conversation{
		{Name: "x00000", Turns: []Recorded{{At: 5 * time.Second, Prompt: 100, Reply: 20, Took: 3 * time.Second}, {At: 90 * time.Second, Prompt: 150, Reply: 0}}},
		{Name: "x00001", Turns: []Recorded{{At: 3 * 24 * time.Hour, Prompt: 7, Reply: 9, Took: time.Second}}},
	}
	var file bytes.Buffer
	if err := Write(&file, convs); err != nil {
		t.Fatal(err)
	}
	got, err := Read(&file, "x")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, convs) {
		t.Errorf("got  %+v\nwant %+v", got, convs)
	}
}

func TestReplayKeepsThePauseAPersonTookAndNotTheTimeTheReplyTook(t *testing.T) {
	convs := []Conversation{
		{Name: "early", Turns: []Recorded{{At: 10 * time.Second, Prompt: 1, Reply: 1}}},
		{Name: "kept", Turns: []Recorded{
			{At: 100 * time.Second, Prompt: 500, Reply: 50, Took: 20 * time.Second},
			{At: 160 * time.Second, Prompt: 700, Reply: 60, Took: 90 * time.Second}, // answered after the next was sent
			{At: 200 * time.Second, Prompt: 900, Reply: 70, Took: 5 * time.Second},
			{At: 999 * time.Second, Prompt: 950, Reply: 10}, // after the window
		}},
		{Name: "late", Turns: []Recorded{{At: 400 * time.Second, Prompt: 1, Reply: 1}}},
	}
	load := Replay("window", convs, 60*time.Second, 400*time.Second, true)
	if load.Length != 340*time.Second || len(load.Agents) != 1 {
		t.Fatalf("a load of %v with %d agents, want 340 s and the one conversation that starts inside it", load.Length, len(load.Agents))
	}
	a := load.Agents[0]
	want := []sim.Turn{
		{Prompt: 500, Reply: 50, Pause: 40 * time.Second}, // 60 s to the next, of which the reply took 20
		{Prompt: 700, Reply: 60, Pause: time.Second},      // never less than a second
		{Prompt: 900, Reply: 70, Pause: 794 * time.Second},
	}
	if a.Name != "kept" || !a.Person || a.Start != 40*time.Second || !reflect.DeepEqual(a.Recorded, want) {
		t.Errorf("got %+v", a)
	}
}

func TestTheStoredConversationsAreTheOnesTheResultsWereMeasuredOn(t *testing.T) {
	convs := BurstGPT()
	requests := 0
	var last time.Duration
	for _, c := range convs {
		requests += len(c.Turns)
		last = max(last, c.Turns[len(c.Turns)-1].At)
	}
	if len(convs) != 11139 || requests != 47883 {
		t.Errorf("%d conversations and %d requests, want 11139 and 47883: docs/autoscaling-ml.md was measured on those", len(convs), requests)
	}
	if days := last.Hours() / 24; days < 109 || days > 110 {
		t.Errorf("the last request is on day %.1f, want the 110th", days)
	}
	if got := len(Every(convs, 2)); got != 5570 {
		t.Errorf("every second conversation is %d of them, want 5570", got)
	}
}

// Mooncake's trace has no conversation IDs, only hashes of each 512 tokens
// of a prompt. Block 1 is a system prompt that many requests share.
func TestMooncakeRequestsAreJoinedByThePromptTheyShare(t *testing.T) {
	var file strings.Builder
	line := func(ms, in, out int, hashes string) {
		file.WriteString(`{"timestamp": ` + strconv.Itoa(ms) + `, "input_length": ` + strconv.Itoa(in) + `, "output_length": ` + strconv.Itoa(out) + `, "hash_ids": [` + hashes + "]}\n")
	}
	line(0, 1500, 100, "1, 10, 11")             // A: system prompt, then two blocks of its own
	line(30_000, 2100, 50, "1, 10, 12, 13")     // carries on A: its last block was part full and is now 12
	line(40_000, 1400, 10, "1, 20, 21")         // B: the same system prompt and nothing else in common
	line(90_000, 2600, 80, "1, 10, 12, 14, 15") // carries on A again
	for i := range 9 {                          // nine more that share only the system prompt
		line(100_000+i, 900, 5, "1, "+strconv.Itoa(100+i))
	}
	// One that begins as A began and then goes its own way: it holds a
	// block of A's, but not the whole of A's last prompt.
	line(200_000, 1500, 20, "1, 10, 30")
	convs, err := ReadMooncake(strings.NewReader(file.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 12 {
		t.Fatalf("%d conversations, want 12: one of three requests and eleven of one", len(convs))
	}
	a := convs[0]
	if len(a.Turns) != 3 || a.Turns[1].At != 30*time.Second || a.Turns[2].At != 90*time.Second || a.Turns[2].Prompt != 2600 {
		t.Errorf("the first conversation is %+v, want the requests at 0, 30 and 90 s", a.Turns)
	}
}
