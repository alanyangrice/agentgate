# Failure results (spoiler)

> **Stop.** This file says what happened in each scenario of [predictions.md](predictions.md). Write your prediction first.

Observed on 28 Dec 2026: one gateway, the priority waiting line, up to three tries per request, and limits on how long a model server may stay silent. Scenarios 9, 10 and 12 run with Redis, where the gateway records the slots it holds. Scenarios 1 to 13 otherwise run without it. Times are from one laptop-sized machine and will differ on yours.

Scenarios 1, 6, 7 and 8 were observed again after failover was added in phase 3, and scenario 13 is new with it. Each of those says what happened before as well, because the difference is the lesson. If you predicted from the phase 1 gateway, compare with the "before" paragraphs.

Scenarios 14 to 21 were added with the second gateway, and observed with failover in place.

Scenario 22 was added with model servers in two clouds, and observed on 29 Dec 2026. Scenarios 1 to 21 were run again that day, because the gateway gained a rule about servers whose heartbeats stop: every one passed, and the times of scenarios 16 and 21, where a gateway is frozen and wakes to find its servers' heartbeats late, are as written here.

<br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br><br>

## 1. A model server is killed while replies stream from it

| Client | Saw |
| --- | --- |
| The two on the killed server | `200` and their whole replies, each token once, 6.2 seconds after they asked. No error |
| The two on the other server | Their whole replies, 3.1 seconds after they asked, as if nothing had happened |
| The two waiting in line | Their whole replies, 9.3 seconds after they asked. They never saw an error |

Afterwards the gateway held no slot and no tokens. No client hung, and none could tell that a server had died, except by the clock.

**The two cut replies were finished by the server that lived.** The gateway had sent each client the first tokens. It asked the other server to write on from exactly those tokens, and joined what came back onto the stream the client was already reading (design note 19). That server was asked to write on twice, and `gateway_reply_resumes_total` went to 2.

**They finished late because the other server was full.** It has two slots, and both were busy until second 3. The two cut replies waited for them, then ran for the three seconds they still needed. Failover moves the work. It does not make capacity: one server now did the work of two.

**The two that were waiting were sent to the dead server first.** When the killed server's two replies ended, its two slots were free, and nothing had taken it off the list. Both waiting requests were sent there and refused at once ("connection refused"). Neither had been sent any of its reply, so each was put back in line, avoiding the dead server. They ran last, from second 6 to 9.

**After that the dead server got nothing more.** Four tries had failed on it: the two cut replies and the two refusals. Three in a row is the limit, so the gateway set it aside (design note 21). The servers in this scenario are named in the config file and are never dropped for silence, so before, every later request sent its way would have paid for a refused try, for as long as it stayed dead.

**Before failover (phase 1).** The two clients on the killed server saw `200`, the first tokens, then an `upstream_error` event and the end of the stream with no `[DONE]`, within milliseconds of the kill. An agent would have stopped there. The two waiting requests finished at second 6, because the cut replies were not competing with them for the live server.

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

## 6. Model servers fail the way vLLM does

**The 12-token reply** arrived whole: `200`, twelve tokens, each once, then `[DONE]`, 0.5 seconds after the client asked. Three tries worked on it. The first server wrote five tokens and failed. The second was asked to write on from those five, wrote five more and failed. The third was asked to write on from ten, wrote the last two and finished. The client saw one reply with one reply ID.

**The 50-token reply** did not: the client saw `200`, fifteen tokens, each once, then an `upstream_error` event that said "the model server failed: it reported: fake server told to fail mid-reply", and the end of the stream with no `[DONE]`. Three tries of five tokens are fifteen, and three tries is the limit. The gateway counted one request completed and one `server_failed`. Every slot came back.

**A healthy connection and a closing `[DONE]` do not make a reply complete.** The model server sent both, every time. The gateway reads every event for an `error` field, and once it has seen one it never passes the server's `[DONE]` on. Without that check a client would take five tokens for the whole answer.

**Each try makes progress, so the limit on tries is a limit on how broken things may be.** A try that writes on keeps what the tries before it produced. Three servers that each die once cost a reply nothing but time. Servers that die every time, as here, are a broken cluster, and at some point the client has to be told.

**When it does fail, the client must retry by itself.** For an unattended swarm that means OpenCode has to ask again when it sees this error event. That has not been checked against real OpenCode yet. It is listed in `docs/design.md`.

**Before failover (phase 1).** One server, a 50-token reply: the client saw five tokens and the error event. The gateway did not try again, because a second try would have written a different reply from the start, and the client already held five tokens.

## 7. Model servers go silent in mid-reply

With the limit on silence in mid-reply set to 500 ms, and the limit before a reply begins left at a minute, the client got its whole 12-token reply, 1.6 seconds after it asked: five tokens, a pause, five more, a pause, and the last two with `[DONE]`. Both servers that went silent were told to stop and counted one canceled reply each. Every slot came back.

**Only a clock ends a silence.** The connection was healthy the whole time. The network had nothing to report, and neither side would ever have closed it. Without the limit, the client waits forever and the slot is never freed.

**The client's wait is the limit, once for each silence.** Two servers went silent, so the reply was late by two limits and the short waits between tries. That is why there are now two limits (design note 14). Before a reply begins, a server may be reading a long prompt, and the limit is two minutes. Once it has begun, a long gap is a hang, and the limit is 30 seconds. With the defaults this client would have waited a minute for its reply. With the single two-minute limit there was before, it would have waited four.

**Giving up on a silent server also stops it.** Dropping the call is what tells the model server to stop generating. A try the gateway has given up on never runs beside the one that replaces it.

**Before failover (phase 1).** One server: the client saw five tokens and, 504 ms after it asked, an `upstream_error` event that said "it sent nothing for 500ms".

## 8. One of two model servers is broken

| The broken server | Clients | Tries that failed on it | `GET /debug/servers` afterwards |
| --- | --- | --- | --- |
| Answers `500` to everything | 12 of 12 got a whole reply | 4 | `set_aside` |
| Accepts requests and never answers (silence limit 300 ms) | 12 of 12 got a whole reply | 2 | `serving` |
| Is dead | 12 of 12 got a whole reply | 4 | `set_aside` |

No client noticed anything except time. Every failure came before any reply text, so the gateway tried the request again on the other server.

**Four failures, then the broken server was left alone.** The twelve clients send the same prompt, so to the line they are one conversation, and its hash puts the broken server first. A server that fails fast gives its slot back at once, so it always has room. The third failure in a row set it aside (design note 21). A fourth try was already running there, since the server has two slots. The other requests went straight to the healthy server and paid nothing.

**The silent server spoiled only two tries, and it is still the worst of the three.** Its two slots stayed taken by the two requests that were stuck on it, so the line sent everyone else to the healthy server, and it never reached three failures. But those two clients waited out the whole limit on silence before their second try. Here that was 300 ms. With the default it is two minutes, because no reply had begun.

**Set aside is not forever.** After five seconds one request is sent to try the server, on a single slot. If it fails, the server rests for ten seconds, then twenty, then forty. If it works, the server is back. The broken servers here would cost one failed try every forty seconds for as long as they stay broken.

**Before failover (phase 1).** Ten of the twelve requests failed on the broken server first in the `500` and dead cases, and each paid for a failed try and a wait of up to a quarter of a second. The gateway learned that a server was broken one failed try at a time and forgot it for the next request.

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

## 13. A model server is killed at three points of a reply

The reply is 10 tokens of text and then a tool call that the model server sends in 20 pieces.

| Killed | The client saw | Behind it |
| --- | --- | --- |
| While it read the prompt, before any reply | The whole reply, 3.7 seconds after it asked | The request was sent again as it came. The other server read the prompt from the start |
| In the middle of the text, with 5 tokens sent | The whole reply, 1.7 seconds after it asked: ten tokens, each once, then the tool call | The other server was asked to write on from the five tokens |
| In the middle of the tool call, with all the text sent | The whole reply, 2.1 seconds after it asked: ten tokens, then the tool call, once and complete | The other server was asked to write on from the ten tokens. It wrote the call again from its first piece |

Each time the client got `200`, one reply, `[DONE]` and no error. The gateway counted one completed request and held nothing afterwards.

**The client never held half a tool call.** When the server died in the middle of the call, some of its pieces had already reached the gateway. None had reached the client. The gateway holds a call back from its first piece until the reply's finish event (design note 20). So the client had ten tokens of text and nothing else, which is a state another server can carry on from. Half a call is not: no server can be asked to finish one, and an agent that ran one would run a command with half its arguments.

**What it costs is the look of typing.** A client sees text appear as it is written, and a tool call all at once. An agent does nothing with a call until it is whole, so nothing is lost.

**The kill before the first token cost the most time, and is the oldest trick.** Nothing had been sent, so the request simply went again (phase 1 did this already). All the reading the dead server had done was lost.

**This is the fake.** The fake server writes on from a partial reply because it was written to. Whether a real model does it cleanly, in the middle of a sentence, after thinking, and into a tool call, is checked in phase 2 (open question 15).

## Two gateways

The answer to the question before scenario 14: the first gateway in the front door's list answers every request, and the second answers none while the first is healthy. The test checks that the standby has handled nothing.

## 14. One of two gateways is killed under load

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | `200`, the start of the reply, then an error event (`upstream_error`, 502) and no `[DONE]`, about 45 ms after the kill |
| 4 that were waiting in line | A whole reply from the second gateway, and no sign that anything happened. After 2.2 seconds without Redis, 4.2 seconds with it |
| 6 that asked after the kill | Whole replies from the second gateway |

No model server ran more than two replies at once, and nothing was held afterwards.

**A request that has been sent nothing can change gateways unseen.** The gateway sends no status and no text until the first text of a reply exists (design note 13). So when its connection broke, the front door still had the whole request and sent it to the second gateway. The client only waited longer.

**A reply that has begun cannot.** Part of it is already with the client. The front door ends it with the error event the gateway uses for a reply it cannot finish, so the client can tell it from a whole one. Compare scenario 13: a gateway carries a reply on when a model server dies, and the front door does not do that when a gateway dies. The client has to ask again.

**With Redis, the takeover waits for the lease.** The dead gateway's four slots stayed booked in Redis for the two-second lease, as in scenario 12, so the four moved requests waited two seconds longer. With the default lease that is up to fifteen seconds. Without Redis the second gateway knows nothing of the dead one's slots, and the model servers were free the moment it died.

## 15. The killed gateway comes back

The request sent the moment the first gateway was up again was still answered by the second. The front door went back to the first gateway 250 ms after it started, which is three health checks 100 ms apart. The three-second reply running through the second gateway finished whole, there. With Redis, the first gateway started by counting one slot in use: the one the second gateway held.

**Going back is a rule, not a reflex.** A gateway that has just started is not used until it has passed three checks in a row. That keeps a gateway that crashes in a loop out of use, and gives a new one time to hear from the model servers.

**Why go back at all.** Each client has its own front door, and they do not talk to each other. A fixed order is the only thing that makes them all pick the same gateway. If each stayed with whichever gateway last worked, two clients could end up on different gateways for good.

**The slot count is the one thing the two share.** For a moment both gateways held requests. Redis is what told the first gateway that a slot was taken by a reply it had never seen.

## 16. A gateway freezes under load

Nothing broke, so no client found out by itself. The front door did, by its health checks, which here run every 100 ms. Two in a row got no answer, 260 ms after the freeze, and it stopped sending the gateway anything new. Ten in a row, and it gave up on the replies running through it. Then:

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | The start of the reply, then an error event and no `[DONE]`, about one second after the freeze |
| 4 that were waiting in line | A whole reply from the second gateway. After 2.4 seconds without Redis, 4.2 seconds with it |

When the gateway was allowed to run on, it found its clients gone and gave back everything it held.

**Silence needs a clock.** A killed process has its connections closed for it by the operating system. A frozen one, or one whose machine has dropped off the network, closes nothing. Only something that expects an answer by a certain time can tell. Here that is the health check.

**The waiting requests move early and the running replies are ended late, on purpose.** Moving a request that has been sent nothing costs nothing if the gateway turns out to be fine. Ending a reply costs the client text it was about to get. So the front door waits five times longer before it does that, and scenario 21 shows what the wait buys.

**Refusing and saying nothing are told apart.** A gateway that refuses a check has stopped, or is stopping (scenario 20), and its replies end or finish by themselves. Only one that says nothing has its running replies ended by the front door, because they would otherwise wait for ever.

**The model servers were filled twice for a moment: one ran 4 replies with 2 slots.** A frozen gateway cannot hang up on the model servers, so they went on generating its four replies for nobody. Without Redis the second gateway knew nothing of them and started the four moved requests at once. With Redis the frozen gateway's list kept the slots booked, but only for the lease of two seconds, and the replies it could no longer renew for were not quite done. This is the dangerous side of the lease from scenario 12, seen for real. No reply was lost. The servers were slower for as long as the orphaned replies ran. A longer lease closes the gap and makes scenario 14 slower (open question 7).

## 17. A model server dies while two gateways run

Both gateways dropped the dead server from their lists within the drop time of one second, each on its own. The request sent to each gateway got a whole reply from the server that was left.

**Neither gateway tells the other, and neither asks Redis.** Every model server sends its heartbeat to every gateway. Each gateway notices the silence by itself. So the list of servers survives a Redis outage, and the standby gateway already has it when it takes over.

## 18. Redis stops while two gateways run

| Step | Saw |
| --- | --- |
| 1. Twelve clients through the front door, Redis down | 12 whole replies, all from the first gateway. No model server ran more than 2 at once |
| 2. Eight clients straight to each gateway, Redis down | 16 whole replies. One model server ran 4 at once, with 2 slots |
| 3. Redis back, four clients straight to each gateway | 8 whole replies. 4 slots recorded in Redis. No model server ran more than 2 at once |

**With one gateway in use, a Redis outage changes nothing.** Redis only ever held a copy of what each gateway already knows about itself. With one gateway doing all the work, its own count is the whole count.

**With both in use and no Redis, a server can be filled once per gateway.** Each gateway kept to two slots by its own count, so a server ran four. No reply was lost or wrong. The server made the extra ones wait or pause, which is slower. The front door is what makes this case rare, and nothing else guards against it (open question 19 has the alternatives and what they cost).

**Nothing is repaired when Redis returns.** Each gateway asks now and then whether Redis is back, and its next call writes its whole list there again.

## 19. Both gateways are used at once

All 24 replies arrived whole, and no model server ran more than two at once.

**The hard limit holds across gateways, the order does not.** Taking a slot is one step inside Redis, so two gateways can never both take the last one. But there are two lines here, and each is fair only inside itself. Between a request waiting at one gateway and a request waiting at the other, it is whoever asks Redis first. That is why the front door uses one gateway at a time (design note 24).

## 20. The gateway in use is told to stop, as for a planned restart

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming | A whole reply from the stopping gateway, after 2.1 seconds, as if nothing had happened |
| 4 that were waiting in line | A whole reply from the second gateway. After 2.3 seconds without Redis, 4.3 seconds with it |
| 4 that asked during the shutdown | Whole replies from the second gateway |

No client saw an error. The first gateway ended by itself once its four replies were done and its handover of a few seconds was over. With Redis, no model server ran more than two replies at once while both gateways held slots.

**Told to stop is not the same as killed.** A gateway that gets `SIGTERM` answers its health check with `503` and finishes what it has (design note 28). The front door sees the refused checks, sends new requests to the other gateway, and leaves the running replies alone.

**The waiting requests are moved, because they can be.** They had been sent nothing, so the front door took them to the second gateway, as in scenario 14. Left where they were, they would have been served as well, after the four running replies: since phase 5 a stopping gateway keeps taking heartbeats and serves its line before it leaves. With no front door that is what happens.

**So the gateways can be upgraded one at a time while agents run.** Compare scenario 2, where the only gateway was killed and every client lost its request.

**With Redis the moved requests waited for the slots, not for a lease.** The stopping gateway was alive and kept renewing, and gave each slot back as its reply ended. Without Redis the second gateway did not know those slots were taken and started at once, which overfills the servers for the length of the shutdown.

## 21. A gateway pauses for a moment

All eight clients got a whole reply and none saw an error. The four whose replies were streaming got them from the gateway that paused, 2.1 seconds after they asked: the two seconds the reply takes, and the pause made up within it, because the model servers went on writing and the gateway passed the backlog on when it woke. The four that were waiting had been moved to the second gateway after two silent checks, and got their replies from it after 2.4 seconds.

**A pause is not a death, and the front door cannot tell which it is looking at.** For the first second of scenario 16 and all of this one, the gateway looked the same from outside. The front door acts on what is safe either way: it moves what has not begun, and leaves what has begun alone until the silence has lasted ten checks.

**The first version got this wrong.** It ended running replies after two silent checks. A review of the pull request measured it: after a pause of 350 ms, 4 of 4 replies through the front door were cut, and the same 4 sent straight to the gateway arrived whole. A piece added for safety made its clients worse off than not having it.

**It is not free.** The four moved requests ran beside the four that were still being written, so for a moment a server ran 4 replies with 2 slots, as in scenario 16. And when the gateway is truly frozen, a client waits those ten checks, fifteen seconds with the real settings, before it is told.

## 22. The link between two clouds breaks under load

All twelve clients got a whole reply and none saw an error, in three runs with the same times.

| Client | Saw |
| --- | --- |
| 4 whose replies were streaming from the servers beside the gateway | A whole reply after 3.1 seconds, as if nothing had happened |
| 4 whose replies were streaming from the far servers | The start of the reply, a pause, and the rest of it written by a server beside the gateway |
| 4 that were waiting in line | A whole reply from a server beside the gateway |

The eight in the last two rows all needed the two near servers, which have four slots between them. They were served four at a time as the slots came free: four replies were complete 6.2 seconds after they were asked for and four after 9.3 seconds. Which four went first was not looked at. The gateway ended with only the two near servers on its list and nothing held. The far servers were found turned off when the last reply ended, 9.3 seconds after the cut. They are set to do so after three seconds without a gateway.

**The gateway was told nothing, so it had to notice.** No connection was closed and no error came back. Left to its limits on silence, the gateway would have waited 30 seconds for each reply that had begun. What it noticed was two things together: the far servers' heartbeats had stopped, and the replies it was reading from them had brought nothing new, at two looks a second apart. That is enough to give a reply to another server. With a server dropped after one second, as here, that comes two to three seconds after the last heartbeat. The scenario does not time it apart from the wait for a slot that follows. On the real settings, where a server is dropped after three seconds, one request sent into a cut link was answered after 6.1 seconds. Before this rule it was answered after 2 minutes and 1 second.

**Neither sign is enough alone.** A server that is reading a long prompt sends nothing for a long time, and its heartbeats keep coming: it keeps its request. A reply that keeps arriving while the heartbeats have stopped is left to finish: the heartbeat and the reply travel on different connections, and the one that matters works. One late heartbeat is one look, not two. Each of these is a test in `test/e2e/gone_test.go`.

**Most of the waiting was for slots, not for the gateway to notice.** The replies were moved before the near servers had a free slot. Half the servers were gone and the work of four was done by two. That is the autoscaler's part: it stops a server no gateway has listed for a while and starts one in the other cloud (`make verify` shows it). This scenario has no autoscaler, to show what the gateway does alone.

**A server nobody can reach still costs money.** The gateway dropping it changes nothing about the bill. Here each far server turned itself off after three seconds of no gateway taking its heartbeats. On a real cloud that needs care: an Azure machine that shuts itself down is still billed until it is deallocated (design note 31).

**What this cannot show.** The stand-in for the link accepts new connections while it is cut and holds them. A real dead path would not answer the connect at all, and the gateway's own limit on connecting, 30 seconds, would come into play for a request sent there in the second before the server is dropped.

## What the fake model server assumes

These results are only as true as the fake. It follows the rules of vLLM's scheduler as read from its source on 28 Dec 2026: a request starts only when its whole prompt fits, requests start in order of arrival, a running request that cannot grow makes the newest running request give way, and a preempted request goes to the front of the line and is computed again from the start. It also assumes that a repeated start of a prompt costs no time to read, and that the cache shares the server's memory and lets go of what was used longest ago. None of this has been checked on a real GPU. That check belongs to phase 2.
