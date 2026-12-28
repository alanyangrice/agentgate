# Open design questions

Building and reviewing turned up decisions the plan leaves open. This file is the record of each: why it comes up, the options and what they cost, and what the code does.

Questions 1 to 9 are from phase 1. They list options without a recommendation, and the code does something simple for each, named there as a placeholder so that it is not mistaken for a decision.

On 28 December 2026 Alan asked for the design the evidence best supports, and not one that waits for his decision. So from question 10 on, each question says which option the code takes and what the evidence is, with the alternatives beside it. Any of them is still his to overrule, and a choice that cannot be undone or that spends money goes to him first.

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

## 10. How does the gateway learn which model servers are alive?

**Why it comes up.** With one fixed list in a config file, a server that dies is tried again and again, and a new server needs a gateway restart. Phase 3 asks for servers that register themselves, send heartbeats, and are dropped when they die.

**What the code does, and why.** Each server sends the gateway a heartbeat every second with its address and size. The gateway drops a server it has not heard from for 3 seconds (design note 15).

| Option | Good | Costs |
| --- | --- | --- |
| **A. Servers send heartbeats** (taken) | A new server needs no change at the gateway, which autoscaling needs. One request does both jobs: "I exist" and "I am alive" | Proves that the server's process can reach the gateway, not that the gateway can reach the server or that the GPU still answers |
| **B. The gateway polls each server's `/health`** | Tests the direction requests travel in | The gateway must be told about each server first, so it still needs a list from somewhere |
| **C. Both**: heartbeats to join, polls to stay | Catches a server that is alive and unreachable | Two mechanisms and two sets of numbers |

A is taken because it is the only one that works alone, and because the failure B adds, a server that heartbeats and cannot serve, already shows up as failed requests, which the failover piece has to handle anyway.

**Still open.**

- *The numbers.* 1 second and 3 seconds are placeholders (`registration.drop_after`, and `-heartbeat` on the server). Dropping sooner means fewer requests tried on a dead server. Dropping later means a short network blip does not drop a healthy server, which costs more than it looks: the gateway forgets what that server has cached, and its conversations are read again elsewhere.
- *Two gateways.* The list is in one gateway's memory. Either every server sends heartbeats to every gateway, or the list moves into Redis. The first keeps the property that a Redis outage changes nothing. The second is one place to look. It belongs to the second gateway piece.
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

**Still open.**

- *The numbers on a real GPU.* `prompt_tokens_per_second` is one configured number for every server, and the fake servers are told to read at the speed the gateway expects. A real server's speed depends on the GPU and on how busy it is. Phase 2's benchmarks give the number. The gateway could also learn it from the replies it sees.
- *The margin on a real GPU.* 3 was chosen where prompts take a tenth of a second to read. With real prompts it is seconds, and replies are longer too. The reasoning for a multiple does not depend on the scale. The value might.
- *The worst case of the margin.* When a conversation's server stays full and another is free, a request waits up to (1 + margin) times the extra reading before it moves. For a 100,000-token conversation read at 5,000 tokens a second that is up to 80 seconds with a free server standing by, to save 20. Under load that wait is what keeps the cache, and with long replies a margin of 3 still measured equal or better than 0 (design note 16). When nothing else is waiting it is only a loss. Two ways out, neither built: let the margin grow with the length of the line (measured once: 78% cached against 80% at 20 agents, and no such worst case), or cap the wait in seconds.
- *Load between servers that have room.* Servers with room are level unless their caches differ, and then the hash decides, so a server with one slot left is as good as an idle one. Before this change the server with the most free memory won. A real GPU answers more slowly the busier it is. To be looked at with phase 2's benchmarks.
- *Correcting the account.* A reply's usage block can say how many prompt tokens the server found cached, and the gateway already counts that in `gateway_cached_prompt_tokens_total`. It is not used to correct what the gateway believes.
- *Two gateways.* Each knows only what it sent. The hash makes both choose the same server for a new conversation. A conversation whose turns alternate between gateways is known to each only in part. The second gateway piece decides whether that is enough or the account moves into Redis.
- *The wait estimate* is simple: the average time a request holds a slot, divided among the busy slots, times the place in line. It ignores that requests on one server finish at different times. No measurement so far shows it matters.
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

**Still open.** Which of these Alan wants day to day. A three-minute wait also runs into question 2: OpenCode gives up on a request that has not answered in five minutes, and today a request that arrives with no server listed is refused at once rather than left to wait. Letting it wait changes a promise the waiting line makes, so that goes in its own pull request.

## 14. What is the spending cap, and what happens at it?

**Why it comes up.** Three GPUs left on by a bug cost about $240 a day. The plan has a hard limit of three servers and no limit in dollars.

**What the code does.** `Decide` takes a cap in dollars and asks for zero servers once it is reached, which beats `min_servers`. Servers drain first, so replies that are running finish, and the bill can pass the cap by what the servers cost while they drain: at most 84 cents with three servers and a 5-minute deadline. No cap is set by default. This is a placeholder.

**Still open.** The amount, and over what period (a day, a month, the life of the credit). What clients are told when the cap has stopped the servers. Whether stopping at the cap should cut running replies to hold the cap exactly.
