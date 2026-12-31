package learn

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"strconv"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

// Conversation is one recorded conversation: when each of its requests
// was sent, counted from the start of the recording, and how big each was.
type Conversation struct {
	Name  string
	Turns []Recorded
}

// Recorded is one request of a recorded conversation.
type Recorded struct {
	At            time.Duration
	Prompt, Reply autoscale.Tokens
	// Took is how long the reply took when it was recorded, where the
	// trace says.
	Took time.Duration
}

// writeSpeed is the reply speed used to guess how long a reply took in a
// trace that does not say. It is the simulator's own.
const writeSpeed = 50

// ReadBurstGPT reads the conversations of a BurstGPT file that has session
// IDs (BurstGPT_without_fails_3.csv of release v2.0), keeping one session
// in every `keep`. Requests made through the API have no session and are
// left out: nothing says which of them belong together.
func ReadBurstGPT(r io.Reader, keep uint32) ([]Conversation, error) {
	rows := csv.NewReader(r)
	head, err := rows.Read()
	if err != nil {
		return nil, err
	}
	want := []string{"Timestamp", "Session ID", "Elapsed time", "Model", "Request tokens", "Response tokens", "Total tokens", "Log Type"}
	if len(head) != len(want) {
		return nil, fmt.Errorf("the file has %d columns, and one with session IDs has %d", len(head), len(want))
	}
	for i := range want {
		if head[i] != want[i] {
			return nil, fmt.Errorf("column %d is %q, want %q", i+1, head[i], want[i])
		}
	}
	var out []Conversation
	index := map[string]int{}
	first := -1.0
	for {
		row, err := rows.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		at, err1 := strconv.ParseFloat(row[0], 64)
		took, err2 := strconv.ParseFloat(row[2], 64)
		prompt, err3 := strconv.Atoi(row[4])
		reply, err4 := strconv.Atoi(row[5])
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			return nil, fmt.Errorf("a row cannot be read: %v", row)
		}
		// The clock starts at the first row of any kind, so that a time
		// of day read off it is the trace's own.
		if first < 0 {
			first = at - float64(int64(at)%86400)
		}
		if row[7] != "Conversation log" || row[1] == "" {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(row[1]))
		if h.Sum32()%keep != 0 {
			continue
		}
		i, seen := index[row[1]]
		if !seen {
			i = len(out)
			index[row[1]] = i
			out = append(out, Conversation{Name: fmt.Sprintf("b%05d", i)})
		}
		out[i].Turns = append(out[i].Turns, Recorded{
			At:     time.Duration((at - first) * float64(time.Second)),
			Prompt: autoscale.Tokens(prompt), Reply: autoscale.Tokens(reply),
			Took: time.Duration(took * float64(time.Second)),
		})
	}
	return out, nil
}

// ReadMooncake reads Mooncake's FAST'25 trace (toolagent_trace.jsonl or
// conversation_trace.jsonl) and puts its requests back into conversations.
//
// The trace has no conversation IDs. It has, for each request, a hash of
// every 512 tokens of its prompt, and two prompts that begin with the same
// tokens begin with the same hashes. A request is taken to carry on an
// earlier one when it holds every full block of that one's prompt: all but
// the last, which was only partly filled. A block that many different
// requests follow with different text is a shared system prompt, and
// holding only that does not make two requests one conversation.
//
// This loses the link from a first request to its second when the first
// was only a system prompt and a short question, because then no block of
// its own was full.
func ReadMooncake(r io.Reader) ([]Conversation, error) {
	type request struct {
		Timestamp int64 `json:"timestamp"`
		Input     int   `json:"input_length"`
		Output    int   `json:"output_length"`
		Hashes    []int `json:"hash_ids"`
	}
	var all []request
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 1<<20), 1<<26)
	for lines.Scan() {
		var q request
		if err := json.Unmarshal(lines.Bytes(), &q); err != nil {
			return nil, err
		}
		all = append(all, q)
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	// How many different blocks follow each block anywhere in the trace.
	after := map[int]map[int]bool{}
	for _, q := range all {
		for i := 1; i < len(q.Hashes); i++ {
			if after[q.Hashes[i-1]] == nil {
				after[q.Hashes[i-1]] = map[int]bool{}
			}
			after[q.Hashes[i-1]][q.Hashes[i]] = true
		}
	}
	const shared = 8 // more different continuations than one conversation makes

	var out []Conversation
	of := make([]int, len(all)) // the conversation of each request
	latest := map[int]int{}     // the latest request holding each block
	for i, q := range all {
		conv := -1
		// The deepest block seen before says which earlier request
		// this one has most in common with.
		for k := len(q.Hashes) - 1; k >= 0; k-- {
			j, seen := latest[q.Hashes[k]]
			if !seen {
				continue
			}
			if len(after[q.Hashes[k]]) <= shared && k+1 >= len(all[j].Hashes)-1 {
				conv = of[j]
			}
			break
		}
		if conv < 0 {
			conv = len(out)
			out = append(out, Conversation{Name: fmt.Sprintf("m%05d", conv)})
		}
		of[i] = conv
		for _, h := range q.Hashes {
			latest[h] = i
		}
		out[conv].Turns = append(out[conv].Turns, Recorded{
			At:     time.Duration(q.Timestamp) * time.Millisecond,
			Prompt: autoscale.Tokens(q.Input), Reply: autoscale.Tokens(q.Output),
			Took: time.Duration(float64(q.Output) / writeSpeed * float64(time.Second)),
		})
	}
	return out, nil
}

// Write stores conversations as gzipped CSV, one request a line: the
// conversation's number, the second it was sent, how many seconds the
// reply took, and the two sizes.
func Write(w io.Writer, convs []Conversation) error {
	z, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	rows := csv.NewWriter(z)
	for i, c := range convs {
		for _, t := range c.Turns {
			// A write that fails is kept by the writer and given back
			// by Error below.
			_ = rows.Write([]string{
				strconv.Itoa(i),
				strconv.FormatFloat(t.At.Seconds(), 'f', -1, 64),
				strconv.FormatFloat(t.Took.Seconds(), 'f', -1, 64),
				strconv.Itoa(int(t.Prompt)), strconv.Itoa(int(t.Reply)),
			})
		}
	}
	rows.Flush()
	if err := rows.Error(); err != nil {
		return err
	}
	return z.Close()
}

// Read reads what Write wrote. The prefix goes in front of each
// conversation's number to make its name.
func Read(r io.Reader, prefix string) ([]Conversation, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	rows := csv.NewReader(z)
	rows.FieldsPerRecord = 5
	var out []Conversation
	for {
		row, err := rows.Read()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		i, err1 := strconv.Atoi(row[0])
		at, err2 := strconv.ParseFloat(row[1], 64)
		took, err3 := strconv.ParseFloat(row[2], 64)
		prompt, err4 := strconv.Atoi(row[3])
		reply, err5 := strconv.Atoi(row[4])
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || i < 0 || i > len(out) {
			return nil, fmt.Errorf("a row cannot be read: %v", row)
		}
		if i == len(out) {
			out = append(out, Conversation{Name: fmt.Sprintf("%s%05d", prefix, i)})
		}
		out[i].Turns = append(out[i].Turns, Recorded{
			At:     time.Duration(at * float64(time.Second)),
			Prompt: autoscale.Tokens(prompt), Reply: autoscale.Tokens(reply),
			Took: time.Duration(took * float64(time.Second)),
		})
	}
}

// Replay makes a load of the conversations that start between from and
// until, with the clock moved so that the load starts at from. A turn
// keeps its size and the pause that came before it: the time from the end
// of the last reply, as recorded, to this request. So the people in the
// trace think for as long as they did, and wait for as long as the
// simulated servers make them. Turns sent after until are left out.
func Replay(name string, convs []Conversation, from, until time.Duration, person bool) sim.Load {
	l := sim.Load{Name: name, Length: until - from}
	for _, c := range convs {
		if len(c.Turns) == 0 || c.Turns[0].At < from || c.Turns[0].At >= until {
			continue
		}
		a := sim.Agent{Name: c.Name, Person: person, Start: c.Turns[0].At - from}
		for i, t := range c.Turns {
			if t.At >= until {
				break
			}
			turn := sim.Turn{Prompt: t.Prompt, Reply: t.Reply}
			if i+1 < len(c.Turns) {
				turn.Pause = max(c.Turns[i+1].At-t.At-t.Took, time.Second)
			}
			a.Recorded = append(a.Recorded, turn)
		}
		l.Agents = append(l.Agents, a)
	}
	return l
}
