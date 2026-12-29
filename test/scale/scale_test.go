// Package scale plays one load against the autoscaling simulator and
// against the real programs, and compares what the two did.
//
// The scaling rule was chosen on the simulator (docs/autoscaling.md). That
// choice is only as good as the simulator's picture of the gateway and the
// model servers. Here the same agents send the same requests, size for
// size and pause for pause, to a real gateway whose fake model servers are
// started and stopped by the real autoscaler. Where the two runs differ,
// the simulator is the one that is wrong.
//
// The run takes about five minutes, so it is skipped unless asked for:
//
//	make scale-real
package scale

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

const (
	swarmKey  = "scale-swarm-key"
	serverKey = "scale-server-key"
)

// model is one small, fast model server, so that a load that takes hours
// on a GPU takes minutes here. Every time in it is long against the
// simulator's one-second step, which would otherwise be most of the
// difference between the two runs.
func model() sim.Model {
	return sim.Model{
		Shape:        autoscale.Shape{Slots: 4, Cache: 40_000},
		ReadSpeed:    5_000,
		WriteSpeed:   20,
		Startup:      10 * time.Second,
		PricePerHour: 3.6, // a tenth of a cent a second
		Headroom:     0.10,
		ReplyReserve: 1024,
		Interval:     time.Second,
		ActiveFor:    30 * time.Second,
	}
}

func config(m sim.Model) autoscale.Config {
	cfg := m.Config(autoscale.Balanced)
	cfg.Quiet, cfg.DrainDeadline = 15*time.Second, 30*time.Second
	return cfg
}

// loads are the two runs that are compared.
func loads() []sim.Load {
	agent := func(i int) sim.Agent {
		return sim.Agent{
			Name:  fmt.Sprintf("agent-%02d", i+1),
			First: 6_000,
			Add:   [2]autoscale.Tokens{1_000, 2_000},
			Reply: [2]autoscale.Tokens{200, 400},
			Pause: [2]time.Duration{5 * time.Second, 15 * time.Second},
			Seed:  int64(100 + i),
		}
	}
	// Eight agents start five seconds apart with nothing running. Their
	// conversations grow from 6,000 tokens to about 15,000, which is more
	// than one server of 40,000 holds for all eight. The rule has to add
	// servers as they grow and take them away when the agents are done.
	growing := sim.Load{Name: "eight agents arrive one by one and their conversations grow", Length: 5 * time.Minute}
	for i := range 8 {
		a := agent(i)
		a.Start, a.Turns = time.Duration(i)*5*time.Second, 6
		growing.Agents = append(growing.Agents, a)
	}
	// Six agents arrive at the same moment with nothing running, so their
	// first requests wait in line for a server to start. Then they all
	// stop for a minute and a half, long enough for every server to be
	// stopped, and come back at the same moment.
	returning := sim.Load{Name: "six agents arrive at once, go quiet until every server is off, and come back", Length: 6 * time.Minute}
	for i := range 6 {
		a := agent(i)
		a.Turns, a.Off = 5, [][2]time.Duration{{60 * time.Second, 150 * time.Second}}
		returning.Agents = append(returning.Agents, a)
	}
	return []sim.Load{growing, returning}
}

// outcome is what one run did, in the terms both runs can be measured in.
type outcome struct {
	requests, failed int
	// started and stopped are when each server was started and when it
	// was stopped, in seconds from the start of the run.
	started, stopped []float64
	most             int     // servers on at the same moment
	serverSeconds    float64 // what was paid for
	done             float64 // seconds until the last reply ended
	firstMean        float64 // seconds to a reply's first token
	firstP95         float64
	total            float64 // seconds from a request to the end of its reply
	reread           int     // prompt tokens read again that a server had read before
}

func TestTheRealProgramsDoWhatTheSimulatorSays(t *testing.T) {
	if os.Getenv("SCALE_REAL") == "" {
		t.Skip("takes six minutes; run it with: make scale-real")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", dir+"/", "../../cmd/gateway", "../../cmd/autoscaler", "../../cmd/fakeserver")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the programs: %v\n%s", err, out)
	}
	for _, l := range loads() {
		t.Run(l.Name, func(t *testing.T) {
			// The runs do not share a gateway or a server, and most of
			// each is waiting, so they are made side by side.
			t.Parallel()
			m := model()
			cfg := config(m)
			simulated := simulate(t, m, cfg, l)
			real := play(t, dir, m, cfg, l)
			compare(t, simulated, real)
		})
	}
}

// simulate runs the load on the simulator.
func simulate(t *testing.T, m sim.Model, cfg autoscale.Config, l sim.Load) outcome {
	said := sim.Run(m, cfg, autoscale.Forecast{}, l)
	out := outcome{
		requests: said.Requests, failed: said.Unfinished,
		serverSeconds: said.ServerHours * 3600, done: said.Done.Seconds(),
		firstMean: said.Swarm.FirstMean, firstP95: said.Swarm.FirstP95, total: said.Swarm.Total, reread: int(said.Reread),
	}
	on := map[string]bool{}
	for _, e := range said.Events {
		switch {
		case e.State == autoscale.Starting && !on[string(e.Server)]:
			out.started = append(out.started, e.At.Seconds())
		case e.State == autoscale.Stopped:
			out.stopped = append(out.stopped, e.At.Seconds())
		}
		on[string(e.Server)] = e.State != autoscale.Stopped
		n := 0
		for _, is := range on {
			if is {
				n++
			}
		}
		out.most = max(out.most, n)
		t.Logf("simulator %6.1fs  %s is %s (%s)", e.At.Seconds(), e.Server, e.State, e.Why)
	}
	return out
}

// compare prints the two runs side by side and fails where they differ by
// more than the simulator's comparison of rules can bear.
func compare(t *testing.T, simulated, real outcome) {
	t.Logf("%-46s %10s %10s", "", "simulator", "real")
	row := func(what string, a, b float64, format string) {
		t.Logf("%-46s "+format+" "+format, what, a, b)
	}
	row("requests answered whole", float64(simulated.requests), float64(real.requests), "%10.0f")
	row("requests not answered", float64(simulated.failed), float64(real.failed), "%10.0f")
	row("servers started", float64(len(simulated.started)), float64(len(real.started)), "%10.0f")
	row("servers stopped", float64(len(simulated.stopped)), float64(len(real.stopped)), "%10.0f")
	row("most servers on at once", float64(simulated.most), float64(real.most), "%10.0f")
	row("server-seconds paid for", simulated.serverSeconds, real.serverSeconds, "%10.0f")
	row("seconds until the last reply ended", simulated.done, real.done, "%10.1f")
	row("seconds to the first token, mean", simulated.firstMean, real.firstMean, "%10.2f")
	row("seconds to the first token, 95th percentile", simulated.firstP95, real.firstP95, "%10.2f")
	row("seconds from request to end of reply, mean", simulated.total, real.total, "%10.2f")
	row("prompt tokens read again", float64(simulated.reread), float64(real.reread), "%10.0f")

	// The work gets done.
	if real.failed != 0 || real.requests != simulated.requests {
		t.Errorf("the real programs answered %d requests whole and failed %d; the simulator says %d and none", real.requests, real.failed, simulated.requests)
	}
	// The rule makes the same decisions at the same moments: the same
	// servers are started, each within a few looks of when the simulator
	// says, and all of them are stopped at the end.
	if real.most != simulated.most {
		t.Errorf("the real programs had %d servers on at once; the simulator says %d", real.most, simulated.most)
	}
	moments := func(what string, a, b []float64, slack float64) {
		if len(a) != len(b) {
			t.Errorf("servers %s: the simulator says at %.0f seconds and the real programs did at %.0f", what, a, b)
			return
		}
		for i := range a {
			if math.Abs(a[i]-b[i]) > slack {
				t.Errorf("servers %s: the simulator says at %.0f seconds and the real programs did at %.0f; number %d is more than %.0f seconds apart", what, a, b, i+1, slack)
			}
		}
	}
	moments("started", simulated.started, real.started, 5)
	// A stop comes a little later in the real programs, which watch a
	// drained server for a while before they stop it.
	moments("stopped", simulated.stopped, real.stopped, 10)
	// About the same is paid and waited.
	near := func(what string, a, b, share float64) {
		if math.Abs(a-b) > share*a {
			t.Errorf("%s: the simulator says %.1f and the real programs took %.1f, which is more than %.0f%% apart", what, a, b, share*100)
		}
	}
	near("server-seconds paid for", simulated.serverSeconds, real.serverSeconds, 0.05)
	near("seconds until the last reply ended", simulated.done, real.done, 0.05)
	near("seconds from request to end of reply", simulated.total, real.total, 0.10)
	near("seconds to the first token", simulated.firstMean, real.firstMean, 0.25)
	// The gateway sends a conversation back to the server that read it.
	// The real servers read somewhat fewer tokens again than the
	// simulator says, 80 to 88% in every run so far (docs/autoscaling.md
	// says why). A gateway that stops routing by what each server holds
	// reads more than the simulator says, and nothing above notices it.
	if share := float64(real.reread) / float64(simulated.reread); share < 0.70 || share > 1.05 {
		t.Errorf("prompt tokens read again: the simulator says %d and the real servers read %d, which is %.0f%% of it and outside 70%% to 105%%", simulated.reread, real.reread, share*100)
	}
}

// play runs the gateway and the autoscaler as programs of their own, sends
// them the load, and measures what a client and an operator can see.
func play(t *testing.T, bin string, m sim.Model, cfg autoscale.Config, l sim.Load) outcome {
	t.Helper()
	dir := t.TempDir()
	gateway, scaler, first := freeAddr(t), freeAddr(t), freePort(t)

	// The gateway's line is given the simulator's rule and nothing more:
	// one slot kept for a person, and no other reordering.
	conf := fmt.Sprintf(`listen: %q
sources:
  - name: swarm
    priority: background
    key: %s
registration:
  key: %s
  drop_after: 3s
models: [fake-model]
admission:
  reply_reserve_tokens: %d
  headroom: %.2f
  interactive_slots: 1
  wait_for_server_seconds: 120
routing:
  prompt_tokens_per_second: %.0f
  move_margin: 3
`, gateway, swarmKey, serverKey, m.ReplyReserve, m.Headroom, m.ReadSpeed)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, bin, dir, "gateway", "-config", filepath.Join(dir, "config.yaml"))
	pool := filepath.Join(dir, "pool")
	run(t, bin, dir, "autoscaler",
		"-addr", scaler, "-gateways", "http://"+gateway, "-key", swarmKey, "-server-key", serverKey,
		"-fakeserver", filepath.Join(bin, "fakeserver"), "-dir", pool, "-first-port", strconv.Itoa(first),
		"-rule", "forecast", "-setting", "balanced", "-min", "0", "-max", strconv.Itoa(cfg.Limits.Max()),
		"-interval", m.Interval.String(), "-quiet", cfg.Quiet.String(), "-active-for", m.ActiveFor.String(),
		"-drain-deadline", cfg.DrainDeadline.String(), "-empty-for", "2s",
		"-startup", m.Startup.String(), "-start-timeout", (6 * m.Startup).String(), "-server-startup-delay", m.Startup.String(),
		"-price-per-hour", fmt.Sprint(float64(m.PricePerHour)), "-read-speed", fmt.Sprint(m.ReadSpeed),
		"-slots", strconv.Itoa(m.Shape.Slots), "-cache-tokens", strconv.Itoa(int(m.Shape.Cache)),
		"-server-args", fmt.Sprintf("-tokens-per-second %.0f -prompt-tokens-per-second %.0f -reply-tokens 100000 -heartbeat 200ms", m.WriteSpeed, m.ReadSpeed),
	)
	// A server the autoscaler leaves running when the test ends is one
	// this test started. Its process number is in the pool's record.
	t.Cleanup(func() {
		records, _ := filepath.Glob(filepath.Join(pool, "*.pid"))
		for _, r := range records {
			text, _ := os.ReadFile(r)
			number, _, _ := strings.Cut(string(text), "\n")
			if pid, err := strconv.Atoi(strings.TrimSpace(number)); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	eventually(t, "the gateway and the autoscaler are up", 10*time.Second, func() bool {
		var st control.Status
		return get("http://"+gateway+"/healthz", nil) == nil && get("http://"+scaler+"/debug/autoscaler", &st) == nil && st.Acting
	})

	// The operator's view is read four times a second for as long as the
	// run lasts: which servers are on, the steps taken, and the bill.
	began := time.Now()
	var out outcome
	var last control.Status
	seen := map[time.Time]bool{}
	watched := make(chan struct{})
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		defer close(watched)
		for ctx.Err() == nil {
			var st control.Status
			if get("http://"+scaler+"/debug/autoscaler", &st) == nil && !seen[st.At] {
				seen[st.At] = true
				on := 0
				for _, s := range st.Servers {
					if s.State != autoscale.Stopped.String() {
						on++
					}
				}
				out.most = max(out.most, on)
				for _, s := range st.Steps {
					if s.Error != "" {
						continue
					}
					at := st.At.Sub(began).Seconds()
					t.Logf("real      %6.1fs  %s %s (%s)", at, s.Step, s.Server, st.Note)
					if s.Step == autoscale.Start.String() {
						out.started = append(out.started, at)
					} else if strings.HasPrefix(s.Step, autoscale.Stop.String()) {
						out.stopped = append(out.stopped, at)
					}
				}
				last = st
			}
			time.Sleep(250 * time.Millisecond)
		}
	}()

	var mu sync.Mutex
	var firsts, totals []float64
	var agents sync.WaitGroup
	for _, a := range l.Agents {
		agents.Add(1)
		go func() {
			defer agents.Done()
			time.Sleep(time.Until(began.Add(a.Start)))
			messages := []byte("[")
			var before int // the size of the last prompt
			for i, turn := range sim.Script(a) {
				// In a stretch in which the agent sends nothing new,
				// its next request waits for the end of the stretch.
				for _, off := range a.Off {
					if now := time.Since(began); now >= off[0] && now < off[1] {
						time.Sleep(off[1] - now)
					}
				}
				messages = ask(messages, a.Name, int(turn.Prompt))
				sent := time.Now()
				reply, err := chat(gateway, messages, int(turn.Reply))
				mu.Lock()
				if err != nil || reply.tokens != int(turn.Reply) || reply.prompt != int(turn.Prompt) {
					out.failed++
					t.Errorf("%s, request %d: %d of %d reply tokens for a prompt counted as %d, want %d: %v", a.Name, i+1, reply.tokens, turn.Reply, reply.prompt, turn.Prompt, err)
				} else {
					out.requests++
					firsts = append(firsts, reply.first.Sub(sent).Seconds())
					totals = append(totals, time.Since(sent).Seconds())
					out.done = time.Since(began).Seconds()
					out.reread += max(0, before-reply.cached)
				}
				mu.Unlock()
				if err != nil {
					return
				}
				before = int(turn.Prompt)
				messages = append(messages, fmt.Sprintf(`,{"role":"assistant","content":%q}`, reply.text)...)
				time.Sleep(turn.Pause)
			}
		}()
	}
	agents.Wait()

	// The agents are done. The servers go once the agents have stopped
	// counting and a quiet period has passed.
	eventually(t, "every server is stopped after the last reply", m.ActiveFor+cfg.Quiet+cfg.DrainDeadline+30*time.Second, func() bool {
		records, _ := filepath.Glob(filepath.Join(pool, "*.pid"))
		return len(records) == 0
	})
	time.Sleep(2 * m.Interval) // the look that sees them stopped
	stop()
	<-watched

	out.serverSeconds = last.Spent / float64(m.PricePerHour) * 3600
	out.firstMean, out.firstP95, out.total = mean(firsts), percentile(firsts, 0.95), mean(totals)
	return out
}

// ask adds the agent's next message to its conversation, padded so that
// the gateway counts the whole prompt as exactly tokens long. The gateway
// counts four bytes of the messages as one token.
func ask(messages []byte, agent string, tokens int) []byte {
	open := `{"role":"user","content":"` + agent + ` `
	if len(messages) > 1 {
		open = "," + open
	}
	pad := 4*tokens - len(messages) - len(open) - len(`"}]`)
	if pad < 0 {
		panic(fmt.Sprintf("%s: the conversation is already longer than a prompt of %d tokens", agent, tokens))
	}
	return append(append(messages, open...), strings.Repeat("x", pad)+`"}`...)
}

// answer is one streamed reply as the client saw it.
type answer struct {
	text   string
	tokens int
	first  time.Time // when the first token arrived
	// prompt is how long the server counted the prompt, and cached how
	// much of it the server had already read.
	prompt, cached int
}

// chat sends the conversation and reads the streamed reply.
func chat(gateway string, messages []byte, replyTokens int) (answer, error) {
	body := fmt.Sprintf(`{"model":"fake-model","stream":true,"stream_options":{"include_usage":true},"max_tokens":%d,"messages":%s]}`, replyTokens, messages)
	req, _ := http.NewRequest(http.MethodPost, "http://"+gateway+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+swarmKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var page bytes.Buffer
		_, _ = page.ReadFrom(resp.Body)
		return answer{}, fmt.Errorf("status %d: %s", resp.StatusCode, page.String())
	}
	var a answer
	whole := false
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			whole = true
			break
		}
		var event struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return a, fmt.Errorf("an event that is not JSON: %q", data)
		}
		if event.Error != nil {
			return a, fmt.Errorf("the reply ended in an error: %s", event.Error.Message)
		}
		for _, c := range event.Choices {
			if c.Delta.Content == "" {
				continue
			}
			if a.tokens == 0 {
				a.first = time.Now()
			}
			a.text += c.Delta.Content
			a.tokens++
		}
		if event.Usage != nil {
			a.prompt, a.cached = event.Usage.PromptTokens, event.Usage.PromptTokensDetails.CachedTokens
		}
	}
	if !whole {
		return a, fmt.Errorf("the reply stopped without [DONE]: %v", lines.Err())
	}
	return a, nil
}

// run starts one of the programs and stops it when the test ends. What it
// logs goes to a file beside it, shown if the test fails.
func run(t *testing.T, bin, dir, program string, args ...string) {
	t.Helper()
	log, err := os.Create(filepath.Join(dir, program+".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(bin, program), args...)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the %s: %v", program, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		_ = log.Close()
		if t.Failed() {
			text, _ := os.ReadFile(log.Name())
			lines := strings.Split(strings.TrimSpace(string(text)), "\n")
			t.Logf("the %s's log ends:\n%s", program, strings.Join(lines[max(0, len(lines)-30):], "\n"))
		}
	})
}

func get(url string, v any) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", url, resp.StatusCode)
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func eventually(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("gave up after %v waiting until %s", limit, what)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func freeAddr(t *testing.T) string {
	return "127.0.0.1:" + strconv.Itoa(freePort(t))
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

func percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	v = slices.Sorted(slices.Values(v))
	return v[min(len(v)-1, int(p*float64(len(v))))]
}
