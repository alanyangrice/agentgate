package failure

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
)

// Scenario 1. A model server dies while replies are streaming from it and
// more requests are waiting in line.
//
// What must hold: no client is left hanging. Each one either gets its
// whole reply or is plainly told the request failed, and never a cut-off
// reply that looks complete. Afterwards the gateway holds nothing.
func TestModelServerKilledUnderLoad(t *testing.T) {
	const replyTokens = 300
	c := start(t, setup{servers: 2, slots: 2})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100}) // 3 seconds a reply

	t.Log("6 clients ask at once: 4 fill both slots of both servers, 2 wait in line")
	replies := c.chatAll(context.Background(), 6, laptopKey, "hello")
	c.eventually("four replies have started to reach their clients and two requests wait", func() bool {
		snap, err := c.line()
		return err == nil && snap.Waiting == 2 && c.counted("gateway_time_to_first_token_seconds_count") == 4
	})

	c.kill(c.fakes[0])

	whole, failed := 0, 0
	for _, r := range c.collect(replies, 6, 15*time.Second) {
		t.Logf("a client saw: %v", r)
		switch {
		case r.whole(replyTokens):
			whole++
		case r.failedCleanly():
			failed++
		default:
			t.Errorf("a client got neither a whole reply nor a clear failure: %v", r)
		}
	}
	t.Logf("%d whole replies, %d clear failures", whole, failed)
	if whole < 2 {
		t.Errorf("%d whole replies, want at least the 2 that were streaming from the server that lived", whole)
	}
	if failed < 2 {
		t.Errorf("%d clear failures, want at least the 2 replies that were cut after their text had begun", failed)
	}
	c.wantNothingHeld()
}

// Scenario 2. The gateway itself is killed while replies are streaming
// and requests are waiting, then started again.
//
// What must hold: the model servers stop generating for clients that can
// no longer be reached, and the restarted gateway holds no slot from
// before the crash and serves again.
func TestGatewayKilledUnderLoad(t *testing.T) {
	c := start(t, setup{servers: 2, slots: 2})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 100}) // far longer than the test

	t.Log("6 clients ask at once: 4 fill every slot, 2 wait in line")
	replies := c.chatAll(context.Background(), 6, laptopKey, "hello")
	c.eventually("both servers are generating two replies each and two requests wait", func() bool {
		snap, err := c.line()
		return err == nil && snap.Waiting == 2 && c.stats(c.fakes[0]).InFlight == 2 && c.stats(c.fakes[1]).InFlight == 2
	})

	c.kill(c.gateway)

	for _, r := range c.collect(replies, 6, 15*time.Second) {
		t.Logf("a client saw: %v", r)
		if r.done {
			t.Errorf("a client was told its reply was complete: %v", r)
		}
	}
	c.eventually("the model servers stop generating for the dead gateway", func() bool {
		a, b := c.stats(c.fakes[0]), c.stats(c.fakes[1])
		return a.InFlight == 0 && b.InFlight == 0 && a.Canceled == 2 && b.Canceled == 2
	})
	t.Log("both model servers stopped generating and count 2 canceled replies each")

	c.restartGateway()
	c.wantNothingHeld()
	c.behaveAll(fakeserver.Behavior{ReplyTokens: 5})
	if r := c.chat(context.Background(), laptopKey, "hello again"); !r.whole(5) {
		t.Errorf("the first request after the restart: %v, want a whole reply", r)
	} else {
		t.Logf("the first request after the restart: %v", r)
	}
}

// Scenario 3. Many clients give up at random moments: while waiting in
// line, while the server is still reading the prompt, and in the middle of
// a reply.
//
// What must hold: every slot and token comes back, each request is counted
// exactly once, no model server keeps generating for a client that left,
// and a client that stayed gets its whole reply.
func TestClientsCancelAtRandomMoments(t *testing.T) {
	const clients, replyTokens = 80, 40
	c := start(t, setup{servers: 2, slots: 2})
	// About 50 ms reading the prompt, then 100 ms of reply. With four
	// slots and 80 clients, most of them also spend time in line.
	c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 400, PromptTokensPerSecond: 400})
	prompt := strings.Repeat("word ", 12) // each client puts its own number in front

	t.Logf("%d clients ask at once, and each gives up after a random time of up to 1.5 seconds", clients)
	replies := make(chan reply, clients)
	for i := range clients {
		// Never under 50 ms: a client that gives up before its request
		// has reached the gateway leaves nothing there to count.
		patience := 50*time.Millisecond + time.Duration(rand.Int64N(int64(1500*time.Millisecond)))
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			defer cancel()
			replies <- c.chat(ctx, laptopKey, fmt.Sprintf("%d %s", i, prompt))
		}()
	}
	stayed, left := 0, 0
	for _, r := range c.collect(replies, clients, 15*time.Second) {
		switch {
		case r.err != nil:
			left++
		case r.whole(replyTokens):
			stayed++
		default:
			t.Errorf("a client that did not give up got: %v, want a whole reply", r)
		}
	}
	t.Logf("%d clients got a whole reply, %d gave up first", stayed, left)
	if stayed == 0 || left == 0 {
		t.Fatalf("%d stayed and %d left, want some of each or the test checks nothing", stayed, left)
	}

	c.wantNothingHeld()
	c.eventually("the gateway has counted every request once", func() bool {
		return c.counted("gateway_requests_total") == clients
	})
	// A client can give up just as its last event arrives, so the gateway
	// may count a few more completed than clients that saw a whole reply.
	completed, canceled := c.counted("gateway_requests_total", `outcome="completed"`), c.counted("gateway_requests_total", `outcome="canceled"`)
	t.Logf("the gateway counted %d completed and %d canceled", completed, canceled)
	if completed < stayed || completed+canceled != clients {
		t.Errorf("the gateway counted %d completed and %d canceled, want at least the %d whole replies clients saw and %d in all",
			completed, canceled, stayed, clients)
	}
	generated := 0
	for _, fake := range c.fakes {
		s := c.stats(fake)
		if s.Started != s.Completed+s.Canceled {
			t.Errorf("%s: %+v, want every started reply either completed or canceled", fake.name, s)
		}
		generated += s.Completed
	}
	// A reply generated to its end for a client that had left is GPU time
	// spent on nobody. Two are allowed, for a client that leaves in the
	// instant its reply ends.
	t.Logf("the model servers generated %d replies to the end", generated)
	if generated > completed+2 {
		t.Errorf("the model servers generated %d whole replies and the gateway delivered %d, want generation stopped for clients that left",
			generated, completed)
	}
	if r := c.chat(context.Background(), laptopKey, prompt); !r.whole(replyTokens) {
		t.Errorf("a request after the storm: %v, want a whole reply", r)
	}
}

// Scenario 4. The gateway's config says each model server can hold twice
// as many tokens as it really can.
//
// What must hold: with the true number, admission keeps the server within
// its memory: no request waits inside the server and none is preempted.
// With the wrong number nothing fails and every reply still arrives whole,
// but requests wait inside the server and running ones are preempted, and
// the only signs are the server's own counts.
func TestGatewayToldServersHaveTwiceTheirMemory(t *testing.T) {
	const (
		requests     = 8
		replyTokens  = 500
		serverMemory = 4000
	)
	// About 1,000 prompt tokens, so a request holds about 1,500 by its
	// end. Two fit in the server's memory to the end. Three fit when they
	// start and not once their replies have grown.
	prompt := strings.Repeat("word ", 800)
	run := func(gatewayBelieves int) (stats fakeserver.Stats, took time.Duration) {
		c := start(t, setup{servers: 1, slots: 4, serverMemory: serverMemory, gatewayBelieves: gatewayBelieves, replyReserve: replyTokens})
		// A third of a second to read a prompt, half a second to write a reply.
		c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 1000, PromptTokensPerSecond: 3000})
		begin := time.Now()
		for _, r := range c.collect(c.chatAll(context.Background(), requests, laptopKey, prompt), requests, 60*time.Second) {
			if !r.whole(replyTokens) {
				t.Errorf("gateway told %d tokens: a client got %v, want a whole reply", gatewayBelieves, r)
			}
		}
		took = time.Since(begin)
		c.wantNothingHeld()
		return c.stats(c.fakes[0]), took
	}

	t.Logf("the server holds %d tokens and the gateway is told %d: %d requests of about 1,500 tokens each", serverMemory, serverMemory, requests)
	stats, took := run(serverMemory)
	t.Logf("all replies whole after %v; inside the server %d requests waited for memory and %d were preempted",
		took.Round(10*time.Millisecond), stats.Waited, stats.Preemptions)
	if stats.Waited != 0 || stats.Preemptions != 0 {
		t.Errorf("with the true memory size %d requests waited inside the server and %d were preempted, want 0 and 0", stats.Waited, stats.Preemptions)
	}

	t.Logf("the same again, with the gateway told %d", 2*serverMemory)
	stats, took = run(2 * serverMemory)
	t.Logf("all replies whole after %v; inside the server %d requests waited for memory and %d were preempted",
		took.Round(10*time.Millisecond), stats.Waited, stats.Preemptions)
	if stats.Preemptions == 0 {
		t.Error("with twice the true memory size no request was preempted, so this test shows nothing")
	}
}
