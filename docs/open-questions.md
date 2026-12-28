# Open design questions

Building and reviewing the skeleton and the pieces after it turned up decisions the plan leaves open. Each one is Alan's to make. The skeleton does something simple for each so that it runs, and that placeholder is named here so it is not mistaken for a decision. The options and trade-offs are listed without a recommendation, as the plan's design loop asks.

## 1. What is the waiting line made of in Redis?

**Why it comes up.** The plan says "Redis Streams queue with priorities". Two facts make that less obvious than it sounds.

First, a streamed reply flows back over the connection the client opened to one gateway. So a waiting request is never handed to a different worker, the way a job in a classic work queue is. It is more like a ticket at a deli counter: the customer stays at the counter and waits for their number. What Redis holds is the line of tickets, not the work.

Second, the fairness decision needs the line to be reordered. Interactive requests go ahead of swarm requests, sources take turns, waiting raises priority, and small requests are fast-tracked. A Redis Stream is an append-only log in arrival order. It can be read from, but its entries cannot be reordered.

| Option | Good | Costs |
| --- | --- | --- |
| **A. Streams with consumer groups**, one stream per priority level | Built-in "pending" list and claiming, which is leases for free. The best-known Redis queue, so it is good interview material | Order inside a stream is fixed. Fair turns, aging and small-first all need reordering, so they must be faked with many streams or done outside Redis. Removing a canceled request from the middle is awkward |
| **B. Sorted set scored by priority, with Lua scripts** | Any order is possible, because each ticket's score can be recomputed. Canceling is one delete. Taking a slot is one atomic script | Leases are built by hand, with expiring keys and renewal. Less famous than Streams, though a sorted set as a priority queue is a classic pattern too |
| **C. Both**: a sorted set for the line, a Stream for the dead-letter queue and the event log | Each structure does the job it suits. An append-only log is exactly what a dead-letter queue and an event history want | Two structures to learn, test and keep consistent |

**Placeholder in the skeleton.** No Redis. An in-memory line, first come, first served.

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

**Placeholder in the skeleton.** Option A, behind the `tokens.Estimator` interface.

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

## 8. What must the load test measure to pass, and how fast is "promptly"?

Questions 6 and 7 come with the Redis waiting line.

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
