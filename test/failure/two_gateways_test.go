package failure

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
)

// The scenarios in this file run two gateways with a front door before
// them (docs/design.md, "Two gateways"). Clients talk to the front door,
// which uses the first gateway while it is healthy.

// withAndWithoutRedis runs a scenario on two gateways that share no Redis,
// and again on two that do when the tests have a Redis. The lease is 2
// seconds, so a dead gateway's slots stay held that long.
func withAndWithoutRedis(t *testing.T, scenario func(t *testing.T, redis string)) {
	t.Run("no Redis", func(t *testing.T) { scenario(t, "") })
	t.Run("with Redis", func(t *testing.T) {
		addr, _ := testRedis(t)
		scenario(t, fmt.Sprintf("redis://%s/%d", addr, redisDB))
	})
}

// fillAndQueue has 4 clients fill every slot with a reply of replyTokens
// and 4 more wait in line, all at the first gateway, and waits until the
// first text of the four replies has reached their clients.
func fillAndQueue(t *testing.T, c *cluster, replyTokens int) <-chan reply {
	t.Helper()
	c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100})
	t.Log("8 clients ask through the front door: 4 replies stream, 4 requests wait in line")
	replies := c.chatAll(context.Background(), 8, laptopKey, "hello")
	first := c.at(c.gateway)
	c.eventually("four replies have started and four requests wait, all at the first gateway", func() bool {
		snap, err := first.line()
		return err == nil && snap.Waiting == 4 && first.counted("gateway_time_to_first_token_seconds_count") == 4
	})
	if n := c.at(c.second).counted("gateway_requests_total"); n != 0 {
		t.Errorf("the standby gateway has handled %d requests, want none while the first is healthy", n)
	}
	return replies
}

// wantHalfCutHalfWhole checks what the 8 clients of fillAndQueue saw after
// their gateway was lost: the 4 whose reply had started are told plainly
// that it was cut off, and the 4 that were waiting get a whole reply from
// the second gateway and no sign that anything happened.
func wantHalfCutHalfWhole(t *testing.T, c *cluster, replies <-chan reply, replyTokens int) {
	t.Helper()
	cut, whole := 0, 0
	for _, r := range c.collect(replies, 8, 30*time.Second) {
		t.Logf("a client saw: %v, answered by %s", r, r.via)
		switch {
		case r.whole(replyTokens) && r.via == c.second.url:
			whole++
		case r.failedCleanly() && r.status == 200 && r.text != "" && r.via == c.gateway.url:
			cut++
		default:
			t.Errorf("a client saw neither a whole reply from the second gateway nor a reply plainly cut off at the first: %v", r)
		}
	}
	if cut != 4 || whole != 4 {
		t.Errorf("%d replies were cut off and %d arrived whole, want 4 and 4", cut, whole)
	}
}

// Scenario 14. One of two gateways is killed while it serves 4 replies and
// holds 4 more requests in line.
//
// What must hold: no client hangs. A request that had not begun its reply
// is served by the other gateway and its client sees nothing wrong. A
// reply that had begun is ended with an error event. Afterwards the second
// gateway serves everything and nothing is left held.
func TestOneOfTwoGatewaysKilledUnderLoad(t *testing.T) {
	withAndWithoutRedis(t, func(t *testing.T, redis string) {
		const replyTokens = 200 // 2 seconds
		c := start(t, setup{gateways: 2, servers: 2, slots: 2, redis: redis, leaseSeconds: 2})
		replies := fillAndQueue(t, c, replyTokens)
		most := c.watchServers()

		c.kill(c.gateway)
		wantHalfCutHalfWhole(t, c, replies, replyTokens)
		if peak := most(); peak > 2 {
			t.Errorf("a model server was generating %d replies at once, want at most its 2 slots", peak)
		}

		if got := c.inUse(); got != c.second.url {
			t.Errorf("the front door says %s is in use, want the second gateway", got)
		}
		c.behaveAll(fakeserver.Behavior{ReplyTokens: 5})
		for i, r := range c.collect(c.chatAll(context.Background(), 6, laptopKey, "after the kill"), 6, 15*time.Second) {
			if !r.whole(5) || r.via != c.second.url {
				t.Errorf("request %d after the kill: %v by %s, want a whole reply from the second gateway", i, r, r.via)
			}
		}
		t.Log("6 requests sent after the kill all arrived whole from the second gateway")
		c.wantNothingHeld()
	})
}

// Scenario 15. The killed gateway is started again while the second one is
// in the middle of a reply.
//
// What must hold: the front door goes back to the first gateway once it
// has passed its health checks, and not before. The reply running through
// the second gateway finishes whole. With Redis, the first gateway counts
// the slot the second one still holds.
func TestKilledGatewayComesBack(t *testing.T) {
	withAndWithoutRedis(t, func(t *testing.T, redis string) {
		c := start(t, setup{gateways: 2, servers: 1, slots: 2, redis: redis, leaseSeconds: 2})
		c.kill(c.gateway)
		c.behaveAll(fakeserver.Behavior{ReplyTokens: 300, TokensPerSecond: 100}) // 3 seconds
		t.Log("a client asks for a 3-second reply; it is served by the second gateway")
		long := c.chatAll(context.Background(), 1, laptopKey, "long")
		c.eventually("the reply is running through the second gateway", func() bool {
			return c.at(c.second).counted("gateway_time_to_first_token_seconds_count") == 1
		})

		c.restartGateway()
		back := time.Now()
		if got := c.inUse(); got != c.second.url {
			t.Errorf("straight after the first gateway started again, the front door uses %s, want the second until the first has passed its checks", got)
		}
		c.eventually("the front door uses the first gateway again", func() bool { return c.inUse() == c.gateway.url })
		t.Logf("the front door went back to the first gateway %v after it started", time.Since(back).Round(10*time.Millisecond))
		if waited := time.Since(back); waited < 2*checkEvery {
			t.Errorf("the front door went back after %v, before three checks %v apart could pass", waited, checkEvery)
		}
		if redis != "" {
			c.eventually("the first gateway counts the slot the second one holds", func() bool {
				snap, err := c.at(c.gateway).line()
				return err == nil && len(snap.Servers) == 1 && snap.Servers[0].SlotsInUse == 1
			})
			t.Log("the first gateway counts the slot the second one still holds")
		}

		c.behaveAll(fakeserver.Behavior{ReplyTokens: 5})
		if r := c.chat(context.Background(), laptopKey, "after it came back"); !r.whole(5) || r.via != c.gateway.url {
			t.Errorf("a request after the first gateway came back: %v by %s, want a whole reply from the first gateway", r, r.via)
		}
		for _, r := range c.collect(long, 1, 15*time.Second) {
			if !r.whole(300) || r.via != c.second.url {
				t.Errorf("the reply that was running through the second gateway: %v by %s, want it whole", r, r.via)
			} else {
				t.Logf("the reply that was running through the second gateway finished whole: %v", r)
			}
		}
		c.wantNothingHeld()
	})
}

// Scenario 16. A gateway freezes: its process is stopped where it stands,
// with every connection still open. Nothing is refused and nothing is
// closed. It just says nothing.
//
// What must hold: the front door notices by its health checks. The
// requests still waiting in the frozen gateway's line are served by the
// other gateway. Replies that were streaming are ended with an error
// event. When the gateway runs on, it gives back everything it held.
func TestGatewayFreezesUnderLoad(t *testing.T) {
	withAndWithoutRedis(t, func(t *testing.T, redis string) {
		const replyTokens = 200 // 2 seconds
		c := start(t, setup{gateways: 2, servers: 2, slots: 2, redis: redis, leaseSeconds: 2})
		replies := fillAndQueue(t, c, replyTokens)
		most := c.watchServers()

		c.freeze(c.gateway)
		frozen := time.Now()
		c.eventually("the front door stops using the frozen gateway", func() bool { return c.inUse() == c.second.url })
		t.Logf("the front door stopped using the frozen gateway after %v", time.Since(frozen).Round(10*time.Millisecond))
		wantHalfCutHalfWhole(t, c, replies, replyTokens)
		// A frozen gateway cannot hang up on the model servers, so they
		// go on generating its four replies for nobody. This is the
		// case no lease can make safe (docs/open-questions.md, question
		// 7), so the number is shown and not checked.
		t.Logf("the most one model server generated at once was %d, with 2 slots", most())

		c.thaw(c.gateway)
		c.wantNothingHeld()
		c.eventually("the front door uses the first gateway again", func() bool { return c.inUse() == c.gateway.url })
		c.behaveAll(fakeserver.Behavior{ReplyTokens: 5})
		if r := c.chat(context.Background(), laptopKey, "after the thaw"); !r.whole(5) {
			t.Errorf("a request after the gateway ran on: %v, want a whole reply", r)
		}
	})
}

// Scenario 21. A gateway pauses for a moment and runs on: frozen for 0.4
// seconds, which is four health checks here, and less than the ten that
// the front door waits before it gives up on running replies.
//
// What must hold: no client sees an error. The replies that were
// streaming through the paused gateway go on when it does and arrive
// whole. A front door that ended them at the first sign of silence would
// make its clients worse off than no front door at all.
func TestGatewayPausesForAMomentUnderLoad(t *testing.T) {
	const replyTokens = 200 // 2 seconds
	c := start(t, setup{gateways: 2, servers: 2, slots: 2})
	replies := fillAndQueue(t, c, replyTokens)
	most := c.watchServers()

	c.freeze(c.gateway)
	time.Sleep(4 * checkEvery)
	c.thaw(c.gateway)

	fromFirst := 0
	for _, r := range c.collect(replies, 8, 30*time.Second) {
		t.Logf("a client saw: %v, answered by %s", r, r.via)
		if !r.whole(replyTokens) {
			t.Errorf("a client did not get a whole reply after its gateway paused for a moment: %v", r)
		}
		if r.via == c.gateway.url {
			fromFirst++
		}
	}
	// The four that were streaming can only have been finished by the
	// gateway they were streaming through.
	if fromFirst < 4 {
		t.Errorf("%d whole replies came from the gateway that paused, want at least the 4 that were streaming through it", fromFirst)
	}
	// Without Redis, requests that moved during the pause are started
	// beside the replies still running, as in scenario 16. Shown, not
	// checked.
	t.Logf("the most one model server generated at once was %d, with 2 slots", most())
	c.wantNothingHeld()
}

// Scenario 17. A model server dies while two gateways run.
//
// What must hold: both gateways had it on their list by its own
// heartbeats, and both drop it. Neither depends on the other, or on Redis,
// to know which model servers exist.
func TestModelServerDiesWithTwoGateways(t *testing.T) {
	c := start(t, setup{gateways: 2, servers: 2, slots: 2})
	c.kill(c.fakes[0])
	for _, g := range []*process{c.gateway, c.second} {
		c.eventually(g.name+" has dropped the dead model server", func() bool {
			snap, err := c.at(g).line()
			return err == nil && len(snap.Servers) == 1 && snap.Servers[0].ID == "fake-2"
		})
	}
	t.Log("both gateways dropped the dead model server from their lists")
	c.behaveLiving(fakeserver.Behavior{ReplyTokens: 5})
	for _, g := range []*process{c.gateway, c.second} {
		if r := c.at(g).chat(context.Background(), laptopKey, "hello "+g.name); !r.whole(5) {
			t.Errorf("a request sent straight to %s: %v, want a whole reply from the server that is left", g.name, r)
		}
	}
}

// Scenario 18. Redis stops while two gateways run.
//
// What must hold, with clients going through the front door: nothing
// changes. One gateway is in use, so its own counts are all the counts
// there are: every reply arrives whole and no model server runs more than
// its slots. When Redis is back, both gateways' slots are in it again.
//
// And when clients skip the front door and use both gateways at once
// while Redis is down, which the design does not protect: each gateway
// still keeps to a server's slots by its own count, so a server runs at
// most twice its slots, and every reply still arrives whole.
func TestRedisStopsWithTwoGateways(t *testing.T) {
	const replyTokens = 100 // 1 second
	addr, rdb := testRedis(t)
	redisLink, url := linkTo(t, addr)
	c := start(t, setup{gateways: 2, servers: 2, slots: 2, redis: url, leaseSeconds: 2})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100})

	t.Log("Redis stops")
	redisLink.cut()
	t.Log("12 clients ask through the front door")
	most := c.watchServers()
	for _, r := range c.collect(c.chatAll(context.Background(), 12, laptopKey, "through the door"), 12, 30*time.Second) {
		if !r.whole(replyTokens) || r.via != c.gateway.url {
			t.Errorf("a request through the front door while Redis is down: %v by %s, want a whole reply from the first gateway", r, r.via)
		}
	}
	if peak := most(); peak > 2 {
		t.Errorf("a model server was generating %d replies at once, want at most its 2 slots", peak)
	} else {
		t.Logf("all 12 replies arrived whole, and no model server ran more than 2 at once (most seen: %d)", peak)
	}
	c.wantNothingHeld()

	t.Log("still without Redis, 8 clients ask each gateway directly, skipping the front door")
	most = c.watchServers()
	a := c.at(c.gateway).chatAll(context.Background(), 8, laptopKey, "straight to the first")
	b := c.at(c.second).chatAll(context.Background(), 8, laptopKey, "straight to the second")
	for _, r := range append(c.collect(a, 8, 30*time.Second), c.collect(b, 8, 30*time.Second)...) {
		if !r.whole(replyTokens) {
			t.Errorf("a request sent straight to a gateway while Redis is down: %v, want a whole reply", r)
		}
	}
	peak := most()
	t.Logf("all 16 replies arrived whole; the most one model server ran at once was %d, with 2 slots", peak)
	if peak > 4 {
		t.Errorf("a model server was generating %d replies at once, want at most twice its 2 slots", peak)
	}
	if peak <= 2 {
		t.Errorf("no model server ran more than its 2 slots (most seen: %d): the two gateways did not both serve from their own counts, so this run shows nothing", peak)
	}
	c.wantNothingHeld()

	t.Log("Redis comes back")
	redisLink.restore()
	// Each gateway asks now and then whether Redis is back, and writes its
	// list there when it is. Until then it still serves from its own
	// counts.
	c.eventually("both gateways have their lists in Redis again", func() bool {
		n, err := rdb.HLen(context.Background(), "gateway:slots").Result()
		return err == nil && n == 2
	})
	t.Log("both gateways have found Redis again; 4 clients ask each gateway directly for a long reply")
	c.behaveAll(fakeserver.Behavior{ReplyTokens: 3 * replyTokens, TokensPerSecond: 100})
	most = c.watchServers()
	a = c.at(c.gateway).chatAll(context.Background(), 4, laptopKey, "first, after")
	b = c.at(c.second).chatAll(context.Background(), 4, laptopKey, "second, after")
	c.eventually("both gateways' slots are recorded in Redis again, 4 in all", func() bool { return slotsInRedis(t, rdb) == 4 })
	t.Log("the slots of both gateways are in Redis again")
	for _, r := range append(c.collect(a, 4, 30*time.Second), c.collect(b, 4, 30*time.Second)...) {
		if !r.whole(3 * replyTokens) {
			t.Errorf("a request after Redis came back: %v, want a whole reply", r)
		}
	}
	if peak := most(); peak > 2 {
		t.Errorf("with Redis back and both gateways in use, a model server was generating %d replies at once, want at most its 2 slots", peak)
	}
	c.wantNothingHeld()
}

// Scenario 19. Clients skip the front door and use both gateways at once,
// with Redis up.
//
// What must hold: the two gateways share the model servers' slots through
// Redis, so no server runs more than its slots, and every reply arrives
// whole.
func TestBothGatewaysUsedAtOnce(t *testing.T) {
	const replyTokens = 50 // half a second
	addr, _ := testRedis(t)
	c := start(t, setup{gateways: 2, servers: 2, slots: 2, redis: fmt.Sprintf("redis://%s/%d", addr, redisDB), leaseSeconds: 2})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100})

	t.Log("12 clients ask each gateway directly, at the same time")
	most := c.watchServers()
	a := c.at(c.gateway).chatAll(context.Background(), 12, laptopKey, "straight to the first")
	b := c.at(c.second).chatAll(context.Background(), 12, swarmKey, "straight to the second")
	for _, r := range append(c.collect(a, 12, 30*time.Second), c.collect(b, 12, 30*time.Second)...) {
		if !r.whole(replyTokens) {
			t.Errorf("a request: %v, want a whole reply", r)
		}
	}
	if peak := most(); peak > 2 {
		t.Errorf("a model server was generating %d replies at once, want at most its 2 slots", peak)
	} else {
		t.Logf("all 24 replies arrived whole, and no model server ran more than 2 at once (most seen: %d)", peak)
	}
	c.wantNothingHeld()
}

// Scenario 20. The gateway in use is told to stop (SIGTERM), as before a
// planned restart, while it serves 4 replies and holds 4 more requests in
// line.
//
// What must hold: no client sees an error. The gateway finishes the 4
// replies it has begun and then ends. The 4 requests it has not begun to
// answer move to the second gateway, and so do requests sent meanwhile.
// With Redis, no model server runs more replies than it has slots while
// both gateways hold some.
func TestGatewayToldToStopUnderLoad(t *testing.T) {
	withAndWithoutRedis(t, func(t *testing.T, redis string) {
		const replyTokens = 200 // 2 seconds
		c := start(t, setup{gateways: 2, servers: 2, slots: 2, redis: redis, leaseSeconds: 2})
		replies := fillAndQueue(t, c, replyTokens)
		most := c.watchServers()

		first := c.gateway
		c.tellToStop(first)
		c.eventually("the front door uses the second gateway", func() bool { return c.inUse() == c.second.url })
		t.Log("4 more clients ask while the first gateway finishes what it has")
		later := c.chatAll(context.Background(), 4, laptopKey, "during the shutdown")

		finished, moved := 0, 0
		for _, r := range c.collect(replies, 8, 30*time.Second) {
			t.Logf("a client of the stopping gateway saw: %v, answered by %s", r, r.via)
			switch {
			case r.whole(replyTokens) && r.via == first.url:
				finished++
			case r.whole(replyTokens) && r.via == c.second.url:
				moved++
			default:
				t.Errorf("a client of the stopping gateway did not get a whole reply: %v", r)
			}
		}
		if finished != 4 || moved != 4 {
			t.Errorf("%d replies finished at the stopping gateway and %d requests moved to the second, want 4 and 4", finished, moved)
		}
		for _, r := range c.collect(later, 4, 30*time.Second) {
			if !r.whole(replyTokens) || r.via != c.second.url {
				t.Errorf("a request sent during the shutdown: %v by %s, want a whole reply from the second gateway", r, r.via)
			}
		}
		if peak := most(); redis != "" && peak > 2 {
			t.Errorf("a model server was generating %d replies at once, want at most its 2 slots", peak)
		}
		c.wantExit(first, 10*time.Second)
		c.wantNothingHeld()
	})
}
