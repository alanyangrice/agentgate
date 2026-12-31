# Open design questions

Building and reviewing turned up decisions the plan leaves open. This file is the record of each: why it comes up, the options and what they cost, and what the code does.

Questions 1 to 9 are from phase 1. They list options without a recommendation, and the code does something simple for each, named there as a placeholder so that it is not mistaken for a decision.

On 28 December 2026 Alan asked for the design the evidence best supports, and not one that waits for his decision. So from question 10 on, each question says which option the code takes and what the evidence is, with the alternatives beside it. Questions 1 and 7 were looked at again that way when the second gateway was built. Any of them is still his to overrule, and a choice that cannot be undone or that spends money goes to him first.

## 1. What is the waiting line made of in Redis?

**Why it comes up.** The plan says "Redis Streams queue with priorities". Two facts make that less obvious than it sounds.

First, a streamed reply flows back over the connection the client opened to one gateway. So a waiting request is never handed to a different worker, the way a job in a classic work queue is. It is more like a ticket at a deli counter: the customer stays at the counter and waits for their number. What Redis holds is the line of tickets, not the work.

Second, the fairness decision needs the line to be reordered. Interactive requests go ahead of swarm requests, sources take turns, waiting raises priority, and small requests are fast-tracked. A Redis Stream is an append-only log in arrival order. It can be read from, but its entries cannot be reordered.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Streams with consumer groups**, one stream per priority level | Built-in "pending" list and claiming, which is leases for free. The best-known Redis queue, so it is good interview material | Order inside a stream is fixed. Fair turns, aging and small-first all need reordering, so they must be faked with many streams or done outside Redis. Removing a canceled request from the middle is awkward |
| **B. Sorted set scored by priority, with Lua scripts** | Any order is possible, because each ticket's score can be recomputed. Canceling is one delete. Taking a slot is one atomic script | Leases are built by hand, with expiring keys and renewal. Less famous than Streams, though a sorted set as a priority queue is a classic pattern too |
| **C. Both**: a sorted set for the line, a Stream for the dead-letter queue and the event log | Each structure does the job it suits. An append-only log is exactly what a dead-letter queue and an event history want | Two structures to learn, test and keep consistent |

**Placeholder in the code.** None of A, B or C yet, so all three are still open. The line of waiting requests stays in the memory of the gateway that holds the clients' connections, and its order is decided in Go. Redis holds two other things: the slots each gateway has taken (one hash, written by one Lua script, with leases that run out) and the dead letters (a Stream, as in option C).

This was chosen because it is the easiest to change. With one gateway, which is the plan through phase 2, a line in Redis would have nobody else reading it. The choice starts to matter in phase 3, when two gateways need to agree on who is next. What phase 3 would add under each option:

- **A or C with Streams for the line:** each gateway appends its tickets to a stream per level. The ordering rule would have to be rebuilt on top of fixed arrival order.
- **B or C with a sorted set:** each gateway writes its tickets to a sorted set, and every gateway reads the same set and applies the same Go rule. The Lua script that takes a slot stays as it is.

What two gateways do today, before that decision: each orders its own waiting requests, and neither can overfill a server, because taking a slot is checked in Redis. The order between a request waiting at one gateway and a request waiting at the other is whoever asks Redis first.

**Since the second gateway (28 Dec 2026): none of A, B or C for the line.** The line stays in the memory of the gateway that holds the connections, and only one gateway takes requests at a time (question 18, design note 24). With one gateway in use there is one line, and it is as fair as it was with one gateway. Chosen on the evidence, and Alan's to overrule.

A line in Redis was weighed against that and not built:

| | One gateway in use, line in memory (taken) | Both in use, line in a Redis sorted set (B or C) |
| --- | --- | --- |
| Order across everything waiting | Whole, because everything waits at one gateway | Whole, if every gateway reads the same set and applies the same Go rule |
| Cost of deciding one turn | None beyond the slot check that exists | A read of the set, and a way for the gateway that holds the winner to be told. Every turn waits on Redis |
| Redis down | Nothing changes (question 19) | The shared order is gone, and each gateway falls back to its own line. The order of the line would depend on Redis, which design note 12 set out to avoid |
| What each server has cached | One account, at the gateway in use | Still two half-accounts. Moving that into Redis too is a second, larger change |
| Measured | 79% of prompt tokens found cached, first token 346 ms, 840 replies | Not built. Both in use without a shared line gave 64%, 375 ms and about 820 replies, and the loss is mostly cache, which a shared line does not bring back |

What two gateways do in the moments when both hold requests (a takeover, a planned restart, two front doors that disagree): each orders its own line, and between the two it is whoever asks Redis first. A gateway with a request held up by the other's slots asks every 100 ms, so neither waits long on the other. That is not a fair order across both, and for a few seconds at a time nothing here shows it matters.

It would matter if both gateways had to take requests all the time, for instance because one could not carry the load. Nothing measured so far points that way: the gateway is not what runs out, the GPUs are.

## 2. What happens when a request waits in line longer than the client will wait?

**Why it comes up.** OpenCode gives up if no response headers arrive within 5 minutes, and then waits up to 15 minutes between pieces of a reply (checked on 28 Dec 2026). A request queued behind a busy swarm could wait more than 5 minutes for a slot. OpenCode would treat that as a timeout and retry, up to 3 times.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Say nothing until a slot is granted** | Simplest. Every refusal can still be a proper HTTP error (400, 429, 503) | A wait over 5 minutes looks like a timeout. Each retry joins the back of the line again unless the line remembers the request |
| **B. Answer `200` at once and send keep-alive lines while waiting** | The 5-minute limit never fires. The request keeps its place | After `200` there are no more HTTP errors, so every later failure must be an error event inside the stream. The client cannot tell "queued" from "thinking" |
| **C. Refuse early**: answer `429` with a retry time when the expected wait is too long | Fast, honest feedback. The line stays short | Something must retry. Whether OpenCode retries a `429` by itself is not confirmed, and an unattended swarm must never need a person to type "continue" |

**Placeholder in the skeleton.** Option A, with no limit on the wait and no limit on the length of the line.

**Since retries were added (28 Dec 2026).** Still option A, with one change in what the 5 minutes cover. The gateway now sends its `200` together with the first reply text, not when a slot is granted. Until then every failure can still be retried on another server or answered with a proper HTTP error. So OpenCode's 5-minute limit now covers the wait in line, plus the time the server takes to read the prompt, plus any retries and the waits between them. With the placeholder numbers in question 9, three tries on silent servers take 6 minutes, which is longer than OpenCode waits. Option B would end that, at the cost of moving every failure into the stream. The switch is one place in the code: the `send` function in `internal/gateway/gateway.go` decides when the `200` goes out.

## 3. How does the gateway count a prompt's tokens before any model server has seen it?

**Why it comes up.** Admission is by tokens, so the gateway needs a number before it forwards anything. If the number is too low, a server is overfilled and vLLM starts pausing and recomputing requests. If it is too high, GPU capacity sits idle.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Rough estimate**, one token per four bytes | Instant, no dependencies | Off by a wide margin for code and non-English text |
| **B. Ask a model server** through vLLM's tokenize endpoint | Exact | One extra round trip per request, and the whole prompt is sent twice. It needs a running server, which clashes with scaling to zero |
| **C. Run the model's tokenizer inside the gateway** | Exact, no round trip | Needs a Go tokenizer that matches this model exactly. Changing models means changing the gateway |
| **D. Rough estimate, corrected by what servers report** | Cheap and self-correcting: every reply reports the true prompt length, so the gateway can learn its own error | Never exact for any single request |

**Placeholder in the code.** Option A, behind the `tokens.Estimator` interface. This did not change when the waiting line was built. The line takes the number as given, so any option can replace the estimator without touching the line. Option D would also need the line to learn from the counts a reply reports, which `Release` already hands it and it ignores for now.

## 4. What does an idempotency key mean for a streamed reply?

**Why it comes up.** The plan asks for "idempotency keys so a retry never runs twice". For a bank transfer the meaning is clear: a repeat with the same key returns the stored result and moves no money. A streamed reply is not stored in version one, because decision 1 says a disconnect stops generation and the request is sent again.

| Option | Good | Costs |
| --- | --- | --- |
| **A. No two copies at once.** A request whose key matches one still running replaces it, or is refused | Protects GPU time from duplicate work. Small to build | Does nothing for a repeat that arrives after the first has ended |
| **B. Cover the gateway's own retries only.** Before the gateway retries on another server, it makes sure the first attempt has stopped. Keys from clients are ignored | Matches what version one can actually promise. No client support needed | A client that resends on its own is treated as new work |
| **C. Store the reply briefly and replay it** for a repeat with the same key | True idempotency | This is the resumable-streams upgrade that decision 1 put off |

A second part of the question: who makes the key? The client, if OpenCode sends one (not confirmed), or the gateway, from the source and a hash of the request.

**Placeholder in the skeleton.** None. No key is read, and the gateway makes one attempt per request.

**Since retries were added (28 Dec 2026).** Option B, in its simplest form, because it adds no code beyond the retries themselves and rules nothing out. No key is read from the client. The gateway retries only when none of the reply has reached the client, and before it retries it drops its call to the failed server, which makes that server stop generating. So the gateway's own retry never runs beside the try it replaces, and a client never receives two replies. Two things this does not do: the gateway does not wait for proof that the first server stopped, and a client that sends the same request again is treated as new work.

**Since failover was added (28 Dec 2026).** Still option B. The gateway now also tries again after part of the reply has reached the client, and the same holds: the failed try's call is dropped before the next one starts, and the next server is asked only for the part the client does not have (question 15), so no token is generated for the client twice. Option C, storing a reply to replay it, is still not built. Failover removes the most common reason to want it: a reply cut off by a server dying no longer has to be asked for again.

## 5. Should the gateway ask the model server for token counts on the client's behalf?

**Why it comes up.** A model server reports its true token counts, including how much of the prompt came from its cache, only when the request says `stream_options.include_usage`. If the client does not ask, the gateway's metrics are estimates and the cache count stays at zero. The plan wants tokens and cache use recorded from the first request, because the "before" numbers cannot be recreated later.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Leave requests alone** and record estimates when the client did not ask | Bodies pass through exactly as received | Token and cache metrics are wrong for those requests, and nothing can correct them afterwards |
| **B. Add the option on the way to the server**, and remove the extra usage event from the reply if the client did not ask for it | True counts for every request | The gateway now edits requests and replies, which gives up "bodies pass through unchanged" for this one field |
| **C. Require it from clients**: configure OpenCode to send it, and refuse or warn on requests without it | True counts, and the gateway still edits nothing | Depends on every client being set up correctly. Whether OpenCode sends it by default is not confirmed |

**Placeholder in the skeleton.** Option A.

**Looked at again when streaming was built (28 Dec 2026).** Still option A. It is the only option that edits nothing, so choosing B or C later undoes nothing. Phase 1 runs on fake servers, so no real numbers are being lost yet. This needs an answer before the first request reaches a real GPU in phase 2, because from then on the numbers cannot be recreated. For option B the gateway already reads every event of a streamed reply, so dropping one usage event is a small change in `stream` in `internal/gateway/gateway.go`.

## 6. What are the details of the order of the line?

**Why it comes up.** Alan's decision is a priority line with small requests fast-tracked, in the style of Slurm. The plan then lists proposed details that are "open for Alan to change". The code had to pick a shape and numbers for each one. They are all in `internal/admission/order.go` and in the `admission` block of the config file.

| Detail | Placeholder in the code | Other ways to do it |
| --- | --- | --- |
| **Aging**: how waiting raises priority | A step. After `promote_after_seconds` (60) a background request is ordered like an interactive one | A slope, as Slurm does: every second of waiting adds a little priority, and an interactive request starts with a fixed lead. Smoother, but harder to predict by hand |
| **Turns** between sources | The source that got a slot least recently goes first, whatever its requests cost | Turns weighted by tokens used, so a source of huge requests gets fewer turns. Fairer by GPU time, more state to keep |
| **Kept-free capacity** for interactive sources | `interactive_slots` (1) counts slots only. A swarm can still fill a server's token budget and make a person wait for tokens | Keep some tokens free as well. One more number to tune |
| **What "kept free" costs** | A slot must be free at all times. So while a person's request runs in the kept slot, background work may not take the next slot that frees either: one interactive request costs the swarm two slots for as long as it runs | Cap how many slots background sources may hold instead. The swarm then loses one slot, not two, but a second person arriving at the same moment can find nothing free |
| **Who may use the kept-free slot** | Sources whose key says interactive. A background request that has aged does not get it | Let aged background requests use it too. Nothing then guarantees a free slot for a person |
| **Small** requests | A prompt of at most `small_prompt_tokens` (2,000) counts as arriving `small_head_start_seconds` (10) earlier, within its own source | A sliding scale by size. Or let small requests jump across sources, which weakens turns |
| **What "small" measures** | The whole prompt. The plan says the uncached part, but the gateway does not know yet what a server has cached, so almost every OpenCode request, with its long instructions, counts as large for now | Becomes possible with phase 3 routing, which tracks what is cached where |
| **A head of the line that does not fit** | Nobody behind it is served, except that interactive requests go around a stuck background request | Slurm's "backfill": let a later request run if it fits and would not delay the head. Uses idle capacity, needs an estimate of when the head could start |

A second part of the question: the reply-length guess. The plan says it "starts as a fixed number and later uses about the 90th percentile of recent replies". Only the fixed number is built.

## 7. How long does a crashed gateway keep its slots?

**Why it comes up.** A gateway that crashes cannot give its slots back, so each gateway's claim on its slots is a lease that runs out unless renewed. The plan asks for this and leaves the length open. The same number decides two opposite things.

| Lease length | Good | Costs |
| --- | --- | --- |
| **Short**, a few seconds | A crashed gateway's slots are free again almost at once | A gateway that is only paused for a moment, by a slow disk or a laptop lid, loses its claim while its requests are still running on the GPU. A second gateway could then overfill that server |
| **Long**, a minute or more | A hiccup never loses a claim | After a crash, the slots sit unused for that long |
| **Tie the claim to the request**, not to a clock: the model server reports what it is really running | No guessing | Needs the server registry and heartbeats of phase 3 |

Two smaller choices sit inside this one. A gateway renews all of its slots with one call, not slot by slot: less traffic, but one missed renewal affects them all. And with one gateway there is nobody to take the slots early, so until phase 3 the lease length only sets how long a restarted gateway waits to reuse them.

**Placeholder in the code.** `redis.lease_ttl_seconds`, 15 seconds by default, renewed five times per lease.

**Since the second gateway (28 Dec 2026).** Still 15 seconds, and both sides of the table can now be seen.

- *The long side, measured.* When the gateway in use is killed under full load, its list in Redis holds every slot, and the second gateway can start nothing until the lease runs out. With 20 agents and the first gateway killed 14 seconds in, the longest wait in the second gateway's line was between 10 and 20 seconds at a lease of 15, and between 5 and 10 at a lease of 5. No request failed for it. Agents waited.
- *The short side, shown by the model* (design note 26, `scripts/model.sh limit-gateway-stalls`) *and on the real programs.* A gateway that stalls for longer than its lease, while its replies keep running, loses its claim, and the other gateway fills the server a second time. In the failure test that freezes a gateway, with a lease of 2 seconds and replies of 2 seconds, one model server ran 4 replies with 2 slots. How often a gateway stalls that long cannot be measured on a laptop. It is a question for a real machine.

Both harms are mild: a wait of one lease after a crash, or a server that is overfull and slow for a while. A planned restart pays neither, because a gateway that is told to stop keeps renewing until its replies are done. So nothing here is evidence for a different number, and it stays. The third row of the table is still the way out of the trade: a model server that reports what it is really running, in its heartbeat, would let the second gateway see at once that the dead gateway's requests have stopped. Not built. It changes the heartbeat, which the failover piece owns.

## 8. What must the load test measure to pass, and how fast is "promptly"?

**Why it comes up.** The phase 1 exit test says "a k6 load test passes" and "a quick interactive request starts promptly" while a 20-agent swarm fills the servers. Neither says what number makes the test pass or fail. A load test with no limit on waiting passes even when a person's question sits behind the whole swarm, and a limit picked by whoever writes the test is a design decision made by accident.

There is a second snag. k6 reads a streamed reply to its end before the script sees it, so it can time a whole request and not the first token. The gateway does record time to first token, on `/metrics`.

| Option | Good | Costs |
| --- | --- | --- |
| **A. A fixed limit**, such as "a person's first token within one second, 95 times in 100" | Simple to say and to check. It is what a service-level objective looks like | The right number depends on the hardware. A limit tuned to fake servers on a laptop means little on a real GPU, and has to be set again in phase 2 |
| **B. A limit relative to an idle cluster**, such as "no more than twice as slow as with no swarm running" | Travels from fake servers to real ones unchanged. It measures the thing fairness is for | Needs two runs each time. A slow run of the idle case makes the limit looser |
| **C. A rule about order, not time**: "a person's request never waits behind more than one swarm request" | Tests the fairness rule itself and does not depend on speed at all | It is checked from the waiting line's own records, not from what a client sees. It says nothing about how long that one swarm request takes |

Whichever is chosen, the script can time whole requests with k6, or read first-token times from the gateway's metrics after the run.

**Placeholder.** No limit on waiting. `make load` passes when no request fails, every reply arrives whole, nothing is held afterwards and no model server ran out of memory. It prints how long the swarm's and the person's requests took, so the numbers are on record before a fairness rule changes them.

## 9. How long does the gateway wait for a model server, and how many times does it try?

**Why it comes up.** The plan asks for retries with backoff and for timeouts, and gives no numbers. The numbers pull against each other.

A server that is switched off is easy: the connection is refused at once. A server that hangs is not: it says nothing, and silence looks the same as a healthy server reading a long prompt. vLLM sends nothing while it reads the prompt, and a long conversation that is not in its cache can take a long time to read on a busy GPU. If the limit is too short, a healthy server is declared dead and the same long prompt is read again on another server, which doubles the work exactly when the cluster is busiest. If it is too long, a hung server holds a slot and a client for that long.

The limit also has to fit inside the client's patience. OpenCode waits 5 minutes for the start of a reply and 15 minutes between pieces (question 2). A retry only helps if it happens before the client gives up.

| Option | Good | Costs |
| --- | --- | --- |
| **A. One limit on silence** for the whole reply | One number to explain and tune | It has to be long enough for the slowest prompt, so a server that hangs mid-reply, where gaps are normally under a second, is noticed just as slowly |
| **B. Two limits**: a long one before the first reply text, a short one between pieces | A hang mid-reply is noticed in seconds | Two numbers. vLLM can pause a running reply when its cache is full and continue it later, so the short limit must still allow for that pause |
| **C. Scale the first limit to the prompt**: its length divided by a measured reading speed, with a margin | A short prompt on a hung server fails fast, a long one gets the time it needs | Needs a measured reading speed per server type, which only exists after phase 2's benchmarks |

Open alongside it: how many tries (more tries hide more failures, and hold the client longer), how long to wait between them, and whether an unstreamed reply, which is silent until it is complete, gets any limit at all.

**Placeholder.** Option A with these numbers, all in the `upstream:` block of the config file so they can be changed without touching code: 3 tries; a silence limit of 2 minutes on streamed replies; a wait before the second try of at most 250 ms, doubling for each later try, with a random part cut off. An unstreamed reply has no limit of its own and ends only when the server answers or the client leaves. Connecting to a server uses Go's default limit of 30 seconds.

**Since failover was added (28 Dec 2026): option B.** Chosen by Claude on the reasoning below, not measured, and Alan's to overrule. There are now two limits: `idle_timeout`, 2 minutes, until a try sends its first piece of output, and `stall_timeout`, 30 seconds, from then on. The reason is what a hang in mid-reply now costs. Before, it ended in an error either way. Now the reply is carried on by another server (question 15), and the client waits for as long as the hang takes to notice. Two minutes of nothing in the middle of a reply is long enough for a person to give up, and a third of OpenCode's patience for a whole reply.

Why 30 seconds and not 2: the one known reason for a healthy server to pause in mid-reply is vLLM's preemption. When its memory fills, it stops the newest running request and later computes that request's whole prompt again, in silence. For a 100,000-token conversation read at 5,000 tokens a second that is 20 seconds. The gateway admits by tokens so that this should not happen, and 30 seconds leaves room for it when it does. Giving up too early is the worse mistake of the two: the reply is still carried on, and the long prompt is read a second time on another server. For comparison, Envoy's limit on a silent stream is 5 minutes by default and nginx's is 60 seconds, and both guard against a dead peer only, with nothing to gain from noticing sooner.

Still open here: both numbers on a real GPU, where the pause of a preempted request can be measured (phase 2). Option C, scaling the first limit to the prompt's length, which needs the measured reading speed. A limit on connecting, and on an unstreamed reply: neither can be staged on one machine, where a dead server refuses at once, so neither was changed.

**Since two clouds (29 Dec 2026).** A try whose server has stopped sending heartbeats, and that has itself heard nothing at two looks in a row, is given up after about two `drop_after` in place of `idle_timeout`. Question 24 has the reasoning.

## 10. How does the gateway learn which model servers are alive?

**Why it comes up.** With one fixed list in a config file, a server that dies is tried again and again, and a new server needs a gateway restart. Phase 3 asks for servers that register themselves, send heartbeats, and are dropped when they die.

**What the code does, and why.** Each server sends the gateway a heartbeat every second with its address and size. The gateway drops a server it has not heard from for 3 seconds (design note 15).

| Option | Good | Costs |
| --- | --- | --- |
| **A. Servers send heartbeats** (taken) | A new server needs no change at the gateway, which autoscaling needs. One request does both jobs: "I exist" and "I am alive" | Proves that the server's process can reach the gateway, not that the gateway can reach the server or that the GPU still answers |
| **B. The gateway polls each server's `/health`** | Tests the direction requests travel in | The gateway must be told about each server first, so it still needs a list from somewhere |
| **C. Both**: heartbeats to join, polls to stay | Catches a server that is alive and unreachable | Two mechanisms and two sets of numbers |

A is taken because it is the only one that works alone, and because the failure B adds, a server that heartbeats and cannot serve, already shows up as failed requests, which the failover piece has to handle anyway.

**Who measures how far away a server is (29 Dec 2026).** A heartbeat also carries the server's cloud and its delay to this gateway, which routing counts (question 11). The server measures it, by timing its own heartbeats and reporting the shortest of the last eight.

| Option | Good | Costs |
| --- | --- | --- |
| **A. The server times its heartbeats** (taken) | No new traffic and no new connection. It measures the direction that already exists, to each gateway separately | The gateway takes the server's word, and learns the number one heartbeat late. Nothing measures the gateway-to-server direction, which is assumed to be as long |
| **B. The gateway times its requests to the server** | Measures the direction requests travel in | The time to a first token is mostly reading and queueing, so the network's part cannot be read out of it. It also says nothing about a server that has had no request yet |
| **C. The gateway pings each server** | The gateway trusts its own clock | A second mechanism beside heartbeats, with its own timeouts and its own way to fail |
| **D. An operator writes the delay in the config** | Nothing to measure | Wrong the day the link changes path. Tailscale moves a connection from a relay to a direct path and back by itself |

A is taken because it costs nothing and follows the path as it changes. The shortest of eight, and not the average or the latest, because the network's delay is the part no heartbeat can go under: one slow heartbeat only shows a busy machine. Not measured against the alternatives. The server key already lets a server put any address on the list, so trusting its delay adds no new risk, and the gateway refuses a delay below zero or above a minute.

**Since failover was added (28 Dec 2026).** It does handle it: a server whose requests keep failing is set aside, whatever its heartbeats say (question 16). And a heartbeat now carries the server's state, so being heard from is no longer the same as being sent requests (question 17).

**Still open.**

- *The numbers.* 1 second and 3 seconds are placeholders (`registration.drop_after`, and `-heartbeat` on the server). Dropping sooner means fewer requests tried on a dead server. Dropping later means a short network blip does not drop a healthy server, which costs more than it looks: the gateway forgets what that server has cached, and its conversations are read again elsewhere.
- *Two gateways.* Decided when the second gateway was built: every server sends its heartbeat to every gateway (`fakeserver -register a,b`), and each gateway keeps its own list. A Redis outage still changes nothing. The cost is that a server that can reach only one gateway is listed only there, and a server must be told every gateway's address. Moving the list into Redis is one place to look, and it would take the list down with Redis.
- *No server listed.* A request that arrives then is refused with `503` and `Retry-After: 5`. That was a promise of the waiting line before servers could come and go ("no servers is an error, not an endless wait"). Now the list is also empty for up to a second after the gateway starts, and a swarm would see a burst of errors. Waiting in line for a few seconds looks better. `admission.wait_for_server_seconds` now allows that (design note 18). It is off by default, and what value suits a gateway with no autoscaler is not decided.
- *A real vLLM server* does not send heartbeats. A small program beside it has to watch its `/health` and send them. Phase 2.
- *One server key for all servers.* Anyone with it can put an address on the list and receive prompts. Enough inside a private network, and a placeholder.

## 11. Which server does a request go to?

**Why it comes up.** The plan proposes: the lowest estimated time to first token, counting the wait for a slot and the reading of what the server has not cached, and "move an agent only for a clear margin". It is marked as a proposal.

**What the code does, and why.** That rule, with one change found by measuring: the margin is a multiple of the extra reading a move costs (`move_margin: 3`), not a fixed time. The measurements and the reasons are in design note 16. In one line each:

| Choice | Taken | Evidence |
| --- | --- | --- |
| Use what each server has cached | Yes | 80% of prompt tokens found cached against 44% for least loaded and 53% for hashing alone |
| Let a request wait for a busy server | Yes, and it lets those behind it pass | Without it, 57% |
| The margin | 3 times the extra reading | 0 loses a third of the cache under load. A fixed 2 seconds made a person's short question take five to ten times longer to start. 3 and 7 measure the same |
| Tie-break | Rendezvous hashing of the conversation | Not measured against a hash ring. It needs no ring to keep in step between gateways, and the load is already in the estimate, so "bounded load" variants add nothing here |
| What is cached where | The gateway's own account of what it sent | Not measured against asking the server. Whether vLLM can list what it holds was not checked |
| A far server's delay | Added only for a request that takes less time to read than the delay | Added for every request, as the plan had it: 24% found cached against 78%, and agents' replies start in 64 ms against 38. Left out: a person's short question starts in 31 ms against 7. Design note 16 has the table for links of 15, 30 and 50 ms |

**Still open.**

- *The numbers on a real GPU.* `prompt_tokens_per_second` is one configured number for every server, and the fake servers are told to read at the speed the gateway expects. A real server's speed depends on the GPU and on how busy it is. Phase 2's benchmarks give the number. The gateway could also learn it from the replies it sees.
- *The margin on a real GPU.* 3 was chosen where prompts take a tenth of a second to read. With real prompts it is seconds, and replies are longer too. The reasoning for a multiple does not depend on the scale. The value might.
- *The worst case of the margin.* When a conversation's server stays full and another is free, a request waits up to (1 + margin) times the extra reading before it moves. For a 100,000-token conversation read at 5,000 tokens a second that is up to 80 seconds with a free server standing by, to save 20. Under load that wait is what keeps the cache, and with long replies a margin of 3 still measured equal or better than 0 (design note 16). When nothing else is waiting it is only a loss. Two ways out, neither built: let the margin grow with the length of the line (measured once: 78% cached against 80% at 20 agents, and no such worst case), or cap the wait in seconds.
- *Load between servers that have room.* Servers with room are level unless their caches differ, and then the hash decides, so a server with one slot left is as good as an idle one. Before this change the server with the most free memory won. A real GPU answers more slowly the busier it is. To be looked at with phase 2's benchmarks.
- *Correcting the account.* A reply's usage block can say how many prompt tokens the server found cached, and the gateway already counts that in `gateway_cached_prompt_tokens_total`. It is not used to correct what the gateway believes.
- *Two gateways.* Each knows only what it sent, and only one is in use at a time (question 18), so in normal running there is one account. The gateway that takes over starts with an empty one. The hash then sends a conversation it does not know to the server the conversation was most likely on. Measured across a takeover: 79% of prompt tokens found cached at the second gateway afterwards, against 78% at the first before. That is with conversations of six turns. An agent's much longer conversation is the case that matters, and it is not measured. If it turns out to cost, the account can be rebuilt from the cached-token counts replies report, without Redis.
- *The wait estimate* is simple: the average time a request holds a slot, divided among the busy slots, times the place in line. It ignores that requests on one server finish at different times. No measurement so far shows it matters.
- *Nearer memory that has room.* The delay rule sends a long new conversation to a far server as readily as to a near one, even while the near ones have memory to spare. With three servers near and one far that cost the agents about 3 ms a reply. The gateway's account knows how full each server's memory is, so it could prefer a nearer server until that memory is full. Not built: the account cannot tell a conversation that is still going from one that ended, and a server's memory is always full of both once it has run for a while, so the rule would stop firing unless the account also learned how old each entry is.
- *The delay rule on a real GPU.* It compares a round trip of tens of milliseconds with reading that takes seconds, so it should move short questions and little else. That is reasoning from the fake servers' numbers scaled up, and is to be checked with phase 2's benchmarks. The 5 ms within which servers count as equally near is a guess that fits two servers in one building.
- *A far server that has just joined.* It reports no delay until its second heartbeat, so for one heartbeat it looks like the nearest server and gets every short question. Its first timed heartbeat also opened the connection, so for the next it reports twice its distance and gets none. Seen in the review with every server behind a 20 ms link: 7 of 7 short questions in the first second, 0 of 8 in the next, then its share. No reply was slower for it, because the servers were equally far. Where near and far servers are mixed, a short question can cross the link once in that first second. Not fixed. Two ways if it should be: take a server with no report to be as far as the furthest, or leave a connection's first timing out of the report. A server named in the config file never reports a delay, so among far servers that report it always looks nearest.
- *Memory too small for the agents.* With 20 agents and 8,000 tokens of memory per server, 1% is found cached under any rule. There the order of the line, and judging "small" by the uncached part (question 6), would matter more than routing, and adding a server matters most.

## 12. When is a server added, and when is one removed?

**Why it comes up.** The plan asks for three versions of the autoscaler: one that reacts to the wait, one with a setting between cost and speed, and one that predicts from the active agents and how their conversations grow. It says to model it on Redshift. Alan's own idea was to have a server warmed up already, and to use new agents starting as the early signal. He called removing a server the hard part.

**What the code does, and why.** `docs/autoscaling.md` has the rules, the ten loads and the tables. The rules were compared on a simulator, not on GPUs, so the ranking is what to trust and the dollar amounts are not. Every rival was given the same patience as the forecast and is quoted at the setting where it does best.

| Choice | Taken | Evidence |
| --- | --- | --- |
| What to size by | The active agents' conversations, forecast one startup time ahead | A small lead, not a large one. Against reacting to a 3-second wait: 19.8 s a request against 20.6 s, for $92.92 against $90.60, and a tenth of the tokens read twice. Never slower on any of the ten loads, ahead on the slow ramp and on agents paused for a tool. When memory is not what runs out, it is the cheaper of the two ($65 against $79), because it does not start a server that will not help |
| A warm spare at all times | No | 63% more cost for requests under 1% faster |
| Redshift's `time × cost^weight` as the rule | No, kept as a candidate | At its fastest setting it is level with reacting: $87.60 and 20.7 s. Its dial is the only one that trades cost for speed at every step. At the middle of the dial it leans on a made-up constant (how long an overload lasts) |
| When to remove a server | When the others could hold every active agent for a quiet period of 5 minutes, looking ahead by that long as well. A quiet agent counts as active for 10 minutes | 5 minutes is the shortest quiet period that cost the forecast no time. Ten minutes is the shortest that keeps servers through a 13-minute tool call |
| How to remove it | Drain the server that holds the fewest conversations, one at a time, stop it when its last reply ends or after 5 minutes | No reply was cut on any load |
| Missing counts | Change nothing, then wait a full quiet period. The spending cap still holds | Not measured. A rule fed zeros would stop every server |

**The alternatives, plainly.** A reacting rule with a 3-second limit is 3% cheaper and 4% slower, needs only the longest wait from the gateway, and would be a defensible default. The what-if rule at fastest is 6% cheaper and 4% slower. The forecast needs the size of every active conversation, which is more to carry from the gateway. It was taken because it acts before anyone slows down and because it is right in both worlds: where memory runs out first and where it does not.

**Still open.**

- *The numbers on a real GPU.* See the last section of `docs/autoscaling.md`. If one server's memory holds every conversation, no second server is ever needed and this whole question shrinks to question 13.
- *How long a quiet agent counts.* This moves the result more than the choice of rule does. From 1 to 20 minutes the forecast goes from $77 to $109, and a person's first token from 30.9 s to 15.3 s. Ten minutes is a placeholder.
- *The dial.* For the forecast it moves the cost and not the speed on these loads. It needs loads recorded from real use to be set properly, or it should go.
- *Forecasting growth.* Ignoring how conversations grow changes the result by about 1% on these loads. It is kept because it is cheap, and no load here shows it is needed.
- *A drain deadline of 5 minutes* is a placeholder. A reply longer than that is cut and retried.

## 13. From no servers, does the first request wait or is one kept on?

**Why it comes up.** Scaling to zero is in the plan. A server takes minutes to start, so the first request after a quiet spell waits that long, and no rule can remove the wait.

**What the code does.** It scales to zero. `min_servers: 1` keeps one on.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Scale to zero** (taken) | Nothing is paid while nothing runs. A question every half hour cost $8 over four hours | The first question after each quiet spell waited 182 seconds for its first token |
| **B. Keep one on always** | A person's first token took 1.4 s on average against 16.1 s | 44% more over the ten loads, and $15 for the same four hours of questions |
| **C. Keep one on in working hours** | Most of B's benefit when it matters | A schedule to configure. Not built or measured |

**Still open.** Which of these Alan wants day to day. A three-minute wait also runs into question 2: OpenCode gives up on a request that has not answered in five minutes, so `admission.wait_for_server_seconds` (design note 18) has to stay under that. It is off by default: a request that arrives with no server listed is then refused at once, as before.

## 14. What is the spending cap, and what happens at it?

**Why it comes up.** Three GPUs left on by a bug cost about $240 a day. The plan has a hard limit of three servers and no limit in dollars.

**What the code does.** `Decide` takes a cap in dollars and asks for zero servers once it is reached, which beats `min_servers`. Servers drain first, so replies that are running finish, and the bill can pass the cap by what the servers cost while they drain: at most 84 cents with three servers and a 5-minute deadline. No cap is set by default. This is a placeholder. With servers in two clouds each is charged at its own cloud's price and the one cap covers the sum. The bill is kept in a file, so a restart no longer sets it back (question 23).

**Still open.** The amount, and over what period (a day, a month, the life of the credit). What clients are told when the cap has stopped the servers. Whether stopping at the cap should cut running replies to hold the cap exactly. And a bill file that cannot be read stops the autoscaler from taking any step, the stop at the cap included, until someone has looked (question 23).

## 15. What does the gateway do when a model server dies in the middle of a reply?

**Why it comes up.** Alan's requirement is that an agent working alone never needs a person to type "continue". OpenCode takes a reply that is cut off as final. The plan proposes: resume the reply on another server by sending the prompt with the partial reply attached and asking vLLM to continue, hold tool calls in the gateway until they are complete, and if that fails, end with an error that OpenCode retries by itself.

**What the code does, and why.** The plan's proposal, built as proposed (design notes 19 and 20). What was checked first is whether vLLM can do it, in its source on 28 Dec 2026: `continue_final_message` makes the server write on from the last message and send only the new part, it is refused unless `add_generation_prompt` is sent as false, and an assistant message's `reasoning` field is read and given to the chat template. The fake servers follow the same rules, refusals included.

| Choice | Taken | Evidence, or the reason where nothing was measured |
| --- | --- | --- |
| A reply cut off after text | Another server writes on from the text | On the fakes, a server killed in mid-text, in mid-tool-call and before the first token: the client held one whole reply each time (`TestModelServerKilledAtThreePointsOfAReply`). The alternative, an error for the client to retry, depends on every client retrying, and regenerates the whole reply |
| A reply cut off while the model is only thinking | The next server gets the request unchanged and thinks again | Reasoned, not measured. See below |
| A tool call | Held back from its first piece until the reply's finish event | Half a call cannot be continued by any server and cannot be used by the client. The cost is that a call arrives in one burst and not as it is typed |
| The server that writes on | Any server but the one that failed, chosen by the ordinary routing rule | The partial reply is new to every server, so none has an edge beyond the cached prompt |
| How many times | Each try counts toward `max_attempts` (3), whether it starts over or writes on | One number to explain. A reply too long for three dying servers ends with the error event |
| The next server refuses to write on | Error event for the client, no third server, and not counted against that server | Servers run the same vLLM, so the next one would refuse too. If that stops being true, try the others |
| The token counts at the end | Rewritten for the whole reply. Everything the client was sent is reply, thoughts that were thrown away included. What the last server was handed is taken off its prompt count | A client that reads the counts must not see part of its reply counted as prompt. What is sent and what is handed over are counted apart, because they differ once a try has died thinking: its thoughts went to the client and to no server (found in review) |
| The client's cap on the reply | Lowered by what is handed to the next server. Thoughts that were thrown away do not count against it | The client then gets the reply one healthy server would have written. The other choice, counting everything the client was sent, cuts an answer short because a server died, which is the failure showing. The cost: more tokens are generated than the cap, at most one try's thinking for each try that died thinking |

**While the model is thinking: the three options.**

| Option | Good | Costs |
| --- | --- | --- |
| **A. Think again from the start** (taken) | The answer rests on a whole thought. Nothing depends on how a model's template treats a half thought | The client is shown the thinking twice. The time spent thinking is lost |
| **B. Hand the half thought over** in the assistant message's `reasoning` field and ask the server to write on | No time lost | vLLM's templates put that field inside closed thinking marks, so the model would treat half a thought as finished and answer from it. The answer could be worse and nothing would show it |
| **C. Hold all thinking back** until the first text, as tool calls are held | The client never sees thinking twice | A client that shows thinking as it happens would show nothing for the whole thinking time, which can be most of a reply |

A is taken because B risks a wrong answer silently and C makes every healthy reply worse to tidy a rare one. If real OpenCode handles repeated thinking badly, C for thinking is the fallback.

**What is not known until phase 2**, because it needs a real model and none of it can be seen on a fake:

- *Does the model write on cleanly?* The join is in the middle of a sentence or a line of code. A real tokenizer may split the text differently when it reads it back than when it wrote it, and the first new token may repeat or drop a space. The exit test for phase 2: cut a real reply at many points and compare the joined text with an uncut one.
- *After thinking.* The request to write on carries the earlier reasoning. Whether Muse Glimmer's template then continues the answer, or starts thinking again, or treats the text as thinking, has to be seen. vLLM decides whether the thinking is over by looking at the prompt for the model's end-of-thinking mark.
- *Into a tool call.* The model is asked to write on from text and is expected to go on to the tool call it was about to make. With a grammar-constrained tool format it may not be able to start one in mid-message.
- *Tokens against events.* The gateway counts one token for each event it sent. vLLM puts several tokens in one event when its reader falls behind, which is when servers are busy. The gateway then counts too few: the total may pass the client's cap by a few tokens, and the counts the client is told move a few tokens from reply to prompt (their sum stays right). Exact counts need the server's running count in every event, which is question 5.
- *Whitespace at the join.* To continue a final message, the transformers library renders the chat template with a marker at the end of the message and cuts there. If the template trims the message, as many do, it also strips the whitespace before the marker. A reply cut just after a newline or an indent would then be continued from before that whitespace, and the client could get it twice. The fake cannot show this. It does now refuse text that is not an exact start of its reply, so every test checks the text handed over, to the last space. A candidate fix, if the real template does this: hold trailing whitespace back until the next piece, so that what the client holds never ends in whitespace.
- *OpenCode and the error event.* When resuming fails, the plan relies on OpenCode retrying by itself on the gateway's error event. Still unchecked (design note 7).

**Still open.**

- *A different sample.* The second server continues with its own random choices. For a client that is the same as one server writing the whole reply. It does mean a reply cannot be reproduced from a seed across a failover.
- *An unstreamed reply* that fails is sent again from the start, since the client has seen none of it. That costs time on a long reply and is otherwise invisible.
- *A cap on resumes of their own.* Not built. `max_attempts` covers it.
- *One token over the cap.* If a server dies when the cap is exactly used up and before it has said so, the next server is asked for one token, since a server refuses a cap of zero. The client gets one token more than it asked for. The gateway could end the reply itself with `length`. Not built: it is one token, in a rare case.
- *A client that itself asks for its message to be written on* (`continue_final_message` with an assistant message last). The request to carry on then ends with two assistant messages, the client's and the gateway's. A server continues only the last, and some templates refuse two in a row, which the client would see as the error event. Merging the text into the client's message would be right. OpenCode does not send this.
- *Finish event sent, token counts lost.* If a server dies between its finish event and its token counts, the gateway closes the reply and a client that asked for counts gets none.
- *Thoughts that come after text* are handed over as one block of thoughts and one of text, so their order is lost. Rare.

## 16. When does the gateway stop sending requests to a server that keeps failing?

**Why it comes up.** The plan asks for circuit breakers and gives no numbers. Without one, a server that sends heartbeats and fails every request, or a server named in the config file, costs every request sent there a failed try, for as long as it is broken.

**What the code does, and why.** Design note 21. After 3 failed tries in a row a server is given no requests for 5 seconds, then one request tries it on a single slot, and each failed trial doubles the time aside, up to 40 seconds.

Measured with `make load` (two servers of 8 slots, 20 agents and one person, 20 seconds) while one server answered 500 to every request. Repeat with `LOAD_BROKEN=1 SET_ASIDE_AFTER=3 make load`.

| `set_aside_after` | Tries that failed on the broken server | A person's first token | The agents' first token | Requests completed |
| --- | --- | --- | --- | --- |
| Never set aside | 432 | 196 ms | 851 ms | 490 |
| 1 | 3 | 7 ms | 880 ms | 490 |
| 2 | 8 | 25 ms | 885 ms | 491 |
| **3** | **9** | **25 ms** | **880 ms** | **491** |
| 5 | 12 | 24 ms | 882 ms | 490 |

What the numbers say: having a breaker matters, and which limit from 1 to 5 hardly does, for a server that is broken for good. The agents' times do not move because they are waiting for a slot on the one good server either way. So the limit is decided by the other mistake a breaker can make, setting a healthy server aside:

| `set_aside_after` | One request that fails on every server it is sent to, two healthy servers |
| --- | --- |
| 1 | Both servers set aside |
| 2 | One server set aside, and the next six requests all went to the other |
| **3** | **Neither. Both keep serving** |

That is `TestOneRequestThatFailsOnEveryServerGetsNoServerSetAside` run at each limit. A request has 3 tries and avoids the servers that failed it, so over two or more servers it puts at most two failures on the same one. 3 is the smallest limit one request cannot reach.

| Choice | Taken | Alternatives |
| --- | --- | --- |
| What counts | Failed tries in a row, per server, as this gateway sees them | A failure rate over a window, as Hystrix and resilience4j do (50% of the last calls). It needs a minimum number of calls to mean anything, and a GPU server runs few requests at a time. Envoy's outlier detection also counts in a row: 5 by default |
| The time aside | 5 seconds, doubling to 40 | Envoy: 30 seconds times the number of times set aside. Hystrix: 5 seconds, fixed. resilience4j: 60 seconds, fixed. Short is right here because a trial costs one request a retry of a quarter of a second, and a server that is back is wanted back |
| The trial | One slot for real requests | A probe of the server's `/health` by the gateway. It adds a second mechanism, and a server can answer `/health` and fail requests, which is the case this is for |
| Every server set aside | All are offered | Refuse requests. Envoy does the same as here and calls it panic mode |

**Still open.**

- *Old evidence.* A result from a try that began before the server was last set aside is ignored (design note 21). Before a server is set aside the first time, a long reply that ends well between two failures still starts the count again. A server that fails new requests fast reaches three in a row long before that matters. What counts is when the try began on the server, not when the request reached the gateway: a request that stood in line through the time aside and is tried afterwards is new evidence. A try that begins at the very instant the server is set aside counts as new; either reading would do.
- *Several bad requests at once.* The limit of 3 is argued from one request that fails on every server. A swarm that sends the same bad prompt from several agents sends several at once, and together they can set a healthy server aside. Offering every server when all are set aside keeps that from becoming an outage.
- *No off switch in the config file.* `set_aside_after: 0` means the default, 3. A very large number switches the breaker off, which is how the "never" row above was measured.
- *The time aside on a real GPU.* 5 and 40 seconds are placeholders, not measured: on the fakes any value works. A vLLM that crashes and restarts takes minutes to load, and should say `starting` for that time (question 17), which the breaker never sees.
- *Two gateways.* Each counts for itself. Two gateways each pay their own three failures. Sharing the count through Redis would save a few tries and add something that can fail. It belongs to the second gateway piece.
- *A slow server.* A server that answers, far slower than the others, is never set aside. Nothing here measures speed.
- *It cannot be switched off* in the config file, since nothing needs that yet.

## 17. How is a model server taken out of service without anyone noticing?

**Why it comes up.** The plan asks for graceful draining, and scaling down (question 12) depends on it: a server must stop getting new work, finish what it has, and only then be stopped. The thread that builds the autoscaler and this one settled the interface together on 28 Dec 2026.

**What the code does, and why.** Design note 22. A server's heartbeat carries its state: `starting`, `serving` or `draining`. Whoever wants a server gone tells the server (`PUT /fake/drain` on the fake), and `GET /debug/servers` on the gateway shows every server, its state and how many tries are running on it.

| Option | Good | Costs |
| --- | --- | --- |
| **A. The server says it is draining, in its heartbeat** (taken) | Reaches every gateway with no new call, and repeats, so a gateway that restarts knows within a second. One place holds the truth: the server | The drain takes effect at the next heartbeat, up to a second later. Something beside a real vLLM has to hold the flag, the same small program that sends its heartbeats |
| **B. The autoscaler tells the gateway** to drain a server | Takes effect at once. Works for a server that sends no heartbeats | It must be told to every gateway, and again to one that restarts, or kept in Redis. Two places to disagree |
| **C. Stop the heartbeats** and let the server be dropped | Nothing to build | The gateway cannot tell a drain from a death, forgets what the server has cached, and cannot show that it is emptying |

**Choices inside A.**

- *A request that arrives while the only server drains* gets the same `503` as with no server listed. The autoscaler should not drain the last server while requests arrive, and question 13 covers waiting in line.
- *The reply a draining server is writing* is left alone, with no deadline at the gateway. A deadline is the autoscaler's: it stops the server when it is idle or after its own limit. A reply cut that way is carried on by another server (question 15), so the limit no longer costs the client the reply.
- *"Idle" is read in two places*: `running` in `GET /debug/servers`, which is this gateway's count, and the server's own count of running requests. With two gateways the server's own count is the one that covers both.
- *No token counts* in `GET /debug/servers`. The autoscaler asked whether they were cheap. They are in `/debug/admission` already.

**Still open.**

- *"Draining and nothing running" can be read a moment too early.* A request given the server just before the drain shows as running only when its try starts (design note 22). The autoscaler should see the server empty for a few seconds before it stops it. A count that goes up at the moment the line chooses a server would close the gap, and the line has one (`slots_in_use`), but `/debug/admission` leaves draining servers out.
- *A real vLLM server* has no drain flag. The program beside it that sends heartbeats would hold it. Phase 2.
- *A conversation's cache* on a drained server is lost when it stops. The agent's next turn is read in full by another server. Moving the busiest conversations first, or draining the server with the fewest, is the autoscaler's choice (question 12).

## 18. With two gateways, how many take requests, and what stands in front of them?

**Why it comes up.** Phase 3 asks for a second gateway so that no single machine can stop the agents. A client such as OpenCode is given one address. Two things have to be decided together: whether both gateways take requests or one waits, and what answers at the one address.

**What the code does, and why.** One gateway takes the requests and the other stands by. A small program beside each client, the front door, sends each request to the first healthy gateway in a fixed order (design note 24). Chosen on the evidence below, and Alan's to overrule.

*How many take requests.*

| Option | Good | Costs |
| --- | --- | --- |
| **A. Both, each taking a share** | A gateway's death cuts only the replies running through it, about half. No takeover moment | Two waiting lines, each fair only inside itself, and two half-accounts of what the servers have cached. Measured: 64% of prompt tokens found cached against 79%, first token 375 ms against 346 |
| **B. One in use, one standing by** (taken) | Measures the same as one gateway: 79%, 340 to 347 ms, 840 replies. Nothing to keep in step but the slot count. It is how schedulers are run: Slurm's primary and backup controller, and Kubernetes' scheduler, where one copy acts at a time | A gateway's death cuts every reply that is running, not half. The standby does no work until it is needed, though it is checked every second and has the full list of servers |
| **C. Both, split by source**: the laptop on one, the swarm on the other | Each line is whole for its own source | A person's question no longer goes ahead of the swarm, because they wait in different lines. Not measured |

A is right for a program that keeps nothing between requests. The gateway keeps the line, the turns and the cache account. The numbers say the split costs a fifth of the cache, and a line in Redis would not bring that back (question 1).

*What stands in front.*

| Option | Good | Costs |
| --- | --- | --- |
| **A. A program beside each client** (taken: `cmd/frontdoor`) | No third machine to fail. It knows two things about this gateway that a general proxy does not: nothing has been sent until the first reply text, so a request can move to the other gateway unseen, and a reply cut in the middle must end with the gateway's own error event | Every client machine has to run it, and a phone cannot. Each front door judges by itself, so two can disagree for a moment about which gateway is up. That is safe, because the slot count is shared, and less efficient |
| **B. A pair of proxies** (HAProxy or nginx) sharing an address that moves between them | Standard, and nothing to install on clients | Two more machines and a moving address to run. A proxy can send a request again when a gateway gave no answer. It cannot write the error event into a reply that was cut, so the client sees a stream that just stops |
| **C. A cloud load balancer** | Run by the cloud, with no machine of ours to fail | Costs money by the hour. It spreads requests over the healthy gateways, which is option A above and not "the first healthy one". Cannot be tried on a laptop |
| **D. One DNS name with both addresses** | Nothing to run | The client picks an address by its own rules and keeps it. Nothing checks health, so a dead gateway keeps being sent requests |
| **E. Give the client both addresses** | The simplest | OpenCode takes one address for a provider. Not found a way to give it two |
| **F. One name for several machines on the private network** (Tailscale Services) | Nothing to run on the client, so it would work for the phone | Who gets a request is by Tailscale's rules, not "the first healthy one", and it cannot write the error event either. Cannot be tried on a laptop |

What settled it: the front door is the only option that needs no new machine, and the only one that can do both things in its first row. Each is a test: a gateway killed with requests waiting in its line hands them to the other with no error (`TestOneOfTwoGatewaysKilledUnderLoad`), and a planned restart costs no client anything (`TestGatewayToldToStopUnderLoad`).

**When the first gateway comes back**, it is used again after three good health checks, and replies running through the second finish there. It goes back because the front doors do not talk to each other, and a fixed order is what makes them all pick the same gateway. The other rule, stay with whichever gateway works, would leave a laptop and a swarm on different gateways for good after one of them saw a failure the other did not.

**Still open.**

- *The numbers.* A check every second, out of use after 2 failures, back after 3 passes, running replies ended after 15 checks with no answer. Placeholders. Faster checks notice a frozen gateway sooner and take a healthy one out of use more easily. The 15 was 2 at first, and the review showed that a pause of two to three seconds then cut every running reply, which arrived whole without a front door. 15 seconds is the default lease (design note 24 has the reasoning). It is not measured against real pauses, and it means a client of a gateway that is truly frozen waits 15 seconds for its error event.
- *A gateway that keeps crashing is used again each time.* Three good checks keep out only a gateway that dies within three seconds of starting. One that passes its checks while idle and dies under load comes back every time. Measured in the review, with the first gateway killed about every 12 checks for 12 seconds and 6 clients: 39 to 40 replies cut with the error event and 84 to 88 whole without Redis, against 4 cut and 94 whole when it was killed once. With Redis, 10 to 12 cut and 44 whole, against 4 and 78. The usual answer is to wait twice as long after each fall, as the gateway does with a model server that keeps failing (design note 21). Not built, because two things are not settled. A planned restart is also a fall, and after a rolling upgrade the first gateway should be back at once. And when the count starts over is a number with nothing here to measure it against: no gateway of ours has crashed in a loop yet. Telling a stop that was asked for (checks refused) from a crash seen by a failed request is where it would start.
- *The phone* cannot run the front door. Today it would be given one gateway's address. Option F is the likely answer, for phase 2.
- *A gateway that is up and cannot serve.* The health check asks only whether the process answers. A gateway that hears from no model server stays in use and answers `503`, or holds requests in line when `wait_for_server_seconds` is set. The front door could try the next gateway on a `503`. Not built, because it would also hide a `503` that is the honest answer.
- *A reply cut off by a gateway's death is not carried on.* When a model server dies in mid-reply, the gateway has another server write on from the text the client holds, and the client sees one whole reply (question 15). When a gateway dies in mid-reply, the front door ends the reply with the error event and the client must ask again. The front door could do what the gateway does: keep the text it has passed on, and send the second gateway the request with that text as the start of the answer. Not built, for three reasons. It would put a second copy of the joining rules (tool calls held back, thinking, token counts) in the front door, and they are the hardest code in the gateway. A gateway dies far less often than one of many model servers. And whether a real model writes on cleanly is itself unproven until phase 2. If it does, and if OpenCode does not ask again by itself after the error event, this is the next thing to build here, with the joining rules moved to a package both programs use.
- *Real OpenCode.* Checked with `curl`, the Go tests and k6. Whether OpenCode sends a request again after the error event is still unchecked (design note 7).
- *A gateway told to stop, without a front door.* Its waiting requests used to end in a `500` after 30 seconds. Closed in phase 5: a stopping gateway now keeps taking heartbeats and serves its line before it leaves (design note 28).

## 19. What do two gateways do while Redis is down, or when it comes back empty?

**Why it comes up.** The slot count that two gateways share is in Redis. Alan decided that one gateway serves from its own count when Redis is down, and the plan left the two-gateway case open, with a proposal: each gateway gets a fixed share of the slots for as long as Redis is away.

**What the code does, and why.** Each gateway serves from its own count, the same as one gateway does. The fixed share was built once, measured and not kept. Chosen on the evidence, and Alan's to overrule.

Measured with `make load` against an address where no Redis answers (`REDIS_URL=redis://127.0.0.1:1/0`), 20 agents, 2 servers of 8 slots:

| While Redis is down | One gateway in use | Both gateways in use |
| --- | --- | --- |
| No outage, for comparison | 840 replies, first token 372 ms | 840 replies, 378 ms |
| **A. Own count** (taken) | 840 replies, 372 ms. The same as no outage | Servers filled past their slots: 956 of 970 requests waited inside a model server and 11 were paused and computed again, and one server worked on 11 at once with 8 slots. Every reply still arrived whole. `make load` ends this run with a failure that gives these numbers, which is right: its checks say a server must never be given more than its slots |
| **B. A fixed half each** ¹ | 360 replies, 985 ms. Half the servers stand idle for the whole outage | 720 replies, 428 ms, and no server overfilled |

¹ Measured with a one-off change that is not in the code.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Own count** (taken) | An outage changes nothing a client can see, as long as one gateway is in use, which the front door arranges | With both in use, a server can be filled once per gateway. The model shows that is the most it can be (`Bounded`, design note 26) |
| **B. A fixed share each** | No server is ever overfilled | Halves the gateway that is doing all the work, to guard against the other one, which is doing none. Needs every gateway to know how many gateways there are |
| **C. A share only while the other gateway is seen alive**: the gateways ping each other | Full capacity alone, no overfill together | A second link between gateways, with its own way to be wrong: "the other is dead" and "I cannot reach the other" look the same. Not built |
| **D. Refuse new requests while Redis is down** | Never overfills | Redis becomes the single point of failure that the second gateway was added to remove |
| **E. Ask the model servers**: each reports in its heartbeat how many requests it is running | The truth from the source, with no Redis | Up to a second old, so two gateways can still take the same last slot. Changes the heartbeat. Not built |

A is taken because the front door already keeps one gateway in use, and for that case A is the only option with no cost at all. B pays a heavy and certain price to avoid a mild and rare one. An overfilled server is slow, and no reply is lost or wrong.

**One lost answer from Redis** used to count as an outage until the next renewal, 3 seconds. A gateway now asks again within 100 ms after a failed call, once, and only then treats it as an outage (`TestOneLostAnswerFromRedisDoesNotLeaveAGatewayOnItsOwnCountUntilItsNextRenewal`). The request whose call failed is still served from the gateway's own count. That one slot can be one too many.

**Redis coming back empty** is a different case, found by the model (design note 26). A Redis that restarts without its data answers again and knows nothing. For up to one renewal, 3 seconds, a gateway can be granted a slot that the other is using. Then the other's next call publishes its list again, and a test holds it to that (`TestSlotsAreBackInRedisWithinOneRenewalAfterRedisLosesItsMemory`). It needs both gateways to hold slots at that moment, so it is rare with one in use.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Leave it** (taken) | Nothing to build. Over within one renewal | A server may be overfull for up to 3 seconds |
| **B. Redis keeps its data on disk** | Redis does not come back empty | A setting where Redis runs, not code. It can still lose its last second |
| **C. Gateways notice that Redis restarted** and grant nothing until every gateway has published again | Closes the gap | Every Redis restart pauses all new replies for a renewal, including restarts that lost nothing |

**Still open.**

- *Seeing it.* A gateway that cannot reach Redis says so in its log, once when it starts serving from its own count and once when Redis is back. `/debug/admission` and `/metrics` do not show it, and nothing counts how often a server was overfilled. A metric would be a change to a shared contract.
- *Option B for Redis coming back empty* is the likely choice once there is a real Redis to configure, in phase 2.

## 20. What does the autoscaler do about what it cannot see or remember?

**Why it comes up.** The decision was chosen on a simulator, where every count is exact and nothing is forgotten. The program that carries it out reads its counts over HTTP from gateways that can be down, starts servers that can fail to come up, and can itself be restarted. The plan says "leader election" and "no orphaned servers" and leaves the rest open.

**What the code does.** `docs/autoscaling.md`, "The program that carries it out", has each rule and its reason. The choices that could have gone another way:

| Choice | Taken | The other way | Why |
| --- | --- | --- | --- |
| One of two gateways does not answer | Change nothing | Decide from the gateway that answers | With one gateway in use at a time, the silent one may hold every request. Deciding from the other would stop the servers under them. Tested |
| When to stop a draining server | After it has shown nothing running for `-empty-for` (5 s), or at the drain deadline | At the first empty reading | The failover work found that a request handed over just before a drain is counted late, by up to a second with Redis. Tested |
| A running server no gateway lists | Stopped once that has lasted `-start-timeout` over looks that saw every gateway. A look that could not see starts the count again | Count from when the server was last seen ready, or from when it was started | A gateway that was down or has just been started again lists no server either. Counting the outage stopped a healthy server in 5 of 6 rounds on the real programs (found in review). Tested |
| What a look that cannot see every gateway learns about a server | Nothing. A running server is taken to be doing what it was last seen doing | Call it starting, as a process no gateway lists | The second way timed gateway outages as server starts and handed the forecast a startup time of 4 ms, or of 1.1 s, with no server started (found in review). Tested |
| Which starts are timed | Only those this autoscaler made and watched to the end | Any server seen going from starting to ready | See the row above. A resumed server and a gateway restart are not starts. Tested |
| The spending cap while a gateway is silent | Stop every server outright | Change nothing, as for everything else | A silent gateway would otherwise keep three GPUs on past the cap for as long as it stays silent. Tested |
| How the pool knows a process is its server | The process shows the command line written down when it was started | It shows the command line today's flags would give | An autoscaler restarted with a server setting changed lost every running server the second way: they ran on uncounted and unstopped, and 24 more starts in 12 s failed on the taken port (found in review). Tested |
| A server the gateway set aside | Counts as on | Counts as failed, start another | It is still paid for, and the gateway tries it again by itself. Starting another for every breaker trip would start servers in bursts |
| The autoscaler is shut down | Servers stay on | Stop them | Replies are running. The next autoscaler finds them through the pool's files |
| Who acts, of two autoscalers | A claim in Redis that runs out | Both act, since `Reconcile` gives both the same steps | Both acting is safe only if both see the same counts at the same moment, and they do not. Nobody acts while Redis is down, which leaves the servers as they are |
| Where the quiet-period memory and what was watched of each server live | In the autoscaler, dropped while another holds the claim | In Redis | Losing them only delays a removal or a stop by one wait. Keeping them across a time standing by stopped a drained server on the first reading back (found in review). Tested |

**Still open.**

- *Closed with the two-cloud work:* the money spent was kept in the autoscaler's memory, so a restart set the spending cap back to zero, and of two autoscalers each counted only what was on while it held the claim. The bill is now a file written at every look (question 23). The number that is true is still the cloud's own bill, which nothing reads.
- **The cap is not a hard stop.** At the cap servers are drained and then stopped, so the bill passes the cap by what they cost while they drain (question 14). On the real programs a cap of $0.002 ended at $0.0075 spent.
- The autoscaler's keys are flags (`-key`, `-server-key`), which every user of the machine can read in the process list, and the server key is copied onto each server's command line and into the pool's records. That is fine for the fake servers. Before a real key they have to come from environment variables, as the gateway's do.
- The plan's exit test, a week with no orphaned servers, has not been run as a week. `make soak` runs it short: the autoscaler, the gateway and servers are killed at random under load and the server processes are counted from outside (docs/autoscaling.md, "A long run with everything killed"). It found no server left behind, and it does not cover what only goes wrong over days.
- An autoscaler killed in the instant between starting a server's process and writing down its number leaves a process the pool does not know: an orphan. Nothing finds it today. On AWS the same gap is closed by tagging the instance in the call that starts it and listing by tag, which is how the pool should work there.
- *Changed with the two-cloud work, for two clouds only:* a server that never came up was tried again at once, for ever. With more than one cloud its cloud is now left alone for a minute, then two, and so on up to 32, and the next start goes to another (question 23). With one cloud it is still tried again at once, for ever: question 23 has why.

## 21. On Kubernetes, how many gateway pods run, and how is one replaced?

**Why it comes up.** Phase 5 asks that a rolling update of the gateway drops no request in flight. Kubernetes' usual answer for a program that must stay up is several copies behind a Service, which spreads connections over them. Question 18 chose the opposite for the gateway: one takes the requests, because the line, the turns and the cache account are in its memory. The two have to be made to fit.

**What the chart does, and why.** One gateway pod. A rolling update starts the new pod first and tells the old one to stop only when the new one is ready (`maxSurge: 1`, `maxUnavailable: 0`), and the old one finishes what it has (design note 28). For the length of one hand-over two gateways hold slots, which is what the count in Redis is for (design note 25). Chosen on the evidence below, and Alan's to overrule.

Measured on the local cluster, 20 agents and a person sending requests for 30 seconds, the gateway replaced at second 8:

| | Requests | Failed | Replies whole |
| --- | --- | --- | --- |
| A plain Deployment and Service, before design notes 27 and 28 | 583 | 456 (78%) | 22% |
| The chart, clients that keep their connections, 3 runs | 126 to 132 | 0 | 100% |
| The chart, clients that connect anew for each request, 2 runs | 129, 130 | 0 | 100% |

`make k8s-verify` repeats the last two on every pull request, with a 40-second reply running through the swap.

| Option | Good | Costs |
| --- | --- | --- |
| **A. One pod, the new one started first** (taken) | Measures as above. One line and one cache account at all times but the hand-over. Nothing new to run: no front door pod, no second gateway. A crashed gateway is started again by Kubernetes | A crash is an outage of seconds: measured twice with 20 agents and the gateway's process killed at second 8, the replies that were running were cut, requests were refused until the gateway was back about six seconds later, and the first ones after that waited up to 15 seconds more for the dead gateway's slots to run out in Redis (question 7). 88 and 89 replies arrived whole in the 30 seconds, against about 130 with no crash. A lost machine is worse: Kubernetes by default waits five minutes before it gives up on a silent machine and starts the pod elsewhere. Cannot be measured on a one-machine cluster |
| **B. Several pods behind the Service, all in use** | The Kubernetes default. A crash cuts only the replies of one pod | Question 18's option A: two lines and two cache accounts, 64% of prompt tokens found cached against 79% |
| **C. Two gateway pods and the front door of design note 24**, as pods: a StatefulSet for two gateways with fixed names, and front door pods behind the Service | A crash or a lost machine costs no waiting request anything: the front door moves it to the standby. It is the design question 18 already chose | Three more pods, and the front door becomes a program in every request's path that must itself be replaced without dropping a reply, which it was not built for (it was built to run beside one client). A rolling update of the gateways is no better than A. KEDA and the autoscaler must add up two gateways. Not built on Kubernetes |
| **D. Two gateway pods, and Kubernetes picks the one in use**: a leader chosen with a Kubernetes Lease, and the Service pointed at it by a label | No front door | A Service change does not move requests that are already waiting at the old leader, and nothing ends a cut reply with the error event. The gateway would need a Kubernetes client. Not built |

A was taken because the finish line of this phase is the planned restart, and for that A is as good as C with fewer parts. C is the answer to a different failure, a gateway or machine that dies, and its benefit can only be shown with more than one machine. It is the natural next step in part B of this phase, on a real cluster.

**The choices inside A.**

| Choice | Taken | Evidence, and what else was weighed |
| --- | --- | --- |
| How a model server's heartbeat reaches a gateway pod that has just started | A headless Service that lists every gateway pod, ready or not, looked up every second (design note 27) | With heartbeats through the ordinary Service the new gateway listed no server when it became ready (`make k8s-verify` fails with that change). Asking the Kubernetes API for the pods was weighed: exact, and it puts a Kubernetes client into every model server |
| Whether the old gateway stays on that list while it finishes | Yes (`publishNotReadyAddresses`) | Without it the old gateway lost its servers about four seconds after it was marked for removal, and the requests that reached it afterwards hung: 53 requests done in the 30 seconds against 136. `make k8s-verify` fails with that change |
| When a new gateway counts as ready | When it answers `/healthz`, and not before it is three seconds old, so that it has heard from the model servers | Without the wait, Kubernetes called a new gateway ready when it listed 1 and 2 of the 3 model servers (two runs), and `make k8s-verify` fails. No request was refused then, in four runs under load, even with `wait_for_server_seconds` at 0, because the others registered within a second. What the wait protects is the choice of server, which the gateway would otherwise make from a partial list. A `/readyz` that says "I have heard from a server" was weighed and not built: with scaling to zero, no server at all is a normal state, and a gateway must be ready then to hold the request in its line |
| How the cluster is given time to stop sending to the old gateway | The gateway's own handover: told to stop, it serves new requests for five more seconds (`shutdown_handover`, design note 28). No `preStop` sleep | With no wait at all, 8, 11 and 9 of 300 requests to an idle gateway were refused during a replacement. With the handover at a millisecond, `make k8s-verify` fails on a refused request. With five seconds it passed four runs of four. The first version used a `preStop` sleep of five seconds, which measured the same (none refused in five runs). It was taken out when the review showed that the gateway needs a handover of its own for clients that Kubernetes does not steer. Two waits for one job would cover for each other, so that taking either out fails no check (reasoned, not measured). Under load the wait is not what saves requests: a gateway with work to finish stays anyway |
| What a gateway told to stop does with a request that still arrives | Serves it during the handover. After it, a chat request on a new connection is refused with `503` and `Retry-After`, and a connection that was already open brings one last request (design note 28) | Serving everything, the first version, never ends while clients send straight to the gateway: with six such clients it served 71 more requests and cut 6 replies at the 30-second limit (the review's run). Refusing from the first moment hands a `503` to clients behind the front door for the two seconds it needs to notice. Refusing by the clock alone, also on connections already open, failed 3 of 135 requests in the replacement under load. Making the front door send a refused request to the other gateway was weighed: it would allow refusing at once, and it would put a new agreement between the two programs where a few seconds of waiting do the same |
| How long the old gateway may take | 15 minutes, and its own limit a little under that | A reply of 40 seconds arrives whole in the checks. With the limit at 1 second the check fails. 15 minutes is a placeholder: OpenCode waits that long between pieces of a reply (question 2) |
| Starting the new pod before the old one is told to go | Yes | With the old pod removed first, `make k8s-verify` fails: one of 300 requests to an idle gateway was refused, in three runs of three. The old gateway says "not ready" once it is told to stop, Kubernetes stops sending to it after three failed checks, and the new one is not ready yet. In the first version, which paused before telling the old gateway, no check caught the other order, because the pause outlasted the new pod's start. With a gateway made to take nine seconds to be ready, old-first then lost 4 and 5 of 400 requests and new-first none (two runs each) |

**Still open.**

- *Option C on a real cluster*, and with it what a crash costs there.
- *The order between two gateways during the hand-over.* While the old gateway finishes its line, both hold slots, and between two gateways it is whoever asks Redis first (question 1). In practice the old one wins: it hands each freed slot to its own next request at once, and the new one asks every 100 ms. So requests at the new gateway wait until the old one's line is empty. That is close to arrival order, and in one replacement it cost nothing that shows: the longest agent's request took 10.8 s where the median was 10.5 s under that load, and a person's question 0.26 s. With the gateway replaced twice ten seconds apart, three gateways stood in that chain, and 1 to 10 of about 135 requests took more than 20 seconds. A person's question still took 1.8 s at most. Seen only when requests always outnumber slots, which this load does on purpose.
- *A gateway restarted in place waits out its own old lease.* After a crash Kubernetes restarts the gateway in the same pod. It comes back under a new gateway ID, and the dead one's slots stay booked in Redis for one lease, 15 seconds (question 7). On Kubernetes the pod's name could be the gateway's ID, so that a restarted gateway knows the old slots were its own and frees them at once. Not built: it is the waiting line's piece.
- *Name lookups that are cached.* The local cluster's DNS does not cache answers for the cluster's own names. A cloud cluster may cache them for up to 30 seconds (for example with a DNS cache on every node), and a new gateway would then be found that much later. The three-second wait before a new gateway is ready would not cover it. To check in part B before this design is trusted there.
- *A model server with nothing to do takes two heartbeats to leave.* Told to stop, it first says "draining" twice, so that the gateway has heard it before the door closes: two seconds at the default heartbeat, where it used to exit at once. The autoscaler's local pool stops servers one after another inside one look, so several stops in a look take that long each, and at the spending cap that is time paid for (question 20). A server that knows no reply is running and has had its "draining" answered could leave after one. Not built.
- *A model server on Kubernetes that is a real vLLM.* It needs the heartbeat sender beside it and a step that drains it before it is told to stop (design note 28).

## 22. On Kubernetes, who decides how many model servers run, and from what?

**Why it comes up.** The plan's phase 5 says "KEDA scales on queue length". Phase 4 built an autoscaler of our own (question 12). Both want to set the number of model servers, and two controllers that each set the same number undo each other's work. The plan compares them later. What had to be settled now is how they share one Deployment, and which numbers KEDA reads.

**What the chart does, and why.** One switch, `keda.enabled`. With it on, the Deployment of model servers states no number of copies and KEDA owns it. With it off, the number is `fakeserver.replicas`, and that is where our autoscaler would write. KEDA reads the gateway's `/debug/admission` every two seconds and aims for

    servers with a reply running  +  requests waiting / slots per server

Chosen on the measurement below, and Alan's to overrule.

Measured on the local cluster with three agents and a person for 90 seconds, two slots per server, at most three servers, 20 seconds before a server is removed:

| Rule | Servers it asked for | Pods started | Requests done | Agent's wait, average / 95th | Person's wait, average |
| --- | --- | --- | --- | --- | --- |
| **A. The line only**, as the plan says: `waiting / slots` | 1, 2, 0, 1, 3, 0, 1, 3 | 8 | 154 | 2.8 s / 9.76 s | 1.08 s |
| **B. Busy servers plus the line** (taken): `busy + waiting / slots` | steady at 2 | 2 | 208 | 1.71 s / 1.75 s | 0.62 s |

No request failed under either, because a model server that is removed drains first (design note 28).

| Option | Good | Costs |
| --- | --- | --- |
| **A. KEDA on the line only** | One number. The plan's words | An empty line is read as "no servers needed" while every server is busy. It removes servers from under their replies and starts them again: four times the starts in the table. On GPUs each start is minutes of paid loading |
| **B. KEDA on busy servers plus the line** (taken for the chart) | Steady when the load is steady. Still goes to zero when nothing runs, and still grows when anyone waits | It knows two numbers. It cannot see that agents are active and between requests, so it can remove a server whose cache they are about to need. It has no spending cap |
| **C. Our autoscaler sets the Deployment's number** | The rule of question 12: sized by the agents' conversations, a quiet period, a spending cap. It picks which server to drain | Needs a way to tell Kubernetes which pod to remove, which a Deployment does not offer directly (below). Not built |
| **D. Kubernetes' own autoscaler on CPU** | Built in | A model server's CPU says nothing about whether it has room. Not considered further |

**Still open.**

- *The comparison the plan asks for*, KEDA against our autoscaler on the same load. They can now both drive the same chart.
- *Which server goes.* When KEDA lowers the number, Kubernetes picks the pod to remove by its own rules (not ready first, then newest). It does not know which server is idle or whose cache is warm. No reply is lost, because the pod drains and is given 15 minutes. The conversations cached on it are lost. Our autoscaler drains the server the gateway can best spare. On Kubernetes it could say which pod with the `controller.kubernetes.io/pod-deletion-cost` annotation, or by managing pods itself.
- *The times.* A server is removed after the need has stayed lower for 30 seconds here (20 in the checks). With real servers that take minutes to load, that has to be minutes, as in question 12.
- *Two gateways.* KEDA reads one address. With a standby gateway (question 21) it would have to add up both, as our autoscaler does.
- *A request that arrives with no server running* waited 6 to 8 seconds here, 5 of them the fake server's pretended loading. Question 13 is the same question with real numbers.

## 23. With model servers in two clouds, where does the next one start?

**Why it comes up.** Alan asked for GPU servers in AWS and Azure behind one gateway. The approved outline says the autoscaler chooses by price, startup time and availability, tries Azure when AWS has no GPUs, and holds both clouds to one spending cap. It does not say which of the three decides when they disagree, or what happens after the cheap cloud has machines again.

**What the code does.** Design note 30 has the rules. Chosen by Claude on the simulator's numbers and Alan's to overrule. Prices checked on 28 Dec 2026: AWS g7e.2xlarge $3.36 an hour, and the smallest Azure size with one whole GPU of the same kind, NC144ds, $6.38. So Azure is the backup here, not the cheap one. All ten loads, five seeds, the forecast rule:

| Clouds | Dollars | Server hours in Azure | Requests unfinished | A person's first token | A swarm request |
| --- | --- | --- | --- | --- | --- |
| AWS alone | $92.92 | 0 | 0 | 16.1 s | 19.8 s |
| AWS alone, and it has no machine for 30 minutes | $88.96 | 0 | 0 | 188.4 s | 37.8 s |
| AWS and Azure, AWS has no machine for 30 minutes | $130.23 | 11.3 (40%) | 0 | 16.3 s | 20.0 s |
| The same without moving servers back | $155.23 | 20.6 (75%) | 0 | 16.3 s | 19.9 s |
| Both have machines | $92.92 | 0 | 0 | 16.1 s | 19.8 s |
| Azure starts in 1 minute, cheapest first | $92.92 | 0 | 0 | 16.1 s | 19.8 s |
| Azure starts in 1 minute, fastest first | $172.28 | 27.0 (100%) | 0 | 5.8 s | 18.7 s |

| Choice | Taken | The other way | Why |
| --- | --- | --- | --- |
| What decides the order | Price, then startup time | Startup time first, or a score of both | Fastest first is worth 10 seconds to a person and costs 85% more, and only if Azure really starts three times sooner. Nothing says it does: same GPU, same image. A score needs a price for a second of waiting, which is question 8 and unanswered |
| A server left in the dear cloud | Moved back: start one in the cheap cloud, drain the dear one when it is ready | Leave it until the load drops | $25.00 less on the run above and no request slower. Left alone, the dear server stays for as long as the load needs it |
| How long a failed cloud is left alone | 1 minute, doubling to 32 | A fixed time, or until told | A cloud out of machines is usually out for a while, and each try on a real cloud costs an API call and sometimes minutes of a machine that never comes up |
| A server that dies while serving | Started again in the same cloud at once | Close the cloud | The cloud gave a working machine. Closing it would send work to the dear cloud for one crash |
| When the replacement of a dear server is started | Only once the decision would take a spare server away at its next look: a whole quiet period watched, and no more servers asked for during it than are on | As soon as the cheap cloud is open | Started at once, the replacement and the dear server both stay on until the quiet period is over, and each look in between starts another replacement. Measured on the real programs with the default five-minute quiet period: three servers on for a load that needed one. The wait costs 0.2 Azure hours in the simulator ($130.23 against $129.54) |
| With one cloud, a start that is refused, a server that never comes up, a server that is lost | Tried again at the next look. Nothing is left alone | Leave the cloud alone as with two | Leaving a cloud alone decides where the next server goes, and with one cloud there is nowhere else: it only makes agents wait. Measured three ways. The simulator, AWS alone with no machine for 30 minutes: left alone with a doubling wait, 298 requests were never finished and a person waited 478 s, and asked again at every look, none and 188 s. The real programs, the only server hung: an agent waited 68 s against 13 s (the review). The soak, which now freezes servers: its last request was not answered in 30 s, and is answered in 11 to 14 s now, as on main. The price: a cloud that can give no working server is asked for ever, until the spending cap. A server that never comes up is tried again one start timeout apart, and a refused start is asked again at every look, a second apart by default, which a real cloud's API will throttle (to look at in phase 2). That is what the code did before there were clouds |
| With two clouds, no server is on, and every cloud that has one to give is being left alone | One server is started all the same, in the cloud that failed longest ago | Wait until a cloud's wait is over | The same reason as the row above: nobody is served otherwise. The case it is for is the one the second cloud exists for. AWS has had no machine for hours, and the one Azure server hangs: on the real programs the agent waited 67 s for an answer with the wait and 12 s without, the same as with one cloud (the review found it, `reviews/pr-25-cheap-cloud-full-and-hung-server.sh.txt`) |
| The same, but a server is on and more are wanted | The closed cloud is waited for | Start there as well | Measured by the review on the real programs, two servers wanted, one cloud whose servers are never heard (`reviews/pr-28-never-heard-cloud.sh.txt`): started whenever wanted, a server nobody hears ran 99% of the time and the minute cost $0.162. Waited for, 31% and $0.087, as before this rule. The agents are served by the server that is on |
| A failure in a cloud that is still closed | Does not close it for longer | Doubles the wait like any failure | Such a try is made only for want of another cloud, and can be made at every look. Measured by the review, both clouds refusing for 9 s (`reviews/pr-28-both-clouds-refuse.sh.txt`): doubled each time, the cloud that lost the race was left alone for another 945 s with machines to give. Now 37 s, what is left of its first wait |
| Where the bill lives | A file, written at every look | Redis beside the claim, or the cloud's billing API | A file needs nothing new and is tested across a restart and a handover. See below for its limit |

**Still open.**

- **Nothing moves back when every allowed server is already running.** The move starts the cheap server first, and at the limit of servers there is no room for one more. On load 4, which holds three servers for hours, 2.4 of 2.5 Azure hours stayed in Azure. The other order, drain the dear one first, gives up a server the load needs. Raising the limit by one for the length of a move would do it and is not built.
- **Two autoscalers on two machines do not share a file.** They must be given the same folder, which on one laptop they are. On real machines the bill belongs in Redis beside the claim, or better, is read from the cloud.
- **The prices are flags.** A real price changes by region and over time, and Spot prices by the minute. Nothing reads them from the clouds.
- **A third thing the outline names, availability, is only learned by failing.** The autoscaler tries the cheap cloud and is refused. Clouds publish capacity hints (AWS Spot placement scores, for one) and none is read.
- **At the same price the order of clouds uses the startup time given as a flag**, not the one measured since. The forecast does use the measured time, kept for each cloud.
- **A bill file that cannot be read stops every step** until someone has looked at it, and the stop at the spending cap is one of those steps: the servers that are on stay on, and paid for. That is the safe side for the count of money and the wrong side for a swarm that needs a server. A file that cannot be written is only logged, and the next look counts from the last one that was written.
- **The bill file is not forced to the disk.** Each look writes a new file and renames it over the old one, so a killed autoscaler never leaves half a bill. A machine that loses power can still leave an empty file, which is the case above.
- **A cheap cloud whose servers come up and are then lost, again and again**, moves the servers out and back once each `-retry-cloud`. The wait doubles only while no server there becomes ready, and one that did sets it back to the start. Not run.
- Quotas. A new account can start no GPU at all in either cloud until a limit is raised, and the autoscaler would see that as a cloud with no machine, for ever. The doubling wait stops at 32 minutes, so it keeps asking.

## 24. What happens to model servers the gateway can no longer reach?

**Why it comes up.** The clouds are joined by a private link. Alan's outline: if the link breaks while the Azure servers still run, their work goes to AWS, and those servers must still get shut down, for example by turning themselves off after losing contact for a while. On the plan's network (Tailscale) a broken direct path falls back to a relay, which is slower and not cut, so a full cut is the rare case. It is also the one that costs money quietly.

**What the code does.** Design note 31. Chosen by Claude, Alan's to overrule.

| Choice | Taken | The other way | Why |
| --- | --- | --- | --- |
| A request already sent to a cut-off server | Given up when the server's heartbeats have stopped and the try has heard nothing, at two looks one `drop_after` apart | Wait for `idle_timeout`, or shorten `idle_timeout` | On the real programs the request waited 2 minutes 1 second the first way and 6.1 seconds with the rule. A shorter `idle_timeout` would also cut a healthy server that is reading a long prompt |
| The same, by another signal | Heartbeats | TCP keepalive on the connection to the server | Keepalive notices a dead path and not a frozen program, its timing is set per system, and the link stand-in cannot show it, since it keeps both connections open. Heartbeats were there already |
| How many looks | Two | One | With one, a single late heartbeat moves a request that was about to be answered. Tested with `drop_after` at a second and a heartbeat stopped for one look |
| A reply that keeps arriving while heartbeats have stopped | Left to finish | Moved | The heartbeat goes to the gateway and the reply comes from the server, on different connections. If the reply arrives, the server is reachable |
| Who stops the cut-off servers | The autoscaler, after `-lost-after` (30 s), through the cloud's own controls. And each server itself, after `-stop-after-silence` | Only one of the two | The autoscaler can be on the wrong side of the break, or down. A server cannot be trusted to stop itself if its program has hung. Each covers the other |
| Where the replacement starts | The other cloud: a lost server closes its cloud for a while | The same cloud | Starting it again behind the same broken link buys a second unreachable server |
| A server that went away before any gateway listed it | Counts as a failed start and closes the cloud | Start it again there | A server behind a cut link turns itself off before it is ever listed. Without this rule it was started again in the same cloud for ever (seen on the real programs) |

**Still open.**

- **On Azure, turning itself off does not stop the bill.** A machine shut down from inside is "stopped", not "deallocated", and is charged the same. The server has to call Azure to deallocate itself, with the machine's own identity. The fake server only exits. To be built with the first real Azure server.
- **The three times have to be in order**: `drop_after` (3 s), then `-lost-after` (30 s), then `-stop-after-silence`, each several times the one before. If a server turned itself off before the autoscaler called it lost, the autoscaler would take it for a crash and start it again behind the same cut. Nothing checks the order of the three settings.
- **A drain sent to a cut-off server blocks the autoscaler's look** until its HTTP call times out. Seen, not fixed: the look after it is late by that long.
- **A slow link, not a cut one.** A relay can add tens of milliseconds. Routing counts that (question 11). Nothing moves servers out of a cloud because its link has become slow.
- **The gateway's rule and a client that reads slowly.** A try that is not being read from hears nothing either. It is given up only if its server's heartbeats have also stopped, so a slow client alone changes nothing.
- **A request that would have finished can be moved.** If only the way the heartbeats take is cut and the requests' own way is not, a try that says nothing for two looks is given up all the same. Every request that is not streamed is such a try, because nothing is heard on one until its end. And a break of the whole link that lasts 6 to 9 seconds moves every request on that cloud's servers, where before this rule they carried on when the link came back. Both cost reading the conversation again on another server, and neither loses a reply. A gateway that was itself held up for 4 to 8 seconds did not move any of 40 healthy requests (the review ran it).
- **With `-stop-after-silence`, gateways that are all down for longer than the limit turn every server off.** That is what the flag is for when the link is cut, and the same thing when the fault is the gateways'. The autoscaler starts servers again when a gateway is back. The limit should be longer than any gateway outage worth riding out.
- A stop that fails (the cloud's controls are down too) is tried again at the next look and is not tested. Nor is a bill file that cannot be written.

## 25. Where do the dashboards get their numbers, and how are they kept right?

**Why it comes up.** Alan asked for dashboards and alerts and agreed what should be on them. How the numbers reach them was left to the build. Design note 32 and `docs/monitoring.md` describe what was built.

**What the code does.** Chosen by Claude, Alan's to overrule.

| Choice | Taken | The other way | Why |
| --- | --- | --- | --- |
| How Prometheus learns which model servers exist | The gateway serves its own list at `GET /debug/targets` (HTTP service discovery) | A fixed list of ports in the config. Or the autoscaler writing a file of targets | The autoscaler starts and stops servers, so a fixed list shows every stopped server as broken. A file only works when Prometheus shares a disk with the autoscaler, which a real cloud does not give. The gateway already has the list, by heartbeat, and it is the list of servers that are really there |
| The line, the servers and the autoscaler's state | Read from the snapshot when `/metrics` is asked for | Gauges raised and lowered where things happen | A gauge has to be put right at every way a request can end, and the project's own worst bug is a slot that stays held. A number that is read cannot drift, and agrees with the debug pages by construction. The cost is one snapshot per collection, every five seconds |
| What each cloud has cost | The bill file keeps the dollars by cloud beside the total | Work it out in Prometheus from the servers' states and the prices | The second drifts from the bill the cap goes by: it misses whatever happened while Prometheus was down, and it samples states every five seconds where the bill counts every look |
| The fake server's metric names | vLLM's own, as of v0.36.0 | Names of our own | The dashboards are built on fake servers and must work on real ones. With our own names every panel would be rebuilt in phase 2, with nothing to test it against until then |
| Where the alerts live | Prometheus rule files | Grafana's own alerting | A rule file is text in git, and `promtool` runs a test of it with made-up numbers in a second: each alert has a case just under and just over its limit. Grafana's alerts are edited in the browser and have no such test. Grafana still shows the Prometheus alerts |
| How the dashboards are kept | The JSON Grafana reads, committed | A program that generates them | A generator is a second thing to learn, and it fights the browser: a panel tried in Grafana could no longer be exported and kept. What a generator would buy, every panel alike, is held by a test instead (`test/monitoring`) |
| How a wrong panel is caught | `make dashboards-verify` asks every panel's query through Grafana on the real programs and fails on one with nothing to draw | Review by eye | A misspelt metric name is not an error anywhere. It is an empty panel that looks like a quiet system |
| One pull request, the shared numbers first | The new numbers and the dashboards came in one pull request, with the changes to the shared contracts as its first commits | A small pull request for the contracts first, as the rule says | Only one branch could be worked on, and no other piece was in flight to be surprised. The rule's purpose, that a change to a contract is seen by itself, is kept by the order of the commits |

**Still open.**

- **Nothing here has met a real GPU.** The four hardware panels and the job that collects them (`deploy/monitoring/real-gpu/dcgm.yml`) are written from the names in NVIDIA's dcgm-exporter 4.10.0. NVIDIA renamed them on the way to that version, so the version of the exporter matters.
- **What vLLM calls cache use is not how full the cache is.** `vllm:kv_cache_usage_perc` counts memory held by requests that are running. Conversations kept for their next turn are not in it. Alan was told the per-GPU panels would show how full the cache memory is with conversations. vLLM reports no such number, so the panel shows what vLLM reports and says so, and the gateway's own count of reserved memory is on the overview.
- **The dashboards run beside the local programs only.** The Kubernetes chart starts neither Prometheus nor Grafana. On a cluster the usual way is an operator installed once (kube-prometheus-stack), with the chart adding what to collect. Not built, because a real cluster is phase 5 part B.
- **Only Linux was run.** On a Mac the containers reach the programs through Docker Desktop's `host.docker.internal`, which is written and not tried.
- **Prometheus asks the gateway with a source's key.** The debug pages take any gateway key, so Prometheus uses the laptop's. A key of its own that can read and cannot send requests would be better, and needs a kind of key the gateway does not have.
- **The autoscaler's and the model servers' `/metrics` have no key.** Both listen on `127.0.0.1` here. On a real network they need the private network or a key.
- **"Spent this month" is read from Prometheus's history,** 90 days on local disk. The bill file, not this panel, is what the cap goes by.
- **The idle cost is sampled.** A server counts as idle when nothing runs or waits on it and it wrote nothing in the last minute, looked at every five seconds. On the fake servers, whose replies take under a second, that over-counts.

## 26. Which alerts, at what limits, and who hears them?

**Why it comes up.** Alan agreed four alerts: the slowest waits too long, no servers while there is work, spending at 50, 75 and 90% of the cap, and a GPU on with nothing to do. Each needs a limit and a time it must last, and none was given.

**What the code does.** `deploy/monitoring/rules/alerts.yml`. Chosen by Claude, Alan's to overrule. Every number below is one line in that file, with test cases beside it in `alerts_test.yml` that must be changed with it.

| Alert | Limit taken | Why | What would change it |
| --- | --- | --- | --- |
| `WaitInLineHigh`, a person | The slowest 1 in 100 waited over 5 s, for 5 minutes | A placeholder. A person's request goes ahead of the swarm's, so more than a few seconds in line means the reserved slot is not doing its job | The answer to question 8 |
| `WaitInLineHigh`, the swarm | Over 60 s, for 10 minutes | A placeholder. The swarm is meant to wait when it is larger than the servers, and nobody watches it | Question 8, and what a real GPU does to reply times |
| `NoServerForWaitingRequests` | Any request waiting, or any refused because no server is on, with no server serving, for 5 minutes | A cold start is about 3 minutes, and a first request to an empty house is normal. Five minutes of it is a stuck autoscaler, the cap, or a cloud that gives nothing. Refused requests count because with the default settings nobody waits: a request that finds no server gets a 503 at once | The measured start time of a real server |
| `RequestStuckInLine` | The longest wait in line over 120 s while a server serves, for 2 minutes | Not asked for. A wait is counted when the slot is given, so `WaitInLineHigh` cannot see a line that has stopped moving. With a server up, that is a slot held and never given back, the fault this project is most afraid of. 120 s is a placeholder under the 5 minutes at which a coding agent gives up and leaves the line | Question 8, and question 2 on the agent's own time limit |
| `SpendPast…PercentOfCap` | 50, 75, 90%, at once, one at a time | The bill only grows, so waiting adds nothing. Shown one at a time so that 90% is not three alerts | A cap that resets each month would need the alerts to reset with it |
| `GPUIdle` | Nothing running, waiting or written for 30 minutes | The autoscaler removes a server after about 15 quiet minutes. Twice that is a server it has lost track of, or `-min 1` set on purpose | The autoscaler's `-quiet` and `-active-for` |
| `TargetDown` | A gateway or the autoscaler not answering for 1 minute | Not asked for. Without it, a dead gateway reports nothing, and every other alert reads "nothing" as "fine" | |

**Still open.**

- **Nobody hears them.** They show on the overview dashboard and on Prometheus's `/alerts` page. Sending them needs Alertmanager, one more container, and a place to send to: a phone push (ntfy, Pushover), email or Slack. That is a choice about Alan's phone and accounts, so it is his. Until then an alert only helps someone who is looking.
- **The waiting alert cannot see a request that is still waiting.** A wait is counted when the request gets its slot. A line that has stopped moving altogether adds nothing to the count. With no server serving it shows as `NoServerForWaitingRequests`, and with one serving as `RequestStuckInLine`, which reads the longest wait of a request still in line. A line that moves, slowly, behind servers that are up is the case `WaitInLineHigh` is for.
- **The first version of `NoServerForWaitingRequests` could not fire with the default settings.** It asked only for requests waiting. The review of pull request 31 ran the real gateway with no server for 7 minutes on `config.example.yaml`: 1,254 replies, each a 503, and the alert never pending. With a wait of 240 s and one client it stayed pending for 12 minutes and never fired, because one reading of an empty line between two requests started the five minutes again. Both are cases in `alerts_fine_test.yml` now.
- **One refused request is not seen.** The refusals are counted as a rise over five minutes, and a count that appears at 1 and stays there has not risen. A second refusal shows it.
- **The limit on a wait is as coarse as its buckets.** Waits are counted in buckets that double, 2.56 s and 5.12 s around the person's limit. Finer buckets near the limit belong with the answer to question 8.
- **No alert for a model server that keeps failing, for Redis being down, or for an autoscaler that has stopped looking.** Each has a panel. They were not on the agreed list, and an alert nobody hears is cheap to add later.
- **The three spending alerts assume the cap is for good.** The autoscaler's cap never resets. If it becomes a monthly budget, the bill and these alerts change together.

## 27. Should a trained model decide which quiet agents still count?

**Why it comes up.** How long a quiet agent counts as active moves the bill more than the choice of scaling rule does (question 12, and the last table of "What was measured" in `docs/autoscaling.md`), and it is one number for every agent: ten minutes. Alan asked whether a machine-learning autoscaler could be built and how it would work, and agreed to an experiment in the simulator, with today's autoscaler staying the default whatever it found.

**What the code does.** Nothing in the `autoscaler` program changed. `internal/autoscale/learn` and `cmd/scalelearn` are the experiment, and `make scale-learn` runs it. `docs/autoscaling-ml.md` has the design, the data and every number. Chosen by Claude, Alan's to overrule.

| Choice | Taken | Why | The alternatives |
| --- | --- | --- | --- |
| Keep the clock or use the model | **The clock.** | On 30 days of real conversations the model was 2% cheaper at the same wait. On a made-up load of a shape it had not seen, people waited twice as long. With 18 requests a day to learn from it was worse than the clock | The model as the default: not supported. The model beside the clock, used only when it has enough data: possible later, and needs the gateway's own log first |
| What the model predicts | Two chances: this quiet conversation sends again within eight minutes, and a new conversation begins within eight minutes | Knowing for certain who comes back was cheaper and made people wait twice as long, because a person's next question is a new conversation. The clock was doing both jobs with one number. On the real trace neither guess gains anything alone (0.9% dearer and level), and the two together gain 2% | One chance for returns only (measured, as "the truth"). The number of servers directly, or reinforcement learning: not tried, since a wrong answer has no limit and there is too little data |
| How a chance becomes a decision | One bar. At or over it a conversation counts, and the sizing rule is unchanged | Late costs a person a wait and early costs money, and they are not equal. One dial says how many kept servers a dropped agent is worth, and it is the only thing to tune | A fixed 0.5. Weighting the training examples. Counting each conversation's memory times its chance |
| What stops a wrong model | Every conversation counts for a minute, none past thirty, and a missing model means today's ten minutes. The limit of three servers, the cap and the quiet period are as before | An unattended swarm must not depend on a model being right | No guards, which makes the comparison simpler and the result unusable |
| What it is compared with | The clock at nine settings, a hand-written rule that scales with each conversation's own pauses, and the truth from the simulator, each tuned the same way on runs held apart | A model compared with one setting of the clock measures how well that setting was picked | Today's clock alone |
| Real data | BurstGPT's conversation logs (CC BY 4.0), one session in five stored in the repository | The only public trace found with session IDs over weeks. It is people chatting, not coding agents | Mooncake (Apache 2.0): conversations can be rebuilt from its prompt hashes, but it is one hour long. No public trace of coding agents was found |
| The kind of model | Forty small boosted trees, written in Go | The inputs are few, on different scales, and matter together. No dependency, and the trees can say which inputs they used | A weighted formula (logistic regression). A neural network, for which there is neither the data nor the need |

**Still open.**

- **Whether to log real prompts for training.** The experiment's limit is its data. The gateway sees every prompt, and a log of conversation, size and time is all the model needs. It is a file the gateway writes on the request path, so it is Alan's decision, and it is not built.
- **Whether the gateway should tell the autoscaler how a reply ended.** A reply that ends in a tool call means the agent is coming back. One that ends in text means it waits for a person. That is a fact where the model has a guess. Knowing who comes back was worth 9% on the real trace, and the model's guess at it from timing was worth nothing by itself: its 2% needs the second guess beside it ("Where the 2% comes from" in `docs/autoscaling-ml.md`). It needs a field in `/debug/admission` (a shared contract) and loads in the simulator whose agents finish tasks.
- **The test days were looked at twice before the last version of the model.** The features and the size were both changed after a full run. The three versions gave about 2%, about 1% and 2.1% on real conversations, which is the honest error bar on the result.
- **Nothing here ran on a GPU or on the real programs.** The model changes only who is counted, so `make scale-real` would cover it the day it is wired into the autoscaler.
