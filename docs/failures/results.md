# Failure results (spoiler)

> **Stop.** This file says what happened in each scenario of [predictions.md](predictions.md). Write your prediction first.

Observed on 28 Dec 2026 with one gateway and the in-memory waiting line. Scenario 1 was run again after the gateway learned to retry (three tries per request, and a model server may be silent for two minutes). Scenarios 2 to 5 were observed before that and not run again; no model server fails in them, so retries should not change them. Results will change again with the Redis line, and this file is updated then. Times are from one laptop-sized machine and will differ on yours.

<br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br>

## 1. A model server is killed while replies stream from it

| Client | Saw |
| --- | --- |
| The two on the killed server | `200`, the first tokens of the reply, then an `upstream_error` event and the end of the stream with no `[DONE]`, within a few milliseconds of the kill |
| The two on the other server | Their whole replies, three seconds after they asked, as if nothing had happened |
| The two waiting in line | Their whole replies, six seconds after they asked. They never saw an error |

Afterwards the gateway held no slot and no tokens. No client hung.

**The two that were waiting were sent to the dead server first.** When the killed server's two replies ended, its two slots were freed. The line gave them to the next two requests, and it picks the server with the most free room. A dead server always has the most free room. Both were refused at once ("connection refused"). Neither had been sent any of its reply, so the gateway put each one back in line and told the line to avoid the dead server. They waited three seconds for the two replies on the live server to finish, then ran there for three more.

**Before the gateway retried, those two failed.** They got `502 upstream_error` within a few milliseconds of the kill, although a healthy server was running. Until something marks a dead server as dead, it swallows every request sent its way, faster than a healthy server could, because failing is quick. This is why the review of the skeleton found that one dead server took the whole gateway down (six of six requests failed).

**Retries hide the dead server. They do not remove it.** Every new request is still sent there first and pays one refused try, which shows as `gateway_server_failures_total` climbing while clients see nothing. Health checks that drop a dead server from the list are phase 3. The two replies that had already begun cannot be retried without the client noticing, because their first tokens were already sent. Hiding that is the failover work of phase 3.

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

| Gateway is told | Replies | Total time | Requests that waited inside the server | Requests preempted |
| --- | --- | --- | --- | --- |
| 4,000 tokens (the truth) | 8 of 8 whole | 3.7 s | 0 | 0 |
| 8,000 tokens | 8 of 8 whole | 3.2 s | 5 | 2 |

Nothing failed and nothing was cut short. The wrong number was even a little quicker. The only signs were two counts on the model server.

**What the server does with a request it has no room for.** It makes it wait, in one of two ways.

- A request starts only when its whole prompt fits, in order of arrival. The gateway sent four at once, three prompts fitted, and the fourth waited inside the server. Everything that arrived behind it waited too.
- Three prompts fitted, but three finished replies did not. When the growing replies passed 4,000 tokens, the server preempted the newest running request: it threw away what that request had computed, put it at the front of its line, and computed it again from the start later.

With the true number, the gateway let two requests through at a time and neither of these happened.

**Why it was no slower.** The same work was done either way. The waiting moved out of the gateway's line and into the server's, and for a short burst three requests sharing the server beat two.

**Why it still matters.** A request waiting in the gateway's line costs nothing and can be reordered, so a person's question can go first. A request waiting inside the server has already been given a slot by the gateway, is served strictly in order of arrival, and cannot be overtaken. A preempted one also has to be computed twice. Scenario 5 shows what that costs when the load does not stop.

## 5. The same mistake under a steady load

| Model servers really hold | Requests finished in 20 s | Swarm, 95th percentile | Swarm, slowest | Person, average | Waited inside a server | Preempted |
| --- | --- | --- | --- | --- | --- | --- |
| 8,000 tokens (what the gateway is told) | 1,007 | 0.53 s | 0.63 s | 0.25 s | 0 | 0 |
| 4,000 tokens | 575 | 0.93 s | 1.04 s | 0.58 s | 286 of 290 on one server | 1 |

No request failed in either run. With half the memory, a little over half as many requests finished and every request took about twice as long.

**Almost every request waited twice.** The gateway believed there was room, so it gave out slots freely, and the requests then queued again inside the model servers. 286 of the 290 requests on one server could not start when they arrived.

**The person waited as long as the swarm.** Their average went from a quarter of a second to over half a second. The gateway's line can put a person first. The line inside a model server is first come, first served, and by then the gateway has no say. An overfilled server quietly switches the fairness rule off.

**It reports no errors.** Every reply arrived whole and every status was `200`. A dashboard of error rates would show a healthy cluster. The signs are requests waiting inside the model servers, the preemption count, and request times.

**Few preemptions, because replies here are short.** A preemption needs running replies to outgrow memory. In this load a reply is 30 tokens on a prompt of over a thousand, so requests mostly failed to start, and only one was preempted. Long replies on a full server would shift the balance toward preemptions, as in scenario 4.

## 6 to 12

Not run yet. They wait for retries and timeouts in the gateway, and for the Redis waiting line.

## What the fake model server assumes

These results are only as true as the fake. It follows the rules of vLLM's scheduler as read from its source on 28 Dec 2026: a request starts only when its whole prompt fits, requests start in order of arrival, a running request that cannot grow makes the newest running request give way, and a preempted request goes to the front of the line and is computed again from the start. It also assumes that a repeated start of a prompt costs no time to read. None of this has been checked on a real GPU. That check belongs to phase 2.
