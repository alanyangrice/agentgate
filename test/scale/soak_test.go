package scale

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale/control"
)

// soak is the shape of the long run. Every time in it is short, so that
// a few minutes hold as many starts and stops as weeks of real use: a
// server starts in a second and is removed after three quiet seconds.
const (
	soakStartup  = time.Second
	soakInterval = 250 * time.Millisecond
	soakQuiet    = 3 * time.Second
	soakActive   = 4 * time.Second
	soakDeadline = 5 * time.Second
	soakEmpty    = 500 * time.Millisecond
	// A server that has not come up is given up on after two seconds.
	// The autoscaler is killed about every six, and each new one begins
	// its watch again, so a longer limit would seldom run out.
	soakGiveUp = 2 * time.Second
	// A server that nobody has written down may exist for the instant
	// between its start and its record. Longer than this and it is left
	// behind: nothing would ever stop it, and on a cloud it is paid for.
	soakUnrecorded = 3 * time.Second
	// The plan's hard limit: never more than three GPUs.
	soakMax = 3
)

// TestNoServerIsLeftBehind is the plan's exit test for autoscaling, made
// short: agents come and go in waves for as long as SOAK says, while the
// autoscaler, the gateway and single servers are killed at random moments
// with kill -9, and servers are frozen, as a machine that hangs and is
// still paid for. The server processes are counted from outside, with
// ps, the way a bill counts machines.
//
// It holds the autoscaler to four promises: never more servers than the
// limit, never a running server the autoscaler has no record of, a
// request is still answered once the killing stops, and no server is
// left on once the work is over.
func TestNoServerIsLeftBehind(t *testing.T) {
	length, err := time.ParseDuration(os.Getenv("SOAK"))
	if err != nil {
		t.Skip("runs for as long as it is given; run it with: make soak, or SOAK=1h make soak")
	}
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("SOAK_SEED"); s != "" {
		if seed, err = strconv.ParseUint(s, 10, 64); err != nil {
			t.Fatalf("SOAK_SEED: %v", err)
		}
	}
	t.Logf("SOAK=%v SOAK_SEED=%d", length, seed)

	bin := t.TempDir()
	build := exec.Command("go", "build", "-o", bin+"/", "../../cmd/gateway", "../../cmd/autoscaler", "../../cmd/fakeserver")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the programs: %v\n%s", err, out)
	}
	dir := t.TempDir()
	gateway, scaler, first := freeAddr(t), freeAddr(t), freePort(t)
	pool := filepath.Join(dir, "pool")
	server := filepath.Join(bin, "fakeserver")

	conf := fmt.Sprintf(`listen: %q
sources:
  - name: swarm
    priority: background
    key: %s
registration:
  key: %s
  drop_after: 1s
models: [fake-model]
admission:
  wait_for_server_seconds: 15
routing:
  prompt_tokens_per_second: 20000
`, gateway, swarmKey, serverKey)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	programs := map[string]*program{
		"gateway": {bin: filepath.Join(bin, "gateway"), log: filepath.Join(dir, "gateway.log"),
			args: []string{"-config", filepath.Join(dir, "config.yaml")}},
		"autoscaler": {bin: filepath.Join(bin, "autoscaler"), log: filepath.Join(dir, "autoscaler.log"),
			args: []string{
				"-addr", scaler, "-gateways", "http://" + gateway, "-key", swarmKey, "-server-key", serverKey,
				"-fakeserver", server, "-dir", pool, "-first-port", strconv.Itoa(first),
				"-rule", "forecast", "-min", "0", "-max", strconv.Itoa(soakMax),
				"-interval", soakInterval.String(), "-quiet", soakQuiet.String(), "-active-for", soakActive.String(),
				"-drain-deadline", soakDeadline.String(), "-empty-for", soakEmpty.String(),
				"-startup", soakStartup.String(), "-start-timeout", soakGiveUp.String(), "-server-startup-delay", soakStartup.String(),
				"-read-speed", "20000", "-slots", "2", "-cache-tokens", "20000",
				"-server-args", "-tokens-per-second 50 -prompt-tokens-per-second 20000 -reply-tokens 100000 -heartbeat 100ms",
			}},
	}
	for _, p := range programs {
		p.start(t)
	}
	t.Cleanup(func() {
		for name, p := range programs {
			p.kill()
			if t.Failed() {
				text, _ := os.ReadFile(p.log)
				lines := strings.Split(strings.TrimSpace(string(text)), "\n")
				t.Logf("the %s's log ends:\n%s", name, strings.Join(lines[max(0, len(lines)-40):], "\n"))
			}
		}
		// Whatever is still running was started by this test: the
		// program's path is inside this test's own directory.
		for pid := range servers(t, server) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	eventually(t, "the gateway and the autoscaler are up", 10*time.Second, func() bool {
		var st control.Status
		return get("http://"+gateway+"/healthz", nil) == nil && get("http://"+scaler+"/debug/autoscaler", &st) == nil && st.Acting
	})

	// The count from outside, five times a second.
	var (
		mu         sync.Mutex
		most, over int // the most servers at once, and the counts that found more than the limit
		everSeen   = map[int]bool{}
		unrecorded = map[int]time.Time{} // since when a process has had no record
		longest    time.Duration
		trouble    []string
	)
	began := time.Now()
	done := make(chan struct{})
	counted := make(chan struct{})
	go func() {
		defer close(counted)
		for {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
			}
			alive := servers(t, server)
			known := recorded(pool)
			mu.Lock()
			if len(alive) > most {
				most = len(alive)
			}
			if len(alive) > soakMax {
				if over == 0 {
					trouble = append(trouble, fmt.Sprintf("%6.1fs: %d servers were running at once, and the limit is %d", time.Since(began).Seconds(), len(alive), soakMax))
				}
				over++
			}
			for pid := range alive {
				everSeen[pid] = true
				if known[pid] {
					delete(unrecorded, pid)
					continue
				}
				since, ok := unrecorded[pid]
				if !ok {
					unrecorded[pid] = time.Now()
					continue
				}
				if lasted := time.Since(since); lasted > longest {
					if longest <= soakUnrecorded && lasted > soakUnrecorded {
						trouble = append(trouble, fmt.Sprintf("%6.1fs: server process %d (%s) has been running for %v with no record in the autoscaler's directory", time.Since(began).Seconds(), pid, alive[pid], soakUnrecorded))
					}
					longest = lasted
				}
			}
			for pid := range unrecorded {
				if _, ok := alive[pid]; !ok {
					delete(unrecorded, pid)
				}
			}
			mu.Unlock()
		}
	}()

	// The disturbances: one every one to five seconds.
	var kills [3]int
	frozen := 0
	disturbed := make(chan struct{})
	go func() {
		defer close(disturbed)
		rng := rand.New(rand.NewPCG(seed, 1))
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Second + rng.N(4*time.Second)):
			}
			switch what := rng.IntN(10); {
			case what < 5: // the autoscaler dies and is started again
				programs["autoscaler"].kill()
				time.Sleep(rng.N(1500 * time.Millisecond))
				programs["autoscaler"].start(t)
				kills[0]++
			case what < 8: // one server is lost: it dies, or it hangs
				alive := servers(t, server)
				for pid := range alive {
					// A frozen server answers nothing and sends no
					// heartbeat, and it is still running. Nothing but
					// the autoscaler will ever stop it.
					if rng.IntN(2) == 0 {
						_ = syscall.Kill(pid, syscall.SIGSTOP)
						frozen++
					} else {
						_ = syscall.Kill(pid, syscall.SIGKILL)
						kills[1]++
					}
					break
				}
			default: // the gateway dies and is started again
				programs["gateway"].kill()
				time.Sleep(rng.N(1500 * time.Millisecond))
				programs["gateway"].start(t)
				kills[2]++
			}
		}
	}()

	// The work: waves of agents with silences between them, some long
	// enough for every server to be stopped and some not.
	var sent, whole atomic.Int64
	rng := rand.New(rand.NewPCG(seed, 2))
	waves := 0
	for time.Since(began) < length {
		waves++
		var wave sync.WaitGroup
		for a := range 1 + rng.IntN(10) {
			name := fmt.Sprintf("wave-%d-agent-%d", waves, a)
			turns, size, reply := 1+rng.IntN(4), 3000+rng.IntN(5000), 20+rng.IntN(60)
			pause := rng.N(time.Second)
			wave.Add(1)
			go func() {
				defer wave.Done()
				messages := []byte("[")
				for turn := range turns {
					messages = ask(messages, name, size+turn*1000)
					sent.Add(1)
					got, err := chat(gateway, messages, reply)
					if err != nil || got.tokens != reply {
						return // the gateway or a server was killed under it
					}
					whole.Add(1)
					messages = append(messages, fmt.Sprintf(`,{"role":"assistant","content":%q}`, got.text)...)
					time.Sleep(pause)
				}
			}()
		}
		wave.Wait()
		time.Sleep(rng.N(12 * time.Second))
	}

	// The work is over and nothing more is killed. Both programs are
	// put back in case the last disturbance left one down.
	close(done)
	<-disturbed
	for _, p := range programs {
		p.start(t)
	}
	// The autoscaler must still do its job: with nothing killed any
	// more, an agent's request is answered whole, on a server started
	// for it if none is left.
	//
	// It is given 45 seconds. If the last disturbance froze every server
	// that was on, each has to be given up on and stopped before another
	// is started: 10 seconds with one server frozen and 14 to 18 with
	// two, as measured, and three were not reached.
	answered := false
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline) && !answered; time.Sleep(200 * time.Millisecond) {
		got, err := chat(gateway, ask([]byte("["), "the-last-agent", 3000), 20)
		answered = err == nil && got.tokens == 20
	}
	limit := soakActive + soakQuiet + soakDeadline + soakGiveUp + 20*time.Second
	stopped := false
	for deadline := time.Now().Add(limit); time.Now().Before(deadline) && !stopped; time.Sleep(200 * time.Millisecond) {
		stopped = len(servers(t, server)) == 0 && len(recorded(pool)) == 0
	}
	<-counted

	mu.Lock()
	defer mu.Unlock()
	t.Logf("%v of work in %d waves: %d requests sent, %d answered whole", time.Since(began).Round(time.Second), waves, sent.Load(), whole.Load())
	t.Logf("killed: the autoscaler %d times, a server %d times, the gateway %d times; a server frozen %d times", kills[0], kills[1], kills[2], frozen)
	t.Logf("server processes seen: %d in all, %d at most at once (over the limit in %d counts); the longest one ran with no record: %v", len(everSeen), most, over, longest.Round(100*time.Millisecond))
	for _, line := range trouble {
		t.Error(line)
	}
	if !answered {
		t.Error("45s after the last kill, with the autoscaler and the gateway running, no request had been answered whole")
	}
	if !stopped {
		t.Errorf("%v after the work ended, server processes %v were still running and the autoscaler had records for %v", limit, servers(t, server), recorded(pool))
	}
	if len(everSeen) == 0 || kills[0] == 0 {
		t.Errorf("the run was too short to show anything: %d servers seen, the autoscaler killed %d times", len(everSeen), kills[0])
	}
}

// program is one of the two programs that are killed and started again.
type program struct {
	bin, log string
	args     []string
	mu       sync.Mutex
	cmd      *exec.Cmd
}

// start runs the program unless it is running, adding to its log.
func (p *program) start(t *testing.T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		return
	}
	log, err := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Error(err)
		return
	}
	defer func() { _ = log.Close() }()
	cmd := exec.Command(p.bin, p.args...)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Errorf("starting %s: %v", p.bin, err)
		return
	}
	p.cmd = cmd
}

// kill ends the program with kill -9, which gives it no chance to tidy up.
func (p *program) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil {
		return
	}
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	p.cmd = nil
}

// servers lists the running processes of this test's own fake server
// program, by process number, with the name each was given. A process
// that has ended and not yet been collected by its parent is not running.
func servers(t *testing.T, path string) map[int]string {
	out, err := exec.Command("ps", "-ww", "-eo", "pid=,stat=,command=").Output()
	if err != nil {
		t.Errorf("ps: %v", err)
		return nil
	}
	found := map[int]string{}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] != path || strings.HasPrefix(fields[1], "Z") {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		found[pid] = "unnamed"
		for i, f := range fields {
			if f == "-id" && i+1 < len(fields) {
				found[pid] = fields[i+1]
			}
		}
	}
	return found
}

// recorded is the process numbers the autoscaler has written down.
func recorded(pool string) map[int]bool {
	known := map[int]bool{}
	records, _ := filepath.Glob(filepath.Join(pool, "*.pid"))
	for _, r := range records {
		text, _ := os.ReadFile(r)
		number, _, _ := strings.Cut(string(text), "\n")
		if pid, err := strconv.Atoi(strings.TrimSpace(number)); err == nil {
			known[pid] = true
		}
	}
	return known
}
