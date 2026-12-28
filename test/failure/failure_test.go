package failure

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/redis/go-redis/v9"
)

// Scenario 1. A model server dies while replies are streaming from it and
// more requests are waiting in line.
//
// What must hold: no client can tell. Every one of them gets its whole
// reply, each token once: the two replies that were cut are carried on by
// the server that lived. Afterwards the gateway holds nothing.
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

	whole := 0
	for _, r := range c.collect(replies, 6, 40*time.Second) {
		// The client cannot tell what happened to its request. The
		// gateway's log can.
		behind := "its server lived"
		switch {
		case len(c.logged("carrying the reply on", r.id)) > 0:
			behind = "its reply was cut and carried on by the other server"
		case len(c.logged("model server failed", r.id)) > 0:
			behind = "it was sent to the dead server first, before any reply, and tried again"
		}
		t.Logf("a client saw: %v (%s)", r, behind)
		if r.whole(replyTokens) {
			whole++
		} else {
			t.Errorf("a client did not get its whole reply: %v", r)
		}
	}
	survivor := c.stats(c.fakes[1])
	t.Logf("%d whole replies; the gateway carried %d replies on and counted %d failed tries on the dead server; the server that lived was asked to write on %d times",
		whole, c.counted("gateway_reply_resumes_total"), c.counted("gateway_server_failures_total", `server="fake-1"`), survivor.Continued)
	if survivor.Continued != 2 {
		t.Errorf("the server that lived was asked to write on %d times, want 2: once for each reply the dead server was streaming", survivor.Continued)
	}
	if n := c.counted("gateway_requests_total", `outcome="completed"`); n != 6 {
		t.Errorf("the gateway counted %d completed requests, want 6", n)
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
	// Wait until the first text of all four replies has gone out. The
	// gateway sends a client nothing before that, so a kill any earlier
	// would look the same to all six clients.
	c.eventually("four replies have started and two requests wait", func() bool {
		snap, err := c.line()
		return err == nil && snap.Waiting == 2 && c.counted("gateway_time_to_first_token_seconds_count") == 4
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

// Scenario 9. Every model server fails every request.
//
// What must hold: the client is plainly told the request failed, and the
// request is kept as exactly one dead letter that says how many times it
// was tried.
func TestRequestThatAlwaysFailsIsKeptAsADeadLetter(t *testing.T) {
	addr, rdb := testRedis(t)
	c := start(t, setup{servers: 2, slots: 2, redis: fmt.Sprintf("redis://%s/%d", addr, redisDB), leaseSeconds: 2})
	c.behaveAll(fakeserver.Behavior{FailStatus: http.StatusInternalServerError})

	r := c.chat(context.Background(), laptopKey, "hello")
	t.Logf("the client saw: %v", r)
	if !r.failedCleanly() || r.status != http.StatusBadGateway {
		t.Errorf("the client saw %v, want a plain 502", r)
	}
	tries := c.stats(c.fakes[0]).Refused + c.stats(c.fakes[1]).Refused
	t.Logf("the model servers were asked %d times", tries)

	var letters []redis.XMessage
	c.eventually("the request is in the dead-letter stream", func() bool {
		letters, _ = rdb.XRange(context.Background(), "gateway:dead_letters", "-", "+").Result()
		return len(letters) > 0
	})
	if len(letters) != 1 {
		t.Fatalf("%d dead letters, want exactly 1: %+v", len(letters), letters)
	}
	letter := letters[0].Values
	t.Logf("the dead letter: %v", letter)
	if letter["request_id"] != r.id || letter["source"] != "laptop" || letter["attempts"] != fmt.Sprint(tries) {
		t.Errorf("the dead letter is %v, want request %s from laptop with %d attempts", letter, r.id, tries)
	}
	c.wantNothingHeld()
}

// Scenario 10. The gateway loses Redis while requests are running and
// more keep arriving, and later gets it back. Redis is lost in two ways:
// it stops, or it stays up and stops answering.
//
// What must hold: replies already streaming finish whole, new requests
// are still served and are not slowed down, the operator's view of the
// line still works, and nothing is left held once the load ends. The
// gateway's slots are in Redis before, are gone from it while it is lost,
// and are back after.
func TestRedisStoppedUnderLoad(t *testing.T) {
	const replyTokens = 100
	for name, lose := range map[string]func(*link){
		"it stops":                        (*link).cut,
		"it stays up and stops answering": (*link).freeze,
	} {
		t.Run(name, func(t *testing.T) {
			addr, rdb := testRedis(t)
			redisLink, url := linkTo(t, addr)
			c := start(t, setup{servers: 2, slots: 2, redis: url, leaseSeconds: 2})
			c.behaveAll(fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 100}) // 1 second a reply

			t.Log("8 clients ask at once: 4 replies stream, 4 requests wait")
			before := c.chatAll(context.Background(), 8, laptopKey, "before")
			c.eventually("four replies have started and four requests wait", func() bool {
				snap, err := c.line()
				return err == nil && snap.Waiting == 4 && c.counted("gateway_time_to_first_token_seconds_count") == 4
			})
			c.eventually("the 4 slots in use are recorded in Redis", func() bool { return slotsInRedis(t, rdb) == 4 })

			t.Log("the gateway loses Redis")
			lose(redisLink)
			t.Log("8 more clients ask while Redis is lost")
			during := c.chatAll(context.Background(), 8, laptopKey, "during")
			if _, err := c.line(); err != nil {
				t.Errorf("the gateway's view of the line while Redis is lost: %v, want it to answer", err)
			}
			for _, r := range c.collect(before, 8, 30*time.Second) {
				if !r.whole(replyTokens) {
					t.Errorf("a request from before Redis was lost: %v, want a whole reply", r)
				}
			}
			slowest := time.Duration(0)
			for _, r := range c.collect(during, 8, 30*time.Second) {
				if !r.whole(replyTokens) {
					t.Errorf("a request sent while Redis was lost: %v, want a whole reply", r)
				}
				slowest = max(slowest, r.took)
			}
			t.Logf("all 16 replies arrived whole; the last of the 8 sent while Redis was lost took %v", slowest.Round(10*time.Millisecond))
			// 16 one-second replies on 4 slots are 4 seconds of work. A
			// Redis that stops answering may hold up the one call that
			// was under way for its 1-second limit, and no more. A
			// gateway that waited on it for every request would take far
			// longer than this.
			if limit := 7 * time.Second; slowest > limit {
				t.Errorf("the last request sent while Redis was lost took %v, want under %v: losing Redis must not slow requests down", slowest, limit)
			}
			c.wantNothingHeld()
			// The gateway could not renew its list, so the list ran out.
			c.eventually("the gateway's list is gone from Redis", func() bool {
				n, err := rdb.Exists(context.Background(), "gateway:slots").Result()
				return err == nil && n == 0
			})

			t.Log("Redis comes back, and 2 clients ask for a long reply")
			redisLink.restore()
			c.behaveAll(fakeserver.Behavior{ReplyTokens: 3 * replyTokens, TokensPerSecond: 100})
			after := c.chatAll(context.Background(), 2, laptopKey, "after")
			c.eventually("the gateway records its 2 slots in Redis again", func() bool { return slotsInRedis(t, rdb) == 2 })
			t.Log("the gateway's 2 slots are in Redis again")
			for _, r := range c.collect(after, 2, 30*time.Second) {
				if !r.whole(3 * replyTokens) {
					t.Errorf("a request after Redis came back: %v, want a whole reply", r)
				}
			}
			c.wantNothingHeld()
		})
	}
}

// Scenario 11. A swarm of 20 requests fills every slot it may take, and a
// person then asks a short question.
//
// What must hold: the person does not wait behind the swarm, and the swarm
// still finishes.
func TestPersonAsksWhileSwarmFillsTheServers(t *testing.T) {
	const swarm, swarmTokens = 20, 100
	c := start(t, setup{servers: 2, slots: 2, interactiveSlots: 1})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: swarmTokens, TokensPerSecond: 100}) // 1 second a swarm reply

	t.Logf("%d swarm requests arrive at once, each a 1-second reply, for 4 slots", swarm)
	swarmReplies := c.chatAll(context.Background(), swarm, swarmKey, "a long task")
	c.eventually("the swarm holds every slot it may take and the rest of it waits", func() bool {
		snap, err := c.line()
		return err == nil && snap.Waiting == swarm-3 && c.counted("gateway_time_to_first_token_seconds_count") == 3
	})

	t.Log("a person asks a question with a short answer")
	person := c.ask(context.Background(), laptopKey, "a quick question", 5)
	snap, _ := c.line()
	t.Logf("the person saw: %v, with %d swarm requests still waiting", person, snap.Waiting)
	if !person.whole(5) {
		t.Errorf("the person saw %v, want a whole reply", person)
	}
	// Placeholder for "promptly" (docs/open-questions.md): sooner than
	// one swarm reply takes, so the person waited for no swarm request
	// to finish.
	if person.took > time.Second {
		t.Errorf("the person waited %v, want less than the 1 second one swarm reply takes", person.took)
	}

	for _, r := range c.collect(swarmReplies, swarm, 60*time.Second) {
		if !r.whole(swarmTokens) {
			t.Errorf("a swarm request: %v, want a whole reply", r)
		}
	}
	t.Logf("the swarm finished: all %d replies arrived", swarm)
	c.wantNothingHeld()
}

// Scenario 12. The gateway is killed while it holds slots that are
// recorded in Redis, and is started again.
//
// What must hold: the dead gateway's slots stay taken until their lease
// runs out, so nothing is double-booked, and then free themselves with no
// one's help. A request that arrives in between waits and is then served.
func TestGatewayKilledWhileItsSlotsAreInRedis(t *testing.T) {
	const lease = 2 * time.Second
	addr, _ := testRedis(t)
	c := start(t, setup{servers: 2, slots: 2, redis: fmt.Sprintf("redis://%s/%d", addr, redisDB), leaseSeconds: int(lease.Seconds())})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: 100_000, TokensPerSecond: 100}) // far longer than the test

	t.Log("4 clients fill every slot")
	c.chatAll(context.Background(), 4, laptopKey, "hello")
	c.eventually("every slot is taken", func() bool { return c.counted("gateway_time_to_first_token_seconds_count") == 4 })

	c.kill(c.gateway)
	c.restartGateway()
	taken := func() int {
		snap, _ := c.line()
		n := 0
		for _, u := range snap.Servers {
			n += u.SlotsInUse
		}
		return n
	}
	c.eventually("the restarted gateway sees the dead gateway's 4 slots as taken", func() bool { return taken() == 4 })
	t.Log("the restarted gateway sees 4 slots taken, though it is running nothing")

	r := c.ask(context.Background(), laptopKey, "hello again", 5)
	t.Logf("a request sent then: %v", r)
	if !r.whole(5) {
		t.Errorf("a request sent after the restart: %v, want a whole reply once a lease runs out", r)
	}
	// The lease had more than a second left when the request was sent.
	if r.took < 300*time.Millisecond {
		t.Errorf("the request was served after %v, want it to wait for the dead gateway's lease to run out", r.took)
	}
	if r.took > lease+3*time.Second {
		t.Errorf("the request waited %v, want it served soon after the %v lease ran out", r.took, lease)
	}
	c.wantNothingHeld()
}

// Scenario 6. Model servers fail in mid-reply the way vLLM does: an error
// event, and then the stream still ends with [DONE] on a healthy
// connection. Both servers do it, five tokens into whatever they are asked
// to write.
//
// What must hold: a reply that three tries can finish reaches the client
// whole, and the client cannot tell it took three. A reply too long for
// three tries ends with an error event and no [DONE], with each token the
// client did get sent once, and it is not counted as completed.
func TestModelServerFailsMidReplyTheWayVLLMDoes(t *testing.T) {
	c := start(t, setup{servers: 2, slots: 2})

	c.behaveAll(fakeserver.Behavior{ReplyTokens: 12, ErrorAfterTokens: 5})
	r := c.chat(context.Background(), laptopKey, "hello")
	t.Logf("a 12-token reply: the client saw: %v", r)
	if !r.whole(12) {
		t.Errorf("the client saw %v, want the whole 12-token reply", r)
	}
	tries := c.stats(c.fakes[0]).Started + c.stats(c.fakes[1]).Started
	continued := c.stats(c.fakes[0]).Continued + c.stats(c.fakes[1]).Continued
	t.Logf("the model servers ran %d tries, %d of them asked to write on from the text so far", tries, continued)
	if tries != 3 || continued != 2 {
		t.Errorf("the model servers ran %d tries, %d asked to write on; want 3 and 2", tries, continued)
	}

	c.behaveAll(fakeserver.Behavior{ReplyTokens: 50, ErrorAfterTokens: 5})
	r = c.chat(context.Background(), laptopKey, "hello again")
	t.Logf("a 50-token reply: the client saw: %v", r)
	if r.text != fakeserver.Reply(15) {
		t.Errorf("the client got %d bytes of text, want the 15 tokens that three tries produced, each once", len(r.text))
	}
	if !r.failedCleanly() {
		t.Errorf("the client saw %v, want an error event and no [DONE]", r)
	}
	completed, failed := c.counted("gateway_requests_total", `outcome="completed"`), c.counted("gateway_requests_total", `outcome="server_failed"`)
	t.Logf("the gateway counted %d completed and %d server_failed", completed, failed)
	if completed != 1 || failed != 1 {
		t.Errorf("the gateway counted %d completed and %d server_failed, want 1 and 1", completed, failed)
	}
	c.wantNothingHeld()
}

// Scenario 7. Model servers go silent in mid-reply. The connection stays
// open and nothing more arrives. Both servers do it, five tokens into
// whatever they are asked to write.
//
// What must hold: the client is not left waiting. Each silence is noticed
// after the limit, the silent server is told to stop, and the reply is
// carried on. The client gets the whole reply, late by about two limits.
//
// The limit that must catch it is the short one for silence in mid-reply.
// The limit for a server that has not begun to answer is set far longer
// than the test waits, as it is in real use, where it has to allow for the
// reading of a long prompt.
func TestModelServerGoesSilentMidReply(t *testing.T) {
	const silenceLimit = 500 * time.Millisecond
	c := start(t, setup{servers: 2, slots: 2, silenceLimit: silenceLimit, readingLimit: time.Minute})
	c.behaveAll(fakeserver.Behavior{ReplyTokens: 12, StallAfterTokens: 5})

	replies := c.chatAll(context.Background(), 1, laptopKey, "hello")
	r := c.collect(replies, 1, 20*time.Second)[0]
	t.Logf("with a silence limit of %v the client saw: %v", silenceLimit, r)
	if !r.whole(12) {
		t.Errorf("the client saw %v, want the whole 12-token reply", r)
	}
	if r.took < 2*silenceLimit || r.took > 2*silenceLimit+4*time.Second {
		t.Errorf("the reply took %v, want a little over two silences of %v", r.took, silenceLimit)
	}
	c.eventually("the two servers that went silent are told to stop", func() bool {
		a, b := c.stats(c.fakes[0]), c.stats(c.fakes[1])
		return a.InFlight == 0 && b.InFlight == 0 && a.Canceled+b.Canceled == 2
	})
	c.wantNothingHeld()
}

// Scenario 8. One of two model servers is broken in a way it shows before
// any reply text: it refuses every request, it never answers, or it is
// dead.
//
// What must hold: no client notices. Every request gets a whole reply from
// the other server.
func TestOneOfTwoModelServersIsBroken(t *testing.T) {
	const requests, replyTokens = 12, 20
	for name, breakIt := range map[string]func(c *cluster){
		"it answers 500 to everything": func(c *cluster) {
			c.behave(c.fakes[0], fakeserver.Behavior{FailStatus: http.StatusInternalServerError})
		},
		"it accepts requests and never answers": func(c *cluster) {
			c.behave(c.fakes[0], fakeserver.Behavior{PromptTokensPerSecond: 0.001})
		},
		"it is dead": func(c *cluster) { c.kill(c.fakes[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			c := start(t, setup{servers: 2, slots: 2, silenceLimit: 300 * time.Millisecond})
			c.behave(c.fakes[1], fakeserver.Behavior{ReplyTokens: replyTokens, TokensPerSecond: 400})
			breakIt(c)

			whole := 0
			for _, r := range c.collect(c.chatAll(context.Background(), requests, laptopKey, "hello"), requests, 60*time.Second) {
				if r.whole(replyTokens) {
					whole++
				} else {
					t.Errorf("a client saw: %v, want a whole reply", r)
				}
			}
			failures := c.counted("gateway_server_failures_total", `server="fake-1"`)
			t.Logf("%d of %d clients got a whole reply; the gateway counted %d failed tries on the broken server",
				whole, requests, failures)
			if n := c.stats(c.fakes[1]).Completed; n != requests {
				t.Errorf("the healthy server completed %d replies, want all %d", n, requests)
			}
			// Three failures in a row set the server aside. With two
			// slots, one more try can be running there when the third
			// fails.
			if failures > 4 {
				t.Errorf("%d tries failed on the broken server, want it left alone after 4 at most", failures)
			}
			var page struct {
				Servers []struct {
					ID    string `json:"id"`
					State string `json:"state"`
				} `json:"servers"`
			}
			if err := get(c.url+"/debug/servers", laptopKey, &page); err != nil {
				t.Fatal(err)
			}
			t.Logf("GET /debug/servers shows: %+v", page.Servers)
			// A server that never answers holds its two tries until the
			// silence limit, and by then the other server may have
			// answered everyone: two failures do not set it aside.
			want := "serving"
			if failures >= 3 {
				want = "set_aside"
			}
			if len(page.Servers) != 2 || page.Servers[0].State != want || page.Servers[1].State != "serving" {
				t.Errorf("GET /debug/servers shows %+v, want the broken server %s after %d failed tries and the other serving", page.Servers, want, failures)
			}
			c.wantNothingHeld()
		})
	}
}

// Scenario 13. A model server is killed at three points of a reply: while
// it reads the prompt, in the middle of the text, and in the middle of a
// tool call. One client, two servers.
//
// What must hold, each time: the client gets one complete reply and no
// error. It never holds text twice, and never half a tool call.
func TestModelServerKilledAtThreePointsOfAReply(t *testing.T) {
	// The reply is 10 tokens of text and then a tool call in 20 pieces.
	// At 20 tokens a second the text takes half a second and the call one
	// second more.
	reply := fakeserver.Behavior{ReplyTokens: 10, ToolCallPieces: 20, TokensPerSecond: 20}
	for point, s := range map[string]struct {
		behavior fakeserver.Behavior
		// wait returns at the moment to kill the server.
		wait func(c *cluster)
		// writeOn is whether the other server must be asked to write on
		// from text the client already holds.
		writeOn int
	}{
		"before the first token": {
			// The prompt is about 10 tokens, so reading it takes over a second.
			behavior: fakeserver.Behavior{ReplyTokens: 10, ToolCallPieces: 20, TokensPerSecond: 20, PromptTokensPerSecond: 6},
			wait:     func(*cluster) { time.Sleep(300 * time.Millisecond) },
		},
		"in the middle of the text": {
			behavior: reply,
			writeOn:  1,
			wait: func(c *cluster) {
				c.eventually("the first text has reached the client", func() bool { return c.counted("gateway_time_to_first_token_seconds_count") == 1 })
				time.Sleep(200 * time.Millisecond)
			},
		},
		"in the middle of the tool call": {
			behavior: reply,
			writeOn:  1,
			wait: func(c *cluster) {
				c.eventually("the first text has reached the client", func() bool { return c.counted("gateway_time_to_first_token_seconds_count") == 1 })
				time.Sleep(900 * time.Millisecond)
			},
		},
	} {
		t.Run(point, func(t *testing.T) {
			c := start(t, setup{servers: 2, slots: 2})
			c.behaveAll(s.behavior)

			replies := c.chatAll(context.Background(), 1, laptopKey, "hello")
			var busy *process
			c.eventually("one model server is working on the request", func() bool {
				for _, fake := range c.fakes {
					if c.stats(fake).InFlight == 1 {
						busy = fake
					}
				}
				return busy != nil
			})
			s.wait(c)
			c.kill(busy)

			r := c.collect(replies, 1, 30*time.Second)[0]
			t.Logf("the client saw: %v", r)
			if !r.whole(10) {
				t.Errorf("the client saw %v, want the 10 tokens of text once, [DONE] and no error", r)
			}
			if !r.wholeCall() {
				t.Errorf("the client's tool call has IDs %v and arguments %q, want the one whole call", r.callIDs, r.arguments)
			}
			survivor := c.fakes[0]
			if survivor == busy {
				survivor = c.fakes[1]
			}
			lived := c.stats(survivor)
			t.Logf("the server that lived ran %d tries, %d of them asked to write on; the gateway carried %d replies on",
				lived.Started, lived.Continued, c.counted("gateway_reply_resumes_total"))
			if lived.Started != 1 || lived.Continued != s.writeOn {
				t.Errorf("the server that lived ran %d tries, %d asked to write on; want 1 and %d", lived.Started, lived.Continued, s.writeOn)
			}
			for _, line := range append(c.logged("model server failed"), c.logged("carrying the reply on")...) {
				t.Logf("gateway log: %s", line)
			}
			if n := c.counted("gateway_requests_total", `outcome="completed"`); n != 1 {
				t.Errorf("the gateway counted %d completed requests, want 1", n)
			}
			c.wantNothingHeld()
		})
	}
}
