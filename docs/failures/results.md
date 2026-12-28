# Failure results (spoiler)

> **Stop.** This file says what happened in each scenario of [predictions.md](predictions.md). Write your prediction first.

Observed on 28 Dec 2026 on the skeleton plus this piece: one gateway, the in-memory waiting line, one try per request, no timeouts. Results will change as retries, timeouts and the Redis line are merged, and this file is updated then. Times are from one laptop-sized machine and will differ on yours.

<br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br>

## 1. A model server is killed while replies stream from it

| Client | Saw |
| --- | --- |
| The two on the killed server | `200`, the first tokens of the reply, then an `upstream_error` event and the end of the stream with no `[DONE]`, within a few milliseconds of the kill |
| The two on the other server | Their whole replies, three seconds after they asked, as if nothing had happened |
| The two waiting in line | `502 upstream_error`, "connection refused", within a few milliseconds of the kill |

Afterwards the gateway held no slot and no tokens. No client hung.

**The surprise is the two that were waiting.** They had not started, a healthy server was running, and they still failed at once. When the killed server's two replies ended, its two slots were freed. The line gave them to the next two requests, and it picks the server with the most free room. A dead server always has the most free room. Until something marks it as dead, it swallows every request sent its way, faster than a healthy server could, because failing is quick. This is why the review found that one dead server takes the whole gateway down (six of six requests failed).

What changes this: retries that avoid the server that just failed (the gateway streaming piece), then health checks that drop a dead server from the list (phase 3). The two replies that had already begun cannot be retried without the client noticing, because their first tokens were already sent. Hiding that is the failover work of phase 3.

## 2. The gateway is killed while replies stream through it

| Client | Saw |
| --- | --- |
| The four with replies streaming | `200`, then the connection closed in mid-stream: no error event and no `[DONE]` |
| The two waiting in line | The connection closed with no reply at all |

Both model servers stopped generating within a few milliseconds and counted two canceled replies each. The restarted gateway held nothing, and the first request after the restart got a whole reply in a few milliseconds.

**A dead gateway cannot say goodbye.** The clients get no error event, because the program that would write it is gone. All a client can go on is that the stream ended without `[DONE]`, which is why that closing line matters.

**The model servers stopped only because the operating system was still alive.** `kill -9` ends the program, and the kernel then closes its connections, which tells the model servers their caller has left. If the gateway's whole machine lost power or its network, nothing would be sent, and a model server would keep generating for a caller that no longer exists until some timeout noticed. This test cannot stage that on one machine. It matters from phase 2 on, when the gateway and the GPU are different machines.

**The restart was clean because the line lives in the gateway's memory**, so it died with the gateway. With the Redis line, the dead gateway's slots stay in Redis until their leases run out. That is scenario 12.

## 3. Eighty clients give up at random moments

In one run, 32 clients got a whole reply and 48 gave up first. The gateway counted 32 completed and 48 canceled, which is all 80, each once. No slot and no tokens were held afterwards, the model servers were idle, and a request sent after the storm got a whole reply. The model servers generated to the end only the replies that were delivered.

**One detail.** A first version let clients give up after any time from zero. Then about 2 of the 80 were never counted by the gateway at all. They had hung up before their request arrived, so there was nothing to count. The test now waits at least 50 ms.

## 4. The gateway is told the servers have twice their memory

| Gateway is told | Replies | Total time | Requests the server paused |
| --- | --- | --- | --- |
| 4,000 tokens (the truth) | 8 of 8 whole | 4.13 s | 0 |
| 8,000 tokens | 8 of 8 whole | 4.16 s | 2 or 3 |

Nothing failed and nothing was cut short. The total time barely moved. The only sign was the model server's preemption count.

**Why it was no slower.** With the true number, two requests ran at a time and the rest waited in the gateway's line. With the wrong number, four were sent at once, the server ran out of memory, paused the newest ones and made them wait inside the server. The waiting moved from the gateway into the GPU. For a short burst the total work is the same, plus the cost of reading a paused request's prompt again.

**Why it still matters.** A request waiting in the gateway's line costs nothing and can be reordered, so a person's question can go first. A request paused inside the server has already taken a slot, cannot be reordered, and has to be computed again. Scenario 5 shows what that does when the load does not stop.

## 5. The same mistake under a steady load

| Model servers really hold | Requests finished in 20 s | Slowest swarm request | 95th percentile, swarm | Requests paused |
| --- | --- | --- | --- | --- |
| 8,000 tokens (what the gateway is told) | 983 | 0.70 s | 0.51 s | 0 |
| 4,000 tokens | 527 | 13.2 s | 1.27 s | 22 on one server |

No request failed in either run. With half the memory, about half as many requests finished, and one request took 13 seconds where the slowest had been under one.

**The newest request is the one that suffers.** When memory runs out the server pauses its newest request. Under a steady load there is always a newer one arriving, the server stays full, and the same unlucky request can be paused again and again while older ones finish. Most requests are a little slower and a few are terribly slow. An average would hide this, which is why the table has the slowest request beside the 95th percentile.

**It reports no errors.** Every reply arrived whole and every status was `200`. A dashboard of error rates would show a healthy cluster. The signs are the preemption count and the long tail of request times.

## 6 to 12

Not run yet. They wait for retries and timeouts in the gateway, and for the Redis waiting line.

## What the fake model server assumes

These results are only as true as the fake. It assumes that a vLLM server out of memory pauses its newest request and recomputes it in full once there is room, that it never fails or cuts a reply for lack of memory, and that a repeated start of a prompt costs no time to read. The first two follow vLLM's documentation and source. None of the three has been checked on a real GPU. That check belongs to phase 2.
