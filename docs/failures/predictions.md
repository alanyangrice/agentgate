# Failure predictions

For each scenario, write what you think will happen **before** you run it. Then run it and compare. The gaps between prediction and result are the material for the writeup.

Do not open these until you have written your prediction, because they give the answers away:

- [results.md](results.md), the observed results
- `test/failure/failure_test.go` and `test/failure/two_gateways_test.go`, the tests themselves
- notes 24 to 26 of [the design notes](../design.md), for scenarios 14 to 21

Every command prints what it does and what each client saw. The first run takes about a minute, because it builds the programs with the race detector.

Scenarios 9, 10, 12, 18 and 19 need Redis. Start one with `make redis`. Without `REDIS_URL` those five are skipped. Scenarios 14, 15, 16 and 20 run twice, without Redis and with it, and the second run is skipped without `REDIS_URL`.

Scenarios 1, 6, 7 and 8 changed on 28 Dec 2026, when the gateway learned to hide a failing model server (phase 3). Scenario 13 is new. If you had already written a prediction for one of the four, keep it: the results say what happened before the change as well.

## Scenarios

### 1. A model server is killed while replies stream from it

Two model servers with two slots each. Six clients ask at once, so four replies are streaming and two requests wait in line. Each reply takes three seconds. One model server is then killed with `kill -9`.

- What do the two clients whose replies came from the killed server see? They already hold the first tokens of their replies.
- What do the two clients on the other server see?
- What happens to the two requests that were waiting in line?
- In what order do the six finish, and how long does each take?
- What does the gateway do about the dead server afterwards?

Your prediction:

```
go test ./test/failure -run TestModelServerKilledUnderLoad -v
```

### 2. The gateway is killed while replies stream through it

The same load. This time the gateway is killed with `kill -9`, and then started again.

- What does each of the six clients see?
- Do the model servers keep generating the four replies?
- What does the restarted gateway think is running?

Your prediction:

```
go test ./test/failure -run TestGatewayKilledUnderLoad -v
```

### 3. Eighty clients give up at random moments

Four slots in all. Eighty clients ask at once, and each one hangs up after a random time of up to a second and a half. Some hang up while waiting in line, some while the server is still reading the prompt, some in mid-reply.

- How many slots are held when the storm is over?
- Does the gateway count every request, and as what?
- Do the model servers finish any reply that nobody is reading?

Your prediction:

```
go test ./test/failure -run TestClientsCancelAtRandomMoments -v
```

### 4. The gateway is told the servers have twice their memory

One model server that can hold 4,000 tokens. Eight requests arrive at once, each a 1,000-token prompt with a 500-token reply. First the gateway is told the truth. Then it is told the server holds 8,000 tokens.

- With the wrong number, does any request fail or come back cut short?
- What does the model server do with requests it has no room for?
- Do the eight requests take longer in total?
- Where would an operator see that something is wrong?

Your prediction:

```
go test ./test/failure -run TestGatewayToldServersHaveTwiceTheirMemory -v
```

### 5. The same mistake under a steady load

The load test: 20 agents and one person, for 20 seconds, against two model servers. Run it once as it is. Then run it with model servers that hold half of what the gateway is told.

- How does the number of finished requests change?
- How do the request times change, for the swarm and for the person?
- Where do requests wait in each run, and why does that matter to the person?

Your prediction:

```
make load
FAKE_CACHE_TOKENS=4000 make load
```

### 6. Model servers fail the way vLLM does

Two model servers. Each one fails five tokens into whatever it is asked to write: it sends an error event and then still ends the stream with `[DONE]`, on a healthy connection. This is what vLLM does when a request fails inside it. A request gets three tries. A client asks for a 12-token reply, and then for a 50-token reply.

- What does the client see for the 12-token reply? How many tries work on it, and what is each one asked?
- What does the client see for the 50-token reply, and how does it tell this from a complete reply?
- What does the gateway count each request as?

Your prediction:

```
go test ./test/failure -run TestModelServerFailsMidReplyTheWayVLLMDoes -v
```

### 7. Model servers go silent in mid-reply

Two model servers. Each one sends five tokens of whatever it is asked to write, then nothing more, and keeps the connection open. For the test, the gateway's limit on silence in the middle of a reply is set to half a second, and its limit before a reply begins to a minute. The defaults are 30 seconds and two minutes. A client asks for a 12-token reply.

- What does the client see, and how long does it take?
- What are the silent model servers told?
- How long would it take with the default limits?

Your prediction:

```
go test ./test/failure -run TestModelServerGoesSilentMidReply -v
```

### 8. One of two model servers is broken

Two model servers with two slots each, and twelve requests at once. One server is healthy. The other is broken in one of three ways: it answers `500` to everything, it accepts requests and never answers, or it is dead.

- What do the twelve clients see in each case?
- How many tries land on the broken server in each case, and what stops more from landing there?
- Which of the three would cost clients the most time with the default settings?

Your prediction:

```
go test ./test/failure -run TestOneOfTwoModelServersIsBroken -v
```

### 9. Every model server fails every request

Two model servers that both answer `500` to everything. One request from the laptop.

- How many times is the request tried, and what does the client get in the end?
- Where can the request be found afterwards, and what does the record say?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestRequestThatAlwaysFailsIsKeptAsADeadLetter -v
```

### 10. Redis is stopped under load

Two model servers with two slots each, and the slots are recorded in Redis. Eight clients ask at once, so four replies stream and four requests wait. Each reply takes a second. Then the gateway loses Redis. Eight more clients ask while it is gone. Later Redis comes back and two more clients ask.

The test does this twice. The first time Redis stops, so the gateway's connections are refused. The second time Redis stays up and stops answering, so the gateway's calls are accepted and never return.

- Do the replies in flight finish? Are the new requests served?
- What does the gateway use to decide who runs while Redis is gone?
- What is in Redis before, during and after?
- Which of the two ways of losing Redis is worse for a client, and why?
- What could go wrong during that time if there were two gateways?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestRedisStoppedUnderLoad -v
```

The test stands between the gateway and Redis and cuts or freezes that connection. Redis itself keeps running, so that other tests can share it.

### 11. A person asks a quick question while a 20-agent swarm fills the servers

Two model servers with two slots each. One slot is kept for people. Twenty swarm requests arrive at once, each a one-second reply. Once the swarm holds every slot it may take, a person asks a question with a five-token answer.

- How long does the person wait?
- How many swarm requests are still waiting when the person is answered?
- Does the swarm still finish, and what did the person's slot cost it?

Your prediction:

```
go test ./test/failure -run TestPersonAsksWhileSwarmFillsTheServers -v
```

### 12. The gateway is killed while it holds slots in Redis

Four clients fill every slot with very long replies. Each slot is recorded in Redis with a lease of two seconds, which the gateway keeps renewing. The default lease is fifteen seconds. The gateway is killed with `kill -9` and started again at once. Then one more client asks.

- What does the restarted gateway think is running?
- When do the dead gateway's slots become free, and who frees them?
- What does the new client see in the meantime?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestGatewayKilledWhileItsSlotsAreInRedis -v
```

### 13. A model server is killed at three points of a reply

Two model servers and one client. The reply is 10 tokens of text followed by a tool call, which the model server sends in 20 pieces: first the call's name, then its arguments a few characters at a time. The server that is writing the reply is killed with `kill -9`. The test does this three times: while the server is still reading the prompt, in the middle of the text, and in the middle of the tool call.

- What does the client hold at the moment of each kill?
- What does the client see in the end, each time?
- What is the other server asked to do, each time?
- In the third case some pieces of the tool call had already left the model server. Where are they?

Your prediction:

```
go test ./test/failure -run TestModelServerKilledAtThreePointsOfAReply -v
```

## Two gateways

Scenarios 14 to 21 run two gateways. Clients talk to a small program on their own machine, the front door, which passes each request to a gateway. It is given the two gateways in order, and it checks each one's health every 100 ms in these tests. Every model server sends its heartbeats to both gateways. Where Redis is used, the lease is two seconds.

Before you start: both gateways are healthy. Which one answers a request?

Your prediction:

### 14. One of two gateways is killed under load

Two model servers with two slots each. Eight clients ask at once through the front door, so four replies are streaming and four requests wait in line. Each reply takes two seconds. The gateway that is serving them is killed with `kill -9`.

- What do the four clients whose replies were streaming see?
- What do the four clients whose requests were waiting see? How long does it take, without Redis and with it?
- Six more clients ask after the kill. Who answers them?
- Does any model server ever run more than its two slots?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestOneOfTwoGatewaysKilledUnderLoad -v
```

### 15. The killed gateway comes back

The first gateway has been killed, and a client's three-second reply is running through the second. The first gateway is started again.

- Which gateway answers a request sent the moment the first one is back up? And a little later?
- What happens to the reply that is running through the second gateway?
- With Redis: what does the first gateway believe about the model server's slots when it starts?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestKilledGatewayComesBack -v
```

### 16. A gateway freezes under load

The same load as scenario 14. This time the gateway is not killed. Its process is stopped where it stands (`kill -STOP`): every connection stays open, nothing is refused, and it says nothing. Later it is allowed to run on.

- How does anything find out, when no connection breaks?
- What do the four clients whose replies were streaming see? And the four that were waiting?
- The frozen gateway was in the middle of four replies. What happens to those on the model servers, and how many replies does one server run at once?
- What does the frozen gateway do with the slots it held, once it runs on?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestGatewayFreezesUnderLoad -v
```

### 17. A model server dies while two gateways run

Two model servers and two gateways, no Redis. One model server is killed with `kill -9`. Then one request is sent straight to each gateway.

- How does each gateway find out? Does one tell the other?
- What does each of the two requests get?

Your prediction:

```
go test ./test/failure -run TestModelServerDiesWithTwoGateways -v
```

### 18. Redis stops while two gateways run

Two model servers with two slots each, and replies of one second. Redis stops. Then, in order:

1. Twelve clients ask through the front door.
2. Eight clients ask each gateway directly, at the same time, skipping the front door.
3. Redis comes back, and four clients ask each gateway directly for a three-second reply.

- In step 1, does any model server run more than its two slots? Why, or why not?
- In step 2, what is the most replies one model server runs at once? Does any reply fail?
- In step 3, how do the gateways' slots get back into Redis, and how many replies does a server run at once?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestRedisStopsWithTwoGateways -v
```

### 19. Both gateways are used at once

Redis is up. Twelve clients ask the first gateway directly and twelve ask the second, at the same time. Replies take half a second.

- Does any model server run more than its two slots?
- In what order are the 24 requests served: by one line, or by two?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestBothGatewaysUsedAtOnce -v
```

### 20. The gateway in use is told to stop, as for a planned restart

The same load as scenario 14: four replies streaming, four requests waiting in line. The gateway is told to stop with `kill -TERM`, the way a supervisor asks before an upgrade. Four more clients ask while it is stopping.

- What do the four clients whose replies were streaming see?
- What do the four that were waiting see?
- Who answers the four new requests?
- How is this different from scenario 14, and why can it be?

Your prediction:

```
REDIS_URL=redis://localhost:6379/0 go test ./test/failure -run TestGatewayToldToStopUnderLoad -v
```

### 21. A gateway pauses for a moment

The same load as scenario 14, without Redis. The gateway is frozen as in scenario 16, but only for 0.4 seconds, which is four health checks. Then it runs on. The front door gives up on a gateway's running replies after ten checks with no answer.

- What do the four clients whose replies were streaming see? How late are their replies?
- What happens to the four requests that were waiting?
- From outside, how does this gateway differ from the frozen one of scenario 16 during those 0.4 seconds?
- What would the clients have seen if the front door gave up after two checks?

Your prediction:

```
go test ./test/failure -run TestGatewayPausesForAMomentUnderLoad -v
```

## Two clouds

Scenario 22 runs model servers in two places. Two are beside the gateway, as servers in AWS would be. Two are behind a small program that stands in for the private link to another cloud, as servers in Azure would be: their heartbeats reach the gateway through it, and the gateway's requests reach them through it. The gateway takes a server off its list after one second without a heartbeat. Each far server is set to turn itself off when no gateway has taken a heartbeat for three seconds. The gateway's limits on a silent server are the long ones: 2 minutes before a reply begins, 30 seconds in the middle of one.

### 22. The link between two clouds breaks under load

Twelve clients ask at once. Each reply takes three seconds. Eight replies stream, four of them from the far servers, and four requests wait in line. Then the link is cut. Nothing is closed by it: every connection through the link stays open, and nothing more arrives in either direction. The far servers keep running and keep writing their replies into a link that passes nothing.

- What do the four clients whose replies were streaming from the far servers see? How long after the cut?
- The gateway is still connected to the far servers and no error has come back. What tells it that something is wrong, and how long does that take?
- What happens to the four requests that were waiting?
- The far servers cannot be reached by anyone. What becomes of them, and who pays for them until then?
- Had the far servers been reading a long prompt in silence, with the link working, would the gateway have treated them the same way?

Your prediction:

```
go test ./test/failure -run TestLinkBetweenTwoCloudsBreaksUnderLoad -v
```

