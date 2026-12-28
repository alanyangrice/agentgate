# Failure results (spoiler)

> **Stop.** This file says what happened in each scenario of [predictions.md](predictions.md). Write your prediction first.

Observed on 28 Dec 2026 on phase 1 as merged: one gateway, the priority waiting line, up to three tries per request before any reply text, and a limit on how long a model server may stay silent. Scenarios 9, 10 and 12 run with Redis, where the gateway records the slots it holds. Scenarios 1 to 12 otherwise run without it. Scenarios 13 to 19 were added with the second gateway and observed the same day. Times are from one laptop-sized machine and will differ on yours.

<br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br>

## 1. A model server is killed while replies stream from it

| Client | Saw |
| --- | --- |
| The two on the killed server | `200`, the first tokens of the reply, then an `upstream_error` event and the end of the stream with no `[DONE]`, within a few milliseconds of the kill |
| The two on the other server | Their whole replies, three seconds after they asked, as if nothing had happened |
| The two waiting in line | Their whole replies, six seconds after they asked. They never saw an error |

Afterwards the gateway held no slot and no tokens. No client hung.

**The two that were waiting were sent to the dead server first.** When the killed server's two replies ended, its two slots were freed. The line gave them to the next two requests, because the dead server was now the only one with a free slot, and nothing had taken it off the list. Both were refused at once ("connection refused"). Neither had been sent any of its reply, so the gateway put each one back in line and told the line to avoid the dead server. They waited three seconds for the two replies on the live server to finish, then ran there for three more.

**Before the gateway retried, those two failed.** They got `502 upstream_error` within a few milliseconds of the kill, although a healthy server was running. Until something marks a dead server as dead, it swallows every request sent its way, faster than a healthy server could, because failing is quick. This is why the review of the skeleton found that one dead server took the whole gateway down (six of six requests failed).

**Retries hide the dead server. They do not remove it.** A new request is still sent there whenever it is the server with room, or the one the request's conversation prefers, and pays one refused try, which shows as `gateway_server_failures_total` climbing while clients see nothing. Since phase 3 a server that registered itself is dropped from the list after three seconds of silence (design note 15). The servers in this scenario are named in the config file, and those are never dropped. Dropping a server because its requests fail is part of the failover work. The two replies that had already begun cannot be retried without the client noticing, because their first tokens were already sent. Hiding that is the failover work of phase 3.

## 2. The gateway is killed while replies stream through it

| Client | Saw |
| --- | --- |
| The four with replies streaming | `200`, then the connection closed in mid-stream: no error event and no `[DONE]` |
| The two waiting in line | The connection closed with no reply at all |

The test kills the gateway once the first text of all four replies has gone out. The gateway sends a client nothing before the first text of its reply, so a client whose reply had not started yet sees the same as the two in line.

Both model servers stopped generating within a few milliseconds and counted two canceled replies each. The restarted gateway held nothing, and the first request after the restart got a whole reply in a few milliseconds.

**A dead gateway cannot say goodbye.** The clients get no error event, because the program that would write it is gone. All a client can go on is that the stream ended without `[DONE]`, which is why that closing line matters.

**The model servers stopped only because the operating system was still alive.** `kill -9` ends the program, and the kernel then closes its connections, which tells the model servers their caller has left. If the gateway's whole machine lost power or its network, nothing would be sent, and a model server would keep generating for a caller that no longer exists until some timeout noticed. This test cannot stage that on one machine. It matters from phase 2 on, when the gateway and the GPU are different machines.

**The restart was clean because this test runs without Redis.** The count of slots in use was in the gateway's memory and died with it. With Redis, the dead gateway's slots stay recorded there until their leases run out. That is scenario 12.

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
| 8,000 tokens (what the gateway is told) | 850 | 0.68 s | 0.71 s | 0.03 s | 0 | 0 |
| 4,000 tokens | 484 | 1.24 s | 1.38 s | 0.20 s | 243 of 247 on one server | 1 on that server |

No request failed in either run. With half the memory, a little over half as many requests finished and a swarm request took almost twice as long.

These numbers were measured again after the fake's prompt cache was limited by its memory (phase 3). At these sizes a server can no longer keep the agents' conversations, so almost nothing is found cached (2% of prompt tokens) and both rows are slower than they were when the fake remembered everything.

**Almost every request waited twice.** The gateway believed there was room, so it gave out slots freely, and the requests then queued again inside the model servers. 243 of the 247 requests on one server could not start when they arrived.

**The person waited seven times as long, though the gateway put them first.** In the first run the person's question goes to the front of the gateway's line and is answered in 0.03 seconds, which is what it takes on an idle server. In the second run it still goes to the front of the gateway's line, and then waits inside the model server behind swarm requests that got there first: 0.20 seconds on average and 0.44 at worst. The line inside a model server is first come, first served, and by then the gateway has no say. An overfilled server quietly weakens the fairness rule.

**It reports no errors.** Every reply arrived whole and every status was `200`. A dashboard of error rates would show a healthy cluster. The signs are requests waiting inside the model servers, the preemption count, and request times.

**Almost no preemptions, because replies here are short.** A preemption needs running replies to outgrow memory. In this load a reply is 30 tokens on a prompt of over a thousand, so requests failed to start and only one or two in a run had to be preempted. Long replies on a full server would shift the balance toward preemptions, as in scenario 4.

## 6. A model server fails the way vLLM does

The client saw `200`, the first five tokens, then an `upstream_error` event that said "the model server failed: it reported: fake server told to fail mid-reply", and the end of the stream with no `[DONE]`. The gateway counted the request as `server_failed` and not as completed. The slot came back.

**A healthy connection and a closing `[DONE]` do not make a reply complete.** The model server sent both. The gateway reads every event for an `error` field, and once it has seen one it never passes the server's `[DONE]` on. Before this check existed, the gateway passed the stream through as it came and counted it as completed. A client would have taken five tokens for the whole answer.

**The gateway did not try again.** Five tokens were already with the client. A second try would write a different reply, and it cannot be glued onto the first five tokens. So the client has to ask again. For an unattended swarm that means the agent must retry by itself when it sees this error event. That has not been checked against real OpenCode yet. It is listed in `docs/design.md`.

## 7. A model server goes silent in mid-reply

With the limit on silence set to 500 ms, the client saw `200`, the first five tokens, and 504 ms after it asked an `upstream_error` event that said "the model server failed: it sent nothing for 500ms". The stream ended with no `[DONE]`. The model server counted one canceled reply and stopped. The slot came back.

**Only a clock ends a silence.** The connection was healthy the whole time. The network had nothing to report, and neither side would ever have closed it. Without the limit, the client waits forever and the slot is never freed.

**The limit is a trade-off, and the default is two minutes.** A model server reading a very long prompt also sends nothing until its first token, and so does one that has been preempted. A short limit would cut those off though they are alive. A long limit means a client of a stuck server waits that long before it hears anything. With the default, the client in this scenario would have waited two minutes.

## 8. One of two model servers is broken

| The broken server | Clients | Tries that failed on it |
| --- | --- | --- |
| Answers `500` to everything | 12 of 12 got a whole reply | 10 |
| Accepts requests and never answers (silence limit 300 ms) | 12 of 12 got a whole reply | 2 |
| Is dead | 12 of 12 got a whole reply | 10 |

No client noticed anything except time. Every failure came before any reply text, so the gateway tried the request again on the other server.

**Ten of twelve requests went to the broken server first.** A server that fails fast gives its slot back at once, so it always has room. When two servers have room, a hash of the conversation picks one (design note 16). The twelve clients here send the same prompt, so to the line they are one conversation, and its hash puts the broken server first. With twelve different prompts about half would be expected to try it first. That was not measured. Each of those requests paid for a failed try and a wait of up to a quarter of a second before the next one.

**The silent server spoiled only two tries, and it is still the worst of the three.** Its two slots stayed taken by the two requests that were stuck on it, so the line sent everyone else to the healthy server. But those two clients waited out the whole limit on silence before their second try. Here that was 300 ms. With the default it is two minutes.

**What is missing is the same as in scenario 1.** The gateway learns that a server is broken one failed try at a time and forgets it for the next request. Health checks are phase 3.

## 9. Every model server fails every request

The client got `502 upstream_error`, "the model server failed: it answered 500 Internal Server Error", 0.63 seconds after it asked. The model servers were asked three times.

Afterwards the request was in Redis, as one entry in the stream `gateway:dead_letters`:

```
request_id     req_d124b53baa29768e31dd2a6e   (the X-Request-Id the client was sent)
source         laptop
priority       interactive
model          fake-model
attempts       3
prompt_tokens  9
reason         it answered 500 Internal Server Error
failed_at      2026-12-28T05:26:05Z
```

Read it with `redis-cli XRANGE gateway:dead_letters - +`.

**Three tries, then stop.** A request that can never succeed must not go round forever, taking a slot each time. The wait between tries doubles, up to a quarter of a second and then up to half a second, and a random part of each wait is cut off so that requests that failed together do not all come back together.

**The dead letter is evidence for a person. It is not a second chance.** Nothing reads the stream and tries the request again. The record holds no prompt text, only who asked, how big it was and why it failed. The client was told `502` and has to decide for itself what to do.

## 10. Redis is stopped under load

| Redis | Replies | The last of the eight sent while it was lost took | The gateway's slots in Redis before, during, after |
| --- | --- | --- | --- |
| Stops | 16 of 16 whole | 4.09 s | 4, none, 2 |
| Stays up and stops answering | 16 of 16 whole | 4.44 s | 4, none, 2 |

All 16 replies arrived whole both times: the four that were streaming, the four that were waiting, and the eight sent while Redis was lost. `/debug/admission` kept answering. Nothing was held afterwards. Sixteen one-second replies on four slots take four seconds, so the stopped Redis cost the clients nothing that can be measured.

Before Redis was lost, it recorded the four slots in use. While it was lost the gateway could not renew its list, and after the two-second lease the list was gone from Redis. When Redis came back, two more clients asked, and their two slots appeared in Redis while the replies were still running.

**Nothing was lost, because Redis never held the line.** A waiting request is an open connection to one gateway, so the line stays in that gateway's memory. Redis holds only a copy of which slots each gateway has taken. While Redis was gone, the gateway decided from its own list, in the same order as before. With one gateway its own list is the whole truth.

**Coming back needed no repair.** The gateway keeps trying Redis in the background, and the first call that gets through publishes its whole list again. Redis had in fact forgotten the gateway by then, which is the same as a Redis that restarted empty.

**A Redis that stops answering is worse than one that stops.** A stopped Redis refuses a connection at once, so the gateway knows at once. One that has stopped answering holds each call until the gateway's own limit of one second runs out. Only the call that is under way when Redis freezes has to wait that out. After it the gateway serves from its own list and tries Redis only in the background. In this run the last reply arrived about a third of a second later than with a stopped Redis. A dependency that is slow costs more than one that is down, and only a time limit on every call turns the first into the second.

**With two gateways this would not be safe.** Each one would count only its own slots, and together they could give out every slot twice. A server would be overfilled, which is the mistake of scenarios 4 and 5. What two gateways should do while Redis is down is a phase 3 question.

## 11. A person asks a quick question while a 20-agent swarm fills the servers

| Setup | The person waited | Swarm requests still waiting then |
| --- | --- | --- |
| One of four slots kept for people (the test) | 0.05 s | 17 |
| No slot kept for people | 1.04 s | 12 |
| The person asks with the swarm's key (one slot still kept for people) | 6.21 s | 0 |

The swarm finished in every run, and all 20 replies arrived whole.

**The kept slot is what makes it instant.** The swarm may take three of the four slots, so one was free when the person asked.

**Going first in line is not enough.** With no slot kept, the person still went ahead of all the waiting swarm requests, and still had to wait for a running swarm reply to finish. Here that is one second. A real agent's reply can run for minutes. A priority line shortens the wait to one reply. Only a free slot removes it.

**Without priority the person is one more agent.** With the swarm's key the question waited behind all twenty requests, which ran three at a time while the slot kept for people stood empty.

**What the kept slot costs.** The swarm ran three at a time, and its 20 replies took about seven seconds where four at a time takes five. That slot is idle whenever no person is asking.

The second and third rows were made by changing the test by hand. The test fails on both. How fast "promptly" must be is open question 8.

## 12. The gateway is killed while it holds slots in Redis

The model servers stopped generating as soon as the gateway died, as in scenario 2. The restarted gateway still saw all four slots as taken, though it was running nothing. The one new request waited 2.05 seconds, which is the lease of two seconds, and then got a whole reply. Nothing was held afterwards.

**Nobody freed the slots.** Each gateway's list of slots in Redis counts only until a use-by time, and the gateway pushes that time forward while it is alive. The dead gateway stopped, its list went out of date, and the restarted gateway ignored it from then on. No one had to notice the crash or clean up after it.

**The price is idle capacity after a crash.** For up to one lease, slots that nobody is using stay booked. With the default lease of fifteen seconds, every request that arrives after a crash and restart can wait that long while the model servers sit idle.

**A short lease has its own danger.** A gateway that is alive but stalls for longer than the lease looks dead. Its slots are given away while it is still using them, and the server is overfilled. How long the lease should be is open question 7.

## Two gateways

The answer to the question before scenario 13: the first gateway in the front door's list answers every request, and the second answers none while the first is healthy. The test checks that the standby has handled nothing.

## 13. One of two gateways is killed under load

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | `200`, the start of the reply, then an error event (`upstream_error`, 502) and no `[DONE]`, about 45 ms after the kill |
| 4 that were waiting in line | A whole reply from the second gateway, and no sign that anything happened. After 2.2 seconds without Redis, 4.2 seconds with it |
| 6 that asked after the kill | Whole replies from the second gateway |

No model server ran more than two replies at once, and nothing was held afterwards.

**A request that has been sent nothing can change gateways unseen.** The gateway sends no status and no text until the first text of a reply exists (design note 13). So when its connection broke, the front door still had the whole request and sent it to the second gateway. The client only waited longer.

**A reply that has begun cannot.** Part of it is already with the client. The front door ends it the way the gateway ends a reply when a model server dies, so the client can tell it from a whole one.

**With Redis, the takeover waits for the lease.** The dead gateway's four slots stayed booked in Redis for the two-second lease, as in scenario 12, so the four moved requests waited two seconds longer. With the default lease that is up to fifteen seconds. Without Redis the second gateway knows nothing of the dead one's slots, and the model servers were free the moment it died.

## 14. The killed gateway comes back

The request sent the moment the first gateway was up again was still answered by the second. The front door went back to the first gateway 250 ms after it started, which is three health checks 100 ms apart. The three-second reply running through the second gateway finished whole, there. With Redis, the first gateway started by counting one slot in use: the one the second gateway held.

**Going back is a rule, not a reflex.** A gateway that has just started is not used until it has passed three checks in a row. That keeps a gateway that crashes in a loop out of use, and gives a new one time to hear from the model servers.

**Why go back at all.** Each client has its own front door, and they do not talk to each other. A fixed order is the only thing that makes them all pick the same gateway. If each stayed with whichever gateway last worked, two clients could end up on different gateways for good.

**The slot count is the one thing the two share.** For a moment both gateways held requests. Redis is what told the first gateway that a slot was taken by a reply it had never seen.

## 15. A gateway freezes under load

Nothing broke, so no client found out by itself. The front door did, by its health checks: two in a row got no answer, 260 ms after the freeze. Then:

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | The start of the reply, then an error event and no `[DONE]`, about 290 ms after the freeze |
| 4 that were waiting in line | A whole reply from the second gateway. After 2.4 seconds without Redis, 4.2 seconds with it |

When the gateway was allowed to run on, it found its clients gone and gave back everything it held.

**Silence needs a clock.** A killed process has its connections closed for it by the operating system. A frozen one, or one whose machine has dropped off the network, closes nothing. Only something that expects an answer by a certain time can tell. Here that is the health check.

**Refusing and saying nothing are told apart.** A gateway that refuses a check has stopped, or is stopping (scenario 19), and its replies end or finish by themselves. Only one that says nothing has its running replies ended by the front door, because they would otherwise wait for ever.

**The model servers were filled twice for a moment: one ran 4 replies with 2 slots.** A frozen gateway cannot hang up on the model servers, so they went on generating its four replies for nobody. Without Redis the second gateway knew nothing of them and started the four moved requests at once. With Redis the frozen gateway's list kept the slots booked, but only for the lease of two seconds, and the replies it could no longer renew for were not quite done. This is the dangerous side of the lease from scenario 12, seen for real. No reply was lost. The servers were slower for as long as the orphaned replies ran. A longer lease closes the gap and makes scenario 13 slower (open question 7).

## 16. A model server dies while two gateways run

Both gateways dropped the dead server from their lists within the drop time of one second, each on its own. The request sent to each gateway got a whole reply from the server that was left.

**Neither gateway tells the other, and neither asks Redis.** Every model server sends its heartbeat to every gateway. Each gateway notices the silence by itself. So the list of servers survives a Redis outage, and the standby gateway already has it when it takes over.

## 17. Redis stops while two gateways run

| Step | Saw |
| --- | --- |
| 1. Twelve clients through the front door, Redis down | 12 whole replies, all from the first gateway. No model server ran more than 2 at once |
| 2. Eight clients straight to each gateway, Redis down | 16 whole replies. One model server ran 4 at once, with 2 slots |
| 3. Redis back, four clients straight to each gateway | 8 whole replies. 4 slots recorded in Redis. No model server ran more than 2 at once |

**With one gateway in use, a Redis outage changes nothing.** Redis only ever held a copy of what each gateway already knows about itself. With one gateway doing all the work, its own count is the whole count.

**With both in use and no Redis, a server can be filled once per gateway.** Each gateway kept to two slots by its own count, so a server ran four. No reply was lost or wrong. The server made the extra ones wait or pause, which is slower. The front door is what makes this case rare, and nothing else guards against it (open question 19 has the alternatives and what they cost).

**Nothing is repaired when Redis returns.** Each gateway asks now and then whether Redis is back, and its next call writes its whole list there again.

## 18. Both gateways are used at once

All 24 replies arrived whole, and no model server ran more than two at once.

**The hard limit holds across gateways, the order does not.** Taking a slot is one step inside Redis, so two gateways can never both take the last one. But there are two lines here, and each is fair only inside itself. Between a request waiting at one gateway and a request waiting at the other, it is whoever asks Redis first. That is why the front door uses one gateway at a time (design note 23).

## 19. The gateway in use is told to stop, as for a planned restart

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | A whole reply from the stopping gateway, after 2.1 seconds, as if nothing had happened |
| 4 that were waiting in line | A whole reply from the second gateway. After 2.3 seconds without Redis, 4.3 seconds with it |
| 4 that asked during the shutdown | Whole replies from the second gateway |

No client saw an error. The first gateway ended by itself once its four replies were done. With Redis, no model server ran more than two replies at once while both gateways held slots.

**Told to stop is not the same as killed.** A gateway that gets `SIGTERM` closes its door to new connections and finishes the replies it has begun. The front door sees the closed door, sends new requests to the other gateway, and leaves the running replies alone.

**The waiting requests are moved, because they can be.** They had been sent nothing, so the front door took them to the second gateway, as in scenario 13. Left where they were, they would have had no future: a stopping gateway takes no heartbeats, so it soon lists no model server.

**So the gateways can be upgraded one at a time while agents run.** Compare scenario 2, where the only gateway was killed and every client lost its request.

**With Redis the moved requests waited for the slots, not for a lease.** The stopping gateway was alive and kept renewing, and gave each slot back as its reply ended. Without Redis the second gateway did not know those slots were taken and started at once, which overfills the servers for the length of the shutdown.

## What the fake model server assumes

These results are only as true as the fake. It follows the rules of vLLM's scheduler as read from its source on 28 Dec 2026: a request starts only when its whole prompt fits, requests start in order of arrival, a running request that cannot grow makes the newest running request give way, and a preempted request goes to the front of the line and is computed again from the start. It also assumes that a repeated start of a prompt costs no time to read, and that the cache shares the server's memory and lets go of what was used longest ago. None of this has been checked on a real GPU. That check belongs to phase 2.
