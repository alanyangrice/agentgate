package failure

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
	clouds "github.com/alanyangrice/agentgate/internal/link"
)

// twoClouds is one gateway with two model servers beside it and two in
// another cloud. The two far ones and the gateway reach each other only
// through a link, in both directions: the gateway's requests go through it,
// and so do the servers' heartbeats. Every server puts itself on the
// gateway's list. The far servers turn themselves off when no gateway has
// taken a heartbeat of theirs for stopAfter.
//
// The gateway keeps its usual limits on a server's silence, 2 minutes
// before a reply begins and 30 seconds in the middle of one. They are far
// longer than the test waits, so they cannot be what moves a request.
func twoClouds(t *testing.T, dropAfter, stopAfter time.Duration) (c *cluster, between *clouds.Link, far []*process) {
	t.Helper()
	listen := freeAddr(t)
	c = &cluster{t: t, dir: t.TempDir(), url: "http://" + listen}
	t.Cleanup(c.stop)
	config := fmt.Sprintf(`listen: %q
sources:
  - {name: laptop, priority: interactive, key: %s}
models: [fake-model]
admission: {reply_reserve_tokens: 100, headroom: 0.1}
registration: {key: %s, drop_after: %s}
`, listen, laptopKey, serverKey, dropAfter)
	path := filepath.Join(c.dir, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c.gateway = c.run("gateway", "gateway", "-config", path)
	c.gateway.url = c.url

	between = clouds.New(0)
	t.Cleanup(between.Close)
	toGateway, err := between.Forward("127.0.0.1:0", listen)
	if err != nil {
		t.Fatal(err)
	}
	server := func(name, cloud, register string, through bool, more ...string) *process {
		addr := freeAddr(t)
		reached := addr
		if through {
			if reached, err = between.Forward("127.0.0.1:0", addr); err != nil {
				t.Fatal(err)
			}
		}
		args := append([]string{"-addr", addr, "-tokens-per-second", "0", "-cache-tokens", "200000", "-slots", "2",
			"-id", name, "-cloud", cloud, "-url", "http://" + reached, "-register", register, "-server-key", serverKey, "-heartbeat", "100ms"}, more...)
		p := c.run(name, "fakeserver", args...)
		p.url = "http://" + addr // the test itself talks to every server directly
		return p
	}
	for i := range 2 {
		c.fakes = append(c.fakes, server(fmt.Sprintf("aws-%d", i+1), "aws", c.url, false))
	}
	for i := range 2 {
		p := server(fmt.Sprintf("azure-%d", i+1), "azure", "http://"+toGateway, true, "-stop-after-silence", stopAfter.String())
		far = append(far, p)
		t.Cleanup(func() {
			_ = p.cmd.Process.Signal(syscall.SIGKILL)
			_ = p.cmd.Wait()
		})
	}
	c.eventually("all four model servers are on the gateway's list", func() bool {
		snap, err := c.line()
		return err == nil && len(snap.Servers) == 4
	})
	return c, between, far
}

// Scenario 22. Model servers run in two clouds, and the link between the
// clouds breaks under load. Nothing is closed by it: every connection
// through the link stays open and nothing more arrives, in either
// direction. The servers in the far cloud keep running.
//
// What must hold: no client sees an error. The replies that were streaming
// from the far cloud are carried on by the servers beside the gateway, and
// the requests that were waiting are answered there too. That happens when
// the far servers' heartbeats are found stopped, a few seconds after the
// cut, and not after the gateway's long limits on silence. The far servers
// are dropped from the list, and they turn themselves off, because nobody
// can reach them to stop them.
func TestLinkBetweenTwoCloudsBreaksUnderLoad(t *testing.T) {
	const (
		replyTokens = 300 // 3 seconds
		dropAfter   = time.Second
		stopAfter   = 3 * time.Second
	)
	c, between, far := twoClouds(t, dropAfter, stopAfter)
	slow := fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100}
	c.behaveAll(slow)
	for _, p := range far {
		c.behave(p, slow)
	}
	t.Log("12 clients ask: 8 replies stream, 4 of them from the far cloud, and 4 requests wait in line")
	replies := c.chatAll(context.Background(), 12, laptopKey, "hello")
	c.eventually("four replies are streaming from the far cloud and four requests wait", func() bool {
		snap, err := c.line()
		return err == nil && snap.Waiting == 4 &&
			c.stats(far[0]).InFlight == 2 && c.stats(far[1]).InFlight == 2 &&
			c.counted("gateway_time_to_first_token_seconds_count") == 8
	})

	between.Cut()
	cut := time.Now()
	t.Log("the link between the clouds is cut")

	slowest := time.Duration(0)
	for _, r := range c.collect(replies, 12, 25*time.Second) {
		t.Logf("a client saw: %v", r)
		if !r.whole(replyTokens) {
			t.Errorf("a client did not get a whole reply after the link broke: %v", r)
		}
		slowest = max(slowest, r.took)
	}
	t.Logf("every reply had ended %v after the cut; the slowest took %v", time.Since(cut).Round(100*time.Millisecond), slowest.Round(100*time.Millisecond))
	// The limit on silence in mid-reply is 30 s here. A reply that ended
	// well before that was moved because the heartbeats stopped.
	if slowest > 20*time.Second {
		t.Errorf("the slowest reply took %v, want every reply moved within a few times the %v after which a silent server is dropped", slowest, dropAfter)
	}
	c.eventually("the gateway lists only the two servers beside it", func() bool {
		snap, err := c.line()
		if err != nil || len(snap.Servers) != 2 {
			return false
		}
		for _, s := range snap.Servers {
			if !strings.HasPrefix(string(s.ID), "aws-") {
				return false
			}
		}
		return true
	})
	if log, _ := os.ReadFile(filepath.Join(c.dir, "gateway.log")); !strings.Contains(string(log), "its heartbeats stopped and it sent nothing") {
		t.Error("the gateway's log does not say that it gave up on a server because its heartbeats stopped")
	}
	c.eventually("the cut-off servers have turned themselves off", func() bool {
		for _, p := range far {
			if get(p.url+"/health", "", nil) == nil {
				return false
			}
		}
		return true
	})
	t.Logf("the cut-off servers had turned themselves off %v after the cut", time.Since(cut).Round(100*time.Millisecond))
	c.wantNothingHeld()
}
