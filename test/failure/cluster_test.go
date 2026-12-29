// Package failure breaks a running gateway and its model servers on
// purpose and checks what a client and an operator can still observe.
//
// Unlike test/e2e, everything here is a real program: the gateway and the
// fake model servers are built once and run as separate processes, so a
// test can kill one with SIGKILL, which is the one failure that cannot be
// staged inside a single process. Each test is one scenario from
// docs/failures/predictions.md and logs what it does step by step. Run one
// with:
//
//	go test ./test/failure -run TestModelServerKilledUnderLoad -v
package failure

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/frontdoor"
	"github.com/alanyangrice/agentgate/internal/openai"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/redis/go-redis/v9"
)

const (
	laptopKey = "test-laptop-key"
	swarmKey  = "test-swarm-key"
)

// bin is the folder holding the two programs under test.
var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gateway-failure-")
	if err != nil {
		panic(err)
	}
	// Built with the race detector, so a data race that only shows under
	// real load is caught too (see cluster.stop).
	build := exec.Command("go", "build", "-race", "-o", dir+"/", "../../cmd/...")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the programs: %v\n%s", err, out)
		os.Exit(1)
	}
	bin = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// setup says what cluster a scenario runs on. Zero values take the
// defaults in start.
type setup struct {
	servers int // model servers
	slots   int // requests each server runs at once
	// serverMemory is how many tokens each model server can really hold.
	// 0 means no limit.
	serverMemory int
	// gatewayBelieves is how many tokens the gateway is told each server
	// holds. It defaults to the truth.
	gatewayBelieves int
	// replyReserve is the gateway's guess of a reply's length.
	replyReserve int
	// interactiveSlots is how many slots, across all servers, background
	// sources never take.
	interactiveSlots int
	// redis is the address of a Redis for the gateway to record its slots
	// and dead letters in. Empty means the gateway runs with no Redis.
	redis string
	// leaseSeconds is how long a crashed gateway's slots stay held in
	// Redis.
	leaseSeconds int
	// gateways is how many gateways run. With 2, a front door stands
	// before both and clients talk to that, and the model servers put
	// themselves on both gateways' lists with heartbeats in place of being
	// named in the config file.
	gateways int
	// silenceLimit is how long a model server may send nothing during a
	// reply before the gateway counts it as failed, both before the reply
	// begins and in the middle of it. 0 takes the gateway's own defaults,
	// which are far longer than a test.
	silenceLimit time.Duration
	// readingLimit, if set, is how long a model server may send nothing
	// before its reply begins, when it may be reading a long prompt.
	// silenceLimit then covers only silence in the middle of a reply.
	readingLimit time.Duration
}

// cluster is one gateway in front of some fake model servers, each a
// separate process.
type cluster struct {
	t       *testing.T
	dir     string
	url     string // where clients send requests: the gateway, or the front door when there is one
	gateway *process
	fakes   []*process
	// Only with two gateways: the second gateway and the front door.
	// gateway is then the first one, which the front door prefers.
	second, door *process
}

// at is the same cluster with clients talking to another address, such as
// one gateway directly when there is a front door.
func (c *cluster) at(p *process) *cluster {
	direct := *c
	direct.url = p.url
	return &direct
}

type process struct {
	name string
	cmd  *exec.Cmd
	url  string
	args []string
}

// start runs the model servers and the gateway and waits until they
// answer.
func start(t *testing.T, s setup) *cluster {
	t.Helper()
	if s.servers == 0 {
		s.servers = 2
	}
	if s.slots == 0 {
		s.slots = 2
	}
	if s.gatewayBelieves == 0 {
		s.gatewayBelieves = max(s.serverMemory, 200_000)
	}
	if s.replyReserve == 0 {
		s.replyReserve = 100
	}
	listen := freeAddr(t)
	c := &cluster{t: t, dir: t.TempDir(), url: "http://" + listen}
	t.Cleanup(c.stop)

	config := fmt.Sprintf(`listen: %q
sources:
  - {name: laptop, priority: interactive, key: %s}
  - {name: swarm, priority: background, key: %s}
models: [fake-model]
admission: {reply_reserve_tokens: %d, headroom: 0.1, interactive_slots: %d}
`, listen, laptopKey, swarmKey, s.replyReserve, s.interactiveSlots)
	if s.redis != "" {
		config += fmt.Sprintf("redis: {url: %q, lease_ttl_seconds: %d}\n", s.redis, s.leaseSeconds)
	}
	switch {
	case s.readingLimit > 0:
		config += fmt.Sprintf("upstream: {idle_timeout: %s, stall_timeout: %s}\n", s.readingLimit, s.silenceLimit)
	case s.silenceLimit > 0:
		config += fmt.Sprintf("upstream: {idle_timeout: %s}\n", s.silenceLimit)
	}
	if s.gateways == 2 {
		c.startTwo(s, config, listen)
		return c
	}
	config += "servers:\n"
	for i := range s.servers {
		addr := freeAddr(t)
		fake := c.run(fmt.Sprintf("fake-%d", i+1), "fakeserver", "-addr", addr, "-tokens-per-second", "0",
			"-cache-tokens", fmt.Sprint(s.serverMemory))
		fake.url = "http://" + addr
		c.fakes = append(c.fakes, fake)
		config += fmt.Sprintf("  - {id: fake-%d, url: %s, slots: %d, cache_tokens: %d}\n", i+1, fake.url, s.slots, s.gatewayBelieves)
	}
	path := filepath.Join(c.dir, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c.gateway = c.run("gateway", "gateway", "-config", path)
	c.gateway.url = c.url

	for _, fake := range c.fakes {
		c.eventually("the model server "+fake.name+" answers", func() bool { return get(fake.url+"/health", "", nil) == nil })
	}
	c.eventually("the gateway answers", func() bool { return get(c.url+"/healthz", "", nil) == nil })
	return c
}

// These are quick, so that a scenario does not spend seconds waiting for a
// gateway to be taken out of use or let back in. The front door checks each
// gateway every 100 ms, gives up on one after 2 failed checks and uses it
// again after 3 good ones.
const (
	checkEvery = 100 * time.Millisecond
	serverKey  = "test-server-key"
)

// startTwo runs two gateways with the same config, a front door before
// them, and model servers that register with both gateways.
func (c *cluster) startTwo(s setup, config, listen string) {
	c.t.Helper()
	config += fmt.Sprintf("registration: {key: %s, drop_after: 1s}\n", serverKey)
	urls := []string{"http://" + listen, "http://" + freeAddr(c.t)}
	for i, url := range urls {
		name := []string{"gateway", "gateway-2"}[i]
		path := filepath.Join(c.dir, name+".yaml")
		own := strings.Replace(config, fmt.Sprintf("listen: %q", listen), fmt.Sprintf("listen: %q", strings.TrimPrefix(url, "http://")), 1)
		if err := os.WriteFile(path, []byte(own), 0o600); err != nil {
			c.t.Fatal(err)
		}
		p := c.run(name, "gateway", "-config", path)
		p.url = url
		if i == 0 {
			c.gateway = p
		} else {
			c.second = p
		}
	}
	for i := range s.servers {
		addr := freeAddr(c.t)
		fake := c.run(fmt.Sprintf("fake-%d", i+1), "fakeserver", "-addr", addr, "-tokens-per-second", "0",
			"-cache-tokens", fmt.Sprint(s.gatewayBelieves), "-id", fmt.Sprintf("fake-%d", i+1), "-url", "http://"+addr,
			"-slots", fmt.Sprint(s.slots), "-register", strings.Join(urls, ","), "-server-key", serverKey, "-heartbeat", "100ms")
		fake.url = "http://" + addr
		c.fakes = append(c.fakes, fake)
	}
	doorAddr := freeAddr(c.t)
	c.door = c.run("frontdoor", "frontdoor", "-listen", doorAddr, "-gateways", strings.Join(urls, ","),
		"-check-every", checkEvery.String(), "-fall", "2", "-rise", "3", "-give-up", "10")
	c.door.url = "http://" + doorAddr
	c.url = c.door.url

	c.eventually("the front door answers", func() bool { return get(c.url+"/frontdoor/status", "", nil) == nil })
	for _, g := range []*process{c.gateway, c.second} {
		c.eventually("every model server is on the list of "+g.name, func() bool {
			snap, err := c.at(g).line()
			return err == nil && len(snap.Servers) == s.servers
		})
	}
}

// run starts one of the programs. Its log goes to a file named after it.
func (c *cluster) run(name, program string, args ...string) *process {
	c.t.Helper()
	log, err := os.OpenFile(filepath.Join(c.dir, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	p := &process{name: name, cmd: exec.Command(filepath.Join(bin, program), args...), args: args}
	p.cmd.Stderr = log
	if err := p.cmd.Start(); err != nil {
		c.t.Fatalf("starting %s: %v", name, err)
	}
	return p
}

// kill ends a process the way a crash or a pulled plug does: at once, with
// no chance to clean up.
func (c *cluster) kill(p *process) {
	c.t.Helper()
	c.t.Logf("kill -9 %s", p.name)
	_ = p.cmd.Process.Signal(syscall.SIGKILL)
	_ = p.cmd.Wait()
}

// tellToStop asks a process to stop the way a supervisor does before a
// planned restart (SIGTERM). The process chooses when it ends.
func (c *cluster) tellToStop(p *process) {
	c.t.Helper()
	c.t.Logf("tell %s to stop (kill -TERM)", p.name)
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
}

// wantExit waits for a process that was told to stop to end by itself.
func (c *cluster) wantExit(p *process, limit time.Duration) {
	c.t.Helper()
	done := make(chan struct{})
	go func() { _ = p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		c.t.Errorf("%s was told to stop and is still running after %v", p.name, limit)
	}
}

// restartGateway starts a new gateway on the old one's address, as a
// process supervisor would after a crash.
func (c *cluster) restartGateway() {
	c.t.Helper()
	c.t.Log("start the gateway again")
	url := c.gateway.url
	c.gateway = c.run("gateway", "gateway", c.gateway.args...)
	c.gateway.url = url
	c.eventually("the restarted gateway answers", func() bool { return get(url+"/healthz", "", nil) == nil })
}

// freeze stops a process where it stands, without ending it: its
// connections stay open and it answers nothing. thaw lets it run on.
func (c *cluster) freeze(p *process) {
	c.t.Helper()
	c.t.Logf("freeze %s (kill -STOP)", p.name)
	_ = p.cmd.Process.Signal(syscall.SIGSTOP)
}

func (c *cluster) thaw(p *process) {
	c.t.Helper()
	c.t.Logf("let %s run on (kill -CONT)", p.name)
	_ = p.cmd.Process.Signal(syscall.SIGCONT)
}

// inUse is the gateway the front door sends new requests to now.
func (c *cluster) inUse() string {
	c.t.Helper()
	var s frontdoor.Status
	if err := get(c.door.url+"/frontdoor/status", "", &s); err != nil {
		c.t.Fatalf("reading the front door's status: %v", err)
	}
	return s.InUse
}

// stop ends every process and fails the test if any of them reported a
// data race. After a failed test it shows the end of the gateway's log.
func (c *cluster) stop() {
	for _, p := range append(c.fakes, c.gateway, c.second, c.door) {
		if p != nil {
			_ = p.cmd.Process.Signal(syscall.SIGKILL)
			_ = p.cmd.Wait()
			if log, _ := os.ReadFile(filepath.Join(c.dir, p.name+".log")); bytes.Contains(log, []byte("DATA RACE")) {
				c.t.Errorf("%s reported a data race:\n%s", p.name, log)
			}
		}
	}
	if c.t.Failed() {
		log, _ := os.ReadFile(filepath.Join(c.dir, "gateway.log"))
		lines := strings.Split(strings.TrimSpace(string(log)), "\n")
		c.t.Logf("end of the gateway log:\n%s", strings.Join(lines[max(0, len(lines)-15):], "\n"))
	}
}

// logged returns the lines of the gateway's log that contain all of the
// given texts. The log is what an operator has to go on afterwards.
func (c *cluster) logged(texts ...string) []string {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "gateway.log"))
	var lines []string
next:
	for _, line := range strings.Split(string(raw), "\n") {
		for _, text := range texts {
			if !strings.Contains(line, text) {
				continue next
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// behave changes how one model server answers from now on.
func (c *cluster) behave(fake *process, b fakeserver.Behavior) {
	c.t.Helper()
	body, _ := json.Marshal(b)
	req, _ := http.NewRequest(http.MethodPut, fake.url+"/fake/behavior", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("changing the behaviour of %s: %v", fake.name, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		c.t.Fatalf("changing the behaviour of %s: %s", fake.name, resp.Status)
	}
}

// behaveAll is behave for every model server.
func (c *cluster) behaveAll(b fakeserver.Behavior) {
	c.t.Helper()
	for _, fake := range c.fakes {
		c.behave(fake, b)
	}
}

// behaveLiving is behaveAll for the model servers that have not been
// killed.
func (c *cluster) behaveLiving(b fakeserver.Behavior) {
	c.t.Helper()
	for _, fake := range c.fakes {
		if fake.cmd.ProcessState == nil {
			c.behave(fake, b)
		}
	}
}

// stats is what one model server says has happened to its requests.
func (c *cluster) stats(fake *process) fakeserver.Stats {
	c.t.Helper()
	var s fakeserver.Stats
	if err := get(fake.url+"/fake/stats", "", &s); err != nil {
		c.t.Fatalf("reading the stats of %s: %v", fake.name, err)
	}
	return s
}

// line is the waiting line's state, from the gateway's debug endpoint.
func (c *cluster) line() (admission.Snapshot, error) {
	var snap admission.Snapshot
	err := get(c.url+"/debug/admission", laptopKey, &snap)
	return snap, err
}

// wantNothingHeld checks that no gateway holds a slot or tokens, nobody is
// waiting, and no model server is still working on anything.
func (c *cluster) wantNothingHeld() {
	c.t.Helper()
	c.eventually("no slot is held, nobody waits and every model server is idle", func() bool {
		for _, g := range []*process{c.gateway, c.second} {
			if g == nil || g.cmd.ProcessState != nil {
				continue // there is no second gateway, or this one was killed
			}
			snap, err := c.at(g).line()
			if err != nil || snap.Waiting != 0 {
				return false
			}
			for _, u := range snap.Servers {
				if u.SlotsInUse != 0 || u.TokensReserved != 0 {
					return false
				}
			}
		}
		for _, fake := range c.fakes {
			if fake.cmd.ProcessState != nil {
				continue // killed earlier in the test
			}
			if s := c.stats(fake); s.InFlight != 0 || s.TokensHeld != 0 {
				return false
			}
		}
		return true
	})
}

// watchServers notes, until the returned function is called, the most
// replies any one model server was generating at the same moment. It asks
// each server every few milliseconds, which is often enough for replies
// that last a second or more.
func (c *cluster) watchServers() (most func() int) {
	stop, done, peak := make(chan struct{}), make(chan struct{}), 0
	go func() {
		defer close(done)
		for {
			for _, fake := range c.fakes {
				var s fakeserver.Stats
				if get(fake.url+"/fake/stats", "", &s) == nil {
					peak = max(peak, s.InFlight)
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return func() int { close(stop); <-done; return peak }
}

// counted reads a counter from the gateway's /metrics page: the sum of
// every line of that metric whose labels include all of the given ones.
func (c *cluster) counted(metric string, labels ...string) int {
	c.t.Helper()
	resp, err := http.Get(c.url + "/metrics")
	if err != nil {
		c.t.Fatalf("reading /metrics: %v", err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	total := 0
lines:
	for _, l := range strings.Split(string(page), "\n") {
		if !strings.HasPrefix(l, metric+"{") {
			continue
		}
		for _, label := range labels {
			if !strings.Contains(l, label) {
				continue lines
			}
		}
		var n int
		_, _ = fmt.Sscan(l[strings.LastIndex(l, " ")+1:], &n)
		total += n
	}
	return total
}

func (c *cluster) eventually(what string, ok func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			c.t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// reply is everything a client saw of one streamed chat request.
type reply struct {
	id      string        // the gateway's X-Request-Id for the request
	via     string        // the gateway that answered, as the front door reports it
	status  int           // the HTTP status, or 0 if no reply began
	text    string        // all reply text, in order
	done    bool          // the stream ended with [DONE]
	failure *openai.Error // an error body or an error event, if one came
	err     error         // why the connection ended, if not cleanly
	took    time.Duration
	// What arrived of a tool call: every ID the pieces carried, and the
	// argument fragments joined. A whole call has one ID and arguments
	// that are JSON.
	callIDs   []string
	arguments string
}

// whole reports whether the client got a complete reply of n tokens.
func (r reply) whole(n int) bool {
	return r.status == http.StatusOK && r.done && r.failure == nil && r.text == fakeserver.Reply(n)
}

// failedCleanly reports whether the client was plainly told the request
// failed: an error status with an error body, or an error event in a
// stream that then ends without [DONE].
func (r reply) failedCleanly() bool {
	return r.failure != nil && !r.done
}

// wholeCall reports whether the client got the fake server's tool call
// once and complete.
func (r reply) wholeCall() bool {
	return len(r.callIDs) == 1 && r.callIDs[0] == fakeserver.ToolCallID && r.arguments == fakeserver.ToolCallArguments
}

func (r reply) String() string {
	call := ""
	if len(r.callIDs) > 0 || r.arguments != "" {
		call = fmt.Sprintf(" a tool call with IDs %v and arguments %s,", r.callIDs, r.arguments)
	}
	return fmt.Sprintf("status %d, %d bytes of text,%s done=%v, failure=%+v, err=%v, after %v",
		r.status, len(r.text), call, r.done, r.failure, r.err, r.took.Round(time.Millisecond))
}

// chat sends one streamed chat request through the gateway and reads the
// reply to its end. prompt is the user's message.
func (c *cluster) chat(ctx context.Context, key, prompt string) reply {
	return c.ask(ctx, key, prompt, 0)
}

// ask is chat with the client's own cap on the reply length. 0 sets none.
func (c *cluster) ask(ctx context.Context, key, prompt string, maxTokens int) reply {
	start := time.Now()
	r := c.readChat(ctx, key, prompt, maxTokens)
	r.took = time.Since(start)
	return r
}

func (c *cluster) readChat(ctx context.Context, key, prompt string, maxTokens int) (r reply) {
	request := map[string]any{
		"model": "fake-model", "stream": true,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	}
	if maxTokens > 0 {
		request["max_tokens"] = maxTokens
	}
	body, _ := json.Marshal(request)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.err = err
		return r
	}
	defer resp.Body.Close()
	r.status, r.id, r.via = resp.StatusCode, resp.Header.Get("X-Request-Id"), resp.Header.Get("X-Gateway")
	if resp.StatusCode != http.StatusOK {
		var failed openai.ErrorBody
		if json.NewDecoder(resp.Body).Decode(&failed) == nil && failed.Error.Type != "" {
			r.failure = &failed.Error
		}
		return r
	}
	events := openai.NewEventReader(resp.Body)
	for {
		data, err := events.Next()
		if err != nil {
			if err != io.EOF {
				r.err = err
			}
			return r
		}
		if string(data) == openai.Done {
			r.done = true
			continue
		}
		var failed openai.ErrorBody
		if json.Unmarshal(data, &failed) == nil && failed.Error.Type != "" {
			r.failure = &failed.Error
			continue
		}
		var chunk openai.Chunk
		if json.Unmarshal(data, &chunk) != nil || len(chunk.Choices) == 0 || chunk.Choices[0].Delta == nil {
			continue
		}
		delta := chunk.Choices[0].Delta
		r.text += delta.Content
		var pieces []struct {
			ID       string `json:"id"`
			Function struct {
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		_ = json.Unmarshal(delta.ToolCalls, &pieces)
		for _, p := range pieces {
			if p.ID != "" {
				r.callIDs = append(r.callIDs, p.ID)
			}
			r.arguments += p.Function.Arguments
		}
	}
}

// chatAll sends n requests at once and returns a channel that delivers
// each reply as it ends. Each prompt starts with its own number, so no
// request finds another one's prompt in a server's cache.
func (c *cluster) chatAll(ctx context.Context, n int, key, prompt string) <-chan reply {
	replies := make(chan reply, n)
	for i := range n {
		go func() { replies <- c.chat(ctx, key, fmt.Sprintf("%d %s", i, prompt)) }()
	}
	return replies
}

// collect waits for n replies. A reply that has not ended by the limit is
// the hung request this project exists to prevent, so the test stops.
func (c *cluster) collect(replies <-chan reply, n int, limit time.Duration) []reply {
	c.t.Helper()
	var all []reply
	timeout := time.After(limit)
	for len(all) < n {
		select {
		case r := <-replies:
			all = append(all, r)
		case <-timeout:
			c.t.Fatalf("%d of %d requests were still hanging after %v", n-len(all), n, limit)
		}
	}
	return all
}

// get fetches a URL and decodes its JSON body into v, if v is not nil.
func get(url, key string, v any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", url, resp.Status)
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// givenOut is every port freeAddr has returned in this run of the tests.
var givenOut sync.Map

// freeAddr returns an address on this machine that nothing is listening
// on, for a program the test is about to start.
//
// The port is not found by listening on port 0. A port found that way
// comes from the range the kernel hands out by itself, and in the moment
// between closing it here and the program binding it, the kernel can hand
// it to someone else: these tests run beside other packages' tests, which
// open listeners all the time. The program then stops with "address
// already in use" and the test times out waiting for it. So the port is
// drawn from below that range, where only an explicit choice lands. The
// scripts use ports around 18000, 19000, 28000 and 29000, which are left
// out.
//
// No port is given out twice. The program it is for has not bound it yet
// when the next one is asked for, so listening would find it free again.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 200 {
		port := 20000 + rand.IntN(7000)
		if _, given := givenOut.LoadOrStore(port, true); given {
			continue
		}
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		_ = l.Close()
		return addr
	}
	t.Fatal("found no free port between 20000 and 26999")
	return ""
}

// redisDB is the numbered database of the test Redis this package's
// gateways use, so they do not disturb other packages' tests (see
// redistest.ClientDB).
const redisDB = 3

// testRedis returns the address of the test Redis and a client for this
// package's database, emptied. Without REDIS_URL the test is skipped, and
// in CI it fails instead, as in package redistest.
func testRedis(t *testing.T) (addr string, client *redis.Client) {
	t.Helper()
	client = redistest.ClientDB(t, redisDB)
	return client.Options().Addr, client
}

// slotsInRedis is how many slots the gateways have recorded in Redis, as
// "redis-cli HGETALL gateway:slots" shows them.
func slotsInRedis(t *testing.T, rdb *redis.Client) int {
	t.Helper()
	lists, err := rdb.HGetAll(context.Background(), "gateway:slots").Result()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, list := range lists {
		var gateway struct {
			Held []json.RawMessage `json:"held"`
		}
		// A gateway that holds nothing is written with {} for its list,
		// which does not decode as a list. That counts as no slots.
		_ = json.Unmarshal([]byte(list), &gateway)
		n += len(gateway.Held)
	}
	return n
}

// link is a connection to Redis that a test can cut, freeze and restore.
// The gateway is given the link's address and never talks to Redis
// directly. Cutting the link looks to it like Redis stopping, and freezing
// it looks like a Redis that is up and has stopped answering, without the
// test having to stop a Redis that other tests are using.
type link struct {
	t      *testing.T
	target string
	addr   string

	mu     sync.Mutex
	listen net.Listener  // nil while the link is cut
	conns  []net.Conn    // every connection open through the link
	thawed chan struct{} // closed unless the link is frozen
}

// linkTo opens a link to the Redis at target and returns it with the URL
// a gateway should use.
func linkTo(t *testing.T, target string) (*link, string) {
	t.Helper()
	l := &link{t: t, target: target, addr: freeAddr(t)}
	l.restore()
	t.Cleanup(l.cut)
	return l, fmt.Sprintf("redis://%s/%d", l.addr, redisDB)
}

// restore starts passing connections through, as a Redis that has just
// started would: connections from before are gone.
func (l *link) restore() {
	l.t.Helper()
	l.cut()
	listen, err := net.Listen("tcp", l.addr)
	if err != nil {
		l.t.Fatal(err)
	}
	thawed := make(chan struct{})
	close(thawed)
	l.mu.Lock()
	l.listen, l.thawed = listen, thawed
	l.mu.Unlock()
	go func() {
		for {
			in, err := listen.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", l.target)
			if err != nil {
				_ = in.Close()
				continue
			}
			l.mu.Lock()
			if l.listen != listen { // cut while this connection was being set up
				l.mu.Unlock()
				_ = in.Close()
				_ = out.Close()
				continue
			}
			l.conns = append(l.conns, in, out)
			l.mu.Unlock()
			go l.pass(out, in)
			go l.pass(in, out)
		}
	}()
}

// pass copies what arrives on from to to, and holds it back while the link
// is frozen.
func (l *link) pass(to, from net.Conn) {
	defer func() { _ = to.Close() }()
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		l.mu.Lock()
		thawed := l.thawed
		l.mu.Unlock()
		<-thawed
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// cut closes every connection and refuses new ones.
func (l *link) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listen == nil {
		return
	}
	_ = l.listen.Close()
	l.listen = nil
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
	select {
	case <-l.thawed:
	default:
		close(l.thawed) // let what was held back run into the closed connections
	}
}

// freeze keeps every connection open, still accepts new ones, and passes
// nothing on in either direction.
func (l *link) freeze() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.thawed = make(chan struct{})
}
