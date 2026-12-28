# Failure predictions

For each scenario, write what you think will happen **before** you run it. Then run it and compare. The gaps between prediction and result are the material for the writeup.

Do not open these until you have written your prediction, because they give the answers away:

- [results.md](results.md), the observed results
- `test/failure/failure_test.go`, the tests themselves

Every command prints what it does and what each client saw. The first run takes about a minute, because it builds the programs with the race detector.

## Ready to run

### 1. A model server is killed while replies stream from it

Two model servers with two slots each. Six clients ask at once, so four replies are streaming and two requests wait in line. Each reply takes three seconds. One model server is then killed with `kill -9`.

- What do the two clients whose replies came from the killed server see?
- What do the two clients on the other server see?
- What happens to the two requests that were waiting in line?
- What does the gateway hold afterwards?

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

## Waiting for other pieces

These can be predicted now. They can be run once the gateway's retries and timeouts, and the Redis waiting line, are merged. The results file will be filled in then.

### 6. A model server fails the way vLLM does

In mid-reply the server sends an error event and then still ends the stream with `[DONE]`, on a healthy connection.

- What should the client see, and how does it tell this from a complete reply?
- What does the gateway count the request as?

Your prediction:

### 7. A model server goes silent in mid-reply

The connection stays open and nothing more arrives.

- How long does the client wait, and what ends the wait?
- What happens to the slot?

Your prediction:

### 8. One of two model servers fails every request

- What do clients see?
- How many requests reach the broken server?

Your prediction:

### 9. Every model server fails every request

- How many times is one request tried, and how long does that take?
- Where can the request be found afterwards?

Your prediction:

### 10. Redis is stopped under load

- Do requests in flight finish? Are new ones served?
- What is lost while Redis is down, and what happens when it comes back?

Your prediction:

### 11. A person asks a quick question while a 20-agent swarm fills every slot

- How long does the person wait for the first token?
- Does the swarm still finish?

Your prediction:

### 12. The gateway is killed while it holds slots in Redis

- When do those slots become free?
- What does a second request see in the meantime?

Your prediction:
