# Failure predictions

For each scenario, write what you think will happen **before** you run it. Then run it and compare. The gaps between prediction and result are the material for the writeup.

Do not open these until you have written your prediction, because they give the answers away:

- [results.md](results.md), the observed results
- `test/failure/failure_test.go`, the tests themselves

Every command prints what it does and what each client saw. The first run takes about a minute, because it builds the programs with the race detector.

Scenarios 9, 10 and 12 need Redis. Start one with `make redis`. Without `REDIS_URL` those three are skipped.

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
