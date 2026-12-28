# Design of the skeleton

This describes what exists now, why it is shaped this way, and where the next three pieces of phase 1 plug in. Decisions that are still open are in [open-questions.md](open-questions.md).

## The path of one request

```mermaid
sequenceDiagram
    participant C as Client (OpenCode)
    participant G as Gateway
    participant L as Waiting line
    participant S as Model server
    C->>G: POST /v1/chat/completions with a gateway key
    G->>G: key to source, estimate prompt tokens
    G->>L: Admit(request)
    Note over L: waits here until a server has a free slot and room for the tokens
    L-->>G: Lease on one slot of one server
    G->>S: forward the request unchanged
    loop each piece of the reply
        S-->>G: event
        G-->>C: same event, flushed at once
        G->>L: Grow(tokens so far)
    end
    G->>L: Release(result)
    Note over G,L: if the server failed before any reply text reached the client, wait a moment and Admit again, avoiding that server
```

All of it is in `handleChat` and `attempt` in `internal/gateway/gateway.go`, read top to bottom. `handleChat` is the loop over tries, and `attempt` is one try on one server.

## The design choices

**1. The waiting line is one small interface.** The request handler asks one question: may this request run, and on which server? It calls `Admit`, waits, and gets a `Lease`. When the reply ends for any reason, it calls `Release`.

It works like the host at a restaurant. You give your party size, you wait, you are taken to one specific table, and you hand the table back when you leave. You never see how the host decides who is next. That is the point: priorities, fair turns between sources, aging and Redis all live behind `Admit`, and the handler does not change when they arrive.

**2. Choosing a server and reserving it are one step.** `Admit` returns a lease on a named server. If choosing and reserving were two calls, twenty agents arriving together could all see the same idle server and pile onto it. The routing rule (note 16) relies on it: the server it picks is taken before the next request is looked at.

**3. Admission counts tokens, not only requests.** A server has a number of slots and a number of tokens it can hold. Each request reserves its prompt plus a guessed reply length, and a share of each server stays unreserved. `Grow` raises a reservation when a reply runs past the guess. The guess is bookkeeping only. It is never sent to the model server as a limit, because that would cut replies short. These numbers are the plan's proposed defaults and live in the config file.

**4. A slot is freed in one place, and freeing twice is harmless.** Every way a try can end, finished, canceled, failed or refused, comes back to the single release in `attempt`. A request that is retried holds one slot at a time: the failed try's slot is given back before the request waits and joins the line again. The release is deferred, so a bug that makes the gateway's own code panic mid-request still gives the slot back. `Release` takes no context on purpose: a slot must be freed even when the request's own context is already dead.

**5. One wire carries a cancel everywhere.** The request's context ties the steps together. When the client disconnects, a waiting request leaves the line, the call to the model server is dropped, the model server sees its caller go away and stops generating, and the slot is released. This is decision 1 in the plan (stop at once and free the slot).

**6. Bodies pass through as the bytes received.** The gateway reads a few fields, such as the model name and the reply cap, and forwards the original bytes. Fields it has never heard of survive. A gateway that decoded and re-encoded requests would silently drop whatever a new client or a new vLLM version added.

**7. A failure after the reply has started travels inside the stream.** Once the client has been sent `200`, the status cannot be changed. So a model server failing mid-reply becomes an error event, and the stream ends without its closing `[DONE]`. A client can tell a cut-off reply from a complete one. Before any text is sent, the same failure is retried (note 13), and if every try fails it is an ordinary `502`.

A server can fail mid-reply in three ways, and the client sees the same thing for each: the connection is cut, the server goes silent, or the server reports its own failure as an error event. vLLM does the last one and then still sends `[DONE]`, so the gateway reads every event for an `error` field and never passes that `[DONE]` on. The error's `code` is an HTTP status. In the 400s the server is refusing the request itself, so the event is passed on unchanged and nothing is retried, the same as a `4xx` answer.

Not yet checked: that OpenCode retries by itself when it sees the gateway's error event (`type: upstream_error`, `code: 502`). The plan relies on that, and it needs a test against real OpenCode in phase 2.

**8. Every waiting line must pass the same tests.** `internal/admission/admissiontest` is a test suite written against the interface only. It is run three times: on the line with no ledger, on the line with Redis, and on a line whose ledger can never be reached. So "works the same with Redis, without it, and while it is down" is checked by a machine and not by reading code. The suite includes the order of the line, and a random-load test that hammers the line from 16 goroutines and checks that no server is ever over its limits.

**9. There is one waiting line, and Redis is a shared ledger beside it.** A waiting request is an open connection to one gateway. It cannot be handed to another gateway, so the line of waiting requests stays in that gateway's memory (`admission.Line`). What can be shared is the count of slots in use. Each gateway is the authority on the slots it holds itself, and it publishes that list to Redis. It is like cashiers who each keep their own till and also write their total on one shared whiteboard. `NewMemory` is the line with no whiteboard, which is correct for a single gateway. `NewShared` adds one: the `admission.Ledger` interface, kept in Redis by `internal/admission/redisstore`.

Three things follow from that split.

- *Taking a slot is one step.* It is a Lua script in Redis: add up what every gateway holds on that server, and add the new slot only if there is still room. Redis runs a script from start to end with nothing in between, so two gateways can never both take the last slot.
- *A gateway's list is a lease.* The list counts only until a use-by time, and every call the gateway makes pushes that time forward. A gateway that crashes stops calling, its list goes out of date, and the others ignore it. Nobody has to notice the crash or clean up after it. The use-by time is read from Redis's own clock, so gateways whose clocks disagree still agree on it.
- *A Redis outage changes nothing a client can see.* When Redis cannot be reached, the line carries on from its own list, which is the plan's decision for an outage. It is the same code as the line with no ledger, so the order of the line stays the same. When Redis is back, even empty after a restart, the gateway's next call publishes its whole list again. There is no repair step, because Redis only ever held a copy. A Redis that hangs, accepting calls and never answering, costs the one request that finds out a wait of one second, the time limit on a call. After that the line asks Redis again only in the background, away from the code that grants slots.

```mermaid
sequenceDiagram
    participant A as Gateway A
    participant R as Redis hash gateway:slots
    participant B as Gateway B
    A->>R: here is my list, and I want one more slot on fake-1
    R-->>A: granted. Others hold nothing
    B->>R: here is my list, and I want one more slot on fake-1
    R-->>B: refused, fake-1 is full. A holds 1 slot there
    Note over A: A crashes and stops renewing
    Note over R: A's list passes its use-by time
    B->>R: here is my list, and I want one more slot on fake-1
    R-->>B: granted. A's list is out of date and is deleted
```

To look at the ledger: `redis-cli HGETALL gateway:slots`. Dead letters are a Redis Stream, an append-only log: `redis-cli XRANGE gateway:dead_letters - +`.

**10. The fake model server can be changed while it runs.** Speed, reply length, failing with an error, dying after N tokens, failing the way vLLM does and going silent can be set from Go or over HTTP. Tests do not need a special build of the server to break it at a chosen moment, and neither do load tests.

The fake also models a GPU's memory, because admission by tokens cannot be tested against a server that never runs out. A request starts only when its prompt fits, in order of arrival, and when running replies outgrow the limit the newest one is preempted and computed again later. Those are the rules of vLLM's scheduler, and the fake counts both. It reports the repeated start of a prompt as cached and reads it in no time. The cache lives in the same memory, so when that is full the conversation used longest ago is forgotten, as vLLM's block pool does. `internal/fakeserver/memory.go` says what is modelled and why. None of it has been checked against a real GPU yet. That is for phase 2.

**11. Metric names are fixed now.** The plan says the "before" numbers cannot be recreated later, so queue wait, time to first token, tokens and outcomes are recorded from the first request, under names that should not change.

**12. The order of the line is written once, in Go.** It is in `internal/admission/order.go`, about a hundred lines, and both kinds of line use it. If it lived in Redis scripts, a Redis outage would quietly fall back to first come, first served. Alan's decision is a priority line with small requests fast-tracked, in the style of the Slurm job scheduler. The details are the plan's proposed defaults and are placeholders (open question 6):

1. *Level.* Requests from interactive sources go before background ones. A background request that has waited long enough (`promote_after_seconds`) is ordered like an interactive one from then on, so background work is never starved.
2. *Turns.* Among sources at the same level, the one that got a slot least recently goes first. A swarm of 20 agents is one source, so it gets one turn and not 20. It is the difference between a queue of people and a queue of households.
3. *Arrival.* Within a source, oldest first, and a small request counts as having arrived a little earlier than it did (`small_head_start_seconds`).

The request this picks is the head of the line. If it has no room yet, nobody behind it is served, so a large request cannot be overtaken forever by small ones. Two things protect a person's quick question from a swarm. Some slots (`interactive_slots`) are never given to background sources. And an interactive request goes around a background request that is stuck at the head.

The split with Redis is: Redis guards the hard limit, that no server is overfilled, and Go decides the order. A gateway picks who is next and where, then asks Redis for exactly that slot.

**13. A try leaves no trace until its first reply text.** A reply opens with an event that names the role and carries no text. The gateway holds such events back, and sends the client nothing, not even the `200`, until the first event that carries something arrives. "Something" is anything in the event besides the role and empty values, so reasoning, tool calls, and kinds of output the gateway has never heard of all count, and none is delayed. Until then the client cannot tell which server is answering, so a server that fails can be swapped for another without the client noticing. It is like a waiter who finds the kitchen has dropped your plate before it left the kitchen: you get a fresh plate a little later and never hear about it. Once part of the plate is on the table, that stops being possible, and carrying a half-sent reply on to another server is phase 3.

The retry rule, all in `handleChat`: a try that fails before any reply text is followed by a short wait, then the request joins the line again with the failed server in `Request.Avoid`. The wait doubles each time and a random part of it is cut off, so that twenty requests that failed together do not return together. After the last try the client gets `502` and the request is recorded as one dead letter.

Giving up on a try ends that try's context, which drops the call to the model server, which makes it stop generating. That is the same wire as a client disconnect (note 5), so a retry never runs beside the try it replaces. The gateway does not wait for proof that the old server stopped.

**14. Silence is a failure, slowness is not.** A server that is switched off refuses the connection at once. A server that hangs says nothing, forever. So during a streamed reply the gateway runs a clock that restarts before each read from the server. If the server sends nothing for `idle_timeout`, the try has failed, in the same way as a cut connection. The clock measures gaps, not the length of the reply, and time spent writing to a slow client is not counted. An unstreamed reply is silent until it is complete, so no clock runs there.

**15. Model servers put themselves on the list, and silence takes them off.** The gateway's config file no longer has to name the model servers. A server tells the gateway "I am here, at this address, with this many slots and this much memory", and repeats it every second. That repeat is the heartbeat. A server that has said nothing for `drop_after` (3 seconds) is taken off the list. It is the way a hotel front desk treats a guest who checks in and must wave at the desk every day: nobody has to report that the guest left.

The server calls the gateway, and not the other way round, because a server knows where the gateway is and the gateway cannot know about a server that was started a minute ago. That is what autoscaling needs later.

This is the interface the next pieces build on:

| What | Where |
| --- | --- |
| The list of servers that are alive now | `registry.Registry.Servers(ctx)`. The waiting line asks it every time it places a request, so a change takes effect at the next request. Sorted by ID |
| The kind used by the gateway | `registry.Live`, made by `registry.NewLive(fixed, dropAfter, log)`. Servers named in the config file are `fixed`: always listed, never dropped |
| A heartbeat | `PUT /servers/{id}` with `Authorization: Bearer <server key>` and the body `{"url": "http://host:port", "slots": 2, "cache_tokens": 200000}`. `204` when taken, `401` for a wrong key, `400` for a bad body or the ID of a fixed server. Sending the same one again is harmless, and a changed address or size replaces the old one |
| The sender | `registry.Announce`, which `cmd/fakeserver` runs with `-register <gateway url>`. It sends nothing until the server is ready, so a server that is still loading its model is not listed |
| Seeing the list | `servers` in `/debug/admission`, and the log lines `model server registered` and `model server dropped: no heartbeat` |

What dropping does, each line a test in `test/e2e/servers_test.go`: no new request is sent there, a reply already running there is left to finish, a request waiting in line is served by a server that registers while it waits, and a server that is heard from again is listed again. The gateway also forgets what it believed was in that server's cache, because a server that comes back is a new process with an empty one.

What it does not do, on purpose, is in the table of gaps below: the list is in one gateway's memory, a heartbeat proves only that the server's process can reach the gateway, and a real vLLM server sends no heartbeats by itself.

**16. A request goes to the server expected to start its reply soonest.** A model server keeps the conversations it has read in its cache. An agent's next turn repeats everything before it, so the server that read the earlier turns only has to read the new part. Any other server reads all of it. For each server the line estimates

    wait for a slot and memory  +  time to read what that server has not cached

and takes the lowest. It is the choice between the short checkout queue and the cashier who already has half your basket scanned. The rule and its reasons are at the top of `internal/admission/route.go`. In short:

- *What a server has cached is the gateway's own bookkeeping.* The gateway fingerprints each prompt, one number per message (`internal/gateway/fingerprint.go`), and writes down what it sent where once the reply starts. It keeps no more per server than that server's memory holds, least recently used first out, which is how vLLM makes room. A wrong entry costs time, never correctness.
- *A conversation is named by its first user message.* Every agent starts with the same long instructions, and every server has read those. They count for the reading time they save, and they never make a server look like the home of an agent it has not served.
- *A request may wait for a busy server* when that is still the quickest way to its first token. It lets the requests behind it go ahead, and the time it has waited counts against the busy server, so it gives up on a slot that does not come.
- *A conversation moves only for a clear gain* (`move_margin`): more than 3 times the extra reading the move costs.
- *When servers are level, a hash of the conversation picks one* (rendezvous hashing). The same conversation gets the same server from any gateway, also after a restart, and a server that joins or leaves moves only the conversations that preferred it.

The plan proposed this rule with a fixed time as the margin. It was measured against the alternatives on the fake servers, and one thing changed: the margin is a multiple of the reading a move costs, not a fixed time.

Measured with `make load` in another shape: 4 servers, 2 slots and 40,000 tokens of memory each, prompts read at 20,000 tokens a second, 20 seconds. The first turn of a conversation can never be cached, so about 81% is the most the first column can reach.

| 20 agents | Prompt tokens found cached | First token, agents | First token, person |
| --- | --- | --- | --- |
| Least loaded server, cache ignored (the rule before this) ¹ | 44% | 406 ms | not recorded |
| Hash of the conversation only ¹ | 53% | 389 ms | not recorded |
| Its own server only when that has room, no waiting ¹ | 57% | 383 ms | not recorded |
| This rule, `move_margin: 0` | 56% | 383 ms | 7 ms |
| This rule, a fixed margin of 2 seconds (the plan's form) ¹ | 80% | 336 ms | 33 to 74 ms |
| This rule, `move_margin: 1` | 73% | 351 ms | 7 ms |
| **This rule, `move_margin: 3`** | **80%** | **337 ms** | **7 ms** |
| This rule, `move_margin: 7` | 80% | 336 ms | 7 ms |

| `move_margin` | 8 agents | 20 agents | 40 agents |
| --- | --- | --- | --- |
| 0 | 75%, 49 ms | 56%, 383 ms | 57%, 909 ms |
| 3 | 80%, 45 ms | 80%, 337 ms | 80%, 819 ms |

¹ Measured with a one-off change to the rule that is not in the code. The other rows can be repeated: `LOAD_SERVERS=4 LOAD_SLOTS=2 LOAD_CACHE_TOKENS=40000 MOVE_MARGIN=3 make load`, and `LOAD_AGENTS` for the load.

What the numbers say:

- Knowing the cache is worth most. It nearly doubles what is found cached, at every load.
- Taking the best server for each request alone (margin 0) is not best for all of them together. A move makes one request faster, and its reading takes server time from the requests in line behind it, its copy on the new server pushes other conversations out of memory, and the copy left behind is wasted. Under load that loses a third of the cache.
- A fixed time as the margin makes a short question wait for a busy server to save a few milliseconds of reading. The person's question repeats, so it has a server of its own, and it waited up to the whole margin for it. A multiple of the reading has no such case: little to read again means little to wait for.
- Between 3 and 7 nothing changes, and 1 is too little. 3 is the smallest value that reached the ceiling.

The same with long replies, where a full server stays full: replies of 3 seconds and prompts read at 2,000 tokens a second, for 60 seconds (`LOAD_REPLY_SPEED=10 LOAD_READ_SPEED=2000 DURATION=60s`).

| `move_margin` | 6 agents | 8 agents | 12 agents |
| --- | --- | --- | --- |
| 0 | 80%, 241 ms | 72%, 774 ms | 58%, 2,694 ms |
| 3 | 80%, 241 ms | 77%, 727 ms | 74%, 2,511 ms |

The worst case of the margin is not in these tables. When a conversation's server stays full and another server is free, the request waits up to (1 + `move_margin`) times the extra reading before it moves: at 3, up to 3.2 seconds to save 0.8. The line's guess of the wait shortens that only when it has seen how long replies take. Open question 11 has the numbers for a long conversation.

Two limits of the measurement. With two servers of four slots the margin made no difference (80% with 0 and with 3), so it matters more the more servers there are. And when the servers' memory cannot hold the agents' conversations at all, which is the default shape of `make load`, about 1% is found cached under every rule: routing cannot save a cache that is too small, and that is a signal for adding servers (phase 4). All of it is on fake servers. The reading speed and the margin are to be measured again on a real GPU (open question 11).

**17. A name has the type of the thing it names.** A server's ID, a source's name, a gateway's ID, a request's ID and a lease's ID are all short strings, and the gateway passes them around side by side: a lease names its server, the ledger maps a gateway to the slots it holds on each server, a retry carries the servers to avoid. As plain strings, any one of them could be handed over where another was meant and the program would still compile. Each is now a type of its own, so the compiler refuses that. It is the difference between five unlabelled keys on one ring and five keys that each fit one lock.

A plain string becomes one of these in one place, where it enters the program: the config file, the address of a heartbeat, the fake server's `-id` flag, or the code that makes up a new ID. `core.ParseServerID` and `core.ParseSourceName` are those doors. Going out again, to a metric label, a header or Redis, is a visible `string(...)`.

Token counts and slot counts are still plain numbers. They are mixed in arithmetic with speeds and times all through the routing rule, and typing them would cost more conversions than it prevents mistakes. Lint also checks that a switch over a type with a fixed set of values, such as a priority or an outcome, names every value, so that a new value cannot be forgotten somewhere.

**18. A request may wait for the first server.** With `admission.wait_for_server_seconds` set, a request that arrives while no server is listed joins the line like any other. It keeps its place in the line's order, and `/debug/admission` counts it as waiting. When the first server registers, the request is checked as it would have been on arrival: one that no server can ever hold is refused, and the rest are served in the line's order. If no server appears in the time set, it is refused with the same `503` as before. A retry that finds no server gets the whole time again, because the server that just died under it is the likeliest reason the list is empty. So a request that is retried can wait nearly twice the setting in all.

This is for scaling to zero. When every server is stopped, the first request is what tells an autoscaler to start one, like a customer who rings the bell at an empty counter. If the bell answered "closed", nobody would come to the counter and nobody would ever be served. The setting is off by default, so a gateway with no autoscaler still refuses at once, and a client is not left waiting for a server that nothing will start.

The same limit holds for a request that was already in line when the last server left the list: it is refused once the list has been empty for the time set. That is the first server of the day registering, taking one request and dying. Without the limit, the requests behind it would wait until their clients gave up, and an agent with nobody watching would be stuck. Each empty spell is counted on its own, so a server that drops off the list for a moment and comes back refuses nobody.

What is not changed: with the setting off, a request already in line when the last server leaves waits as it did before, with no limit of its own. And while a server is listed, no request is refused for waiting, however long.

**23. The gateway reports what an autoscaler decides from.** `/debug/admission` gains two things. `longest_wait_seconds` is how long the request that has been in line longest has waited. `conversations` lists every conversation that sent a request in the last half hour, with the size of its latest prompt and how long ago it was seen. The scaling rule adds up those sizes to see how much memory the agents need (`docs/autoscaling.md`), and it has to count an agent that is quiet for minutes while it runs a tool, which is why the list goes back further than the requests now running.

A conversation is noted when its request joins the line, so one that is waiting counts, and so does one that was refused because no server is listed: with every server stopped, that note is the only sign that someone is asking. A request too large for any server is not noted, because no number of servers would help it.

The autoscaler reads this view over HTTP from each gateway and adds the answers up. The other ways considered: the gateway writing each request to a Redis stream for the autoscaler to read (it would survive an autoscaler restart without a gap, and it makes scaling depend on Redis being up and adds a write to every request), and metrics (they cannot carry one line per conversation). A gateway that has just started has an empty list, so after a restart the autoscaler sees fewer agents than there are until each sends its next request. Servers are only removed after a whole quiet period, which covers the agents that are working. An agent that is in a long tool call across a gateway restart is not counted until it comes back.

## What the skeleton does not do

These are deliberate gaps, each owned by one of the next pieces.

| Gap | Today | Owner |
| --- | --- | --- |
| One fair line across two gateways | Each gateway orders its own waiting requests. It learns that another gateway freed a slot at its next renewal, up to a fifth of the lease later | Phase 3, with the second gateway (open question 1) |
| Two gateways while Redis is down | Each serves from its own counts, so together they can overfill a server | Phase 3 (an open question in the plan) |
| The reply-length guess learns from recent replies | A fixed number from the config. The plan's "about the 90th percentile of recent replies" is not built | Not assigned yet |
| Reading dead letters without `redis-cli` | A Redis Stream and the log | Not assigned yet |
| A limit on an unstreamed reply, and on connecting to a server | No limit on an unstreamed reply. Connecting uses Go's default of 30 seconds | Open question 9 |
| Carrying a half-sent reply on to another server | The stream ends with an error event | Phase 3 failover |
| Exact token counts when the client does not ask for usage | Estimates: bytes divided by 4 for the prompt, one per event for the reply, no cache count | Open question 5 |
| "Small" judged by the part of the prompt that is not cached | The line now knows what is cached where (note 16), and the order of the line still judges "small" by the whole prompt | Open question 6 |
| One list of servers for two gateways | The list is in one gateway's memory, and a server sends heartbeats to one gateway | Phase 3, with the second gateway (open question 10) |
| What two gateways believe about the caches | Each gateway knows only what it sent itself. The hash makes both pick the same server for a new conversation | Phase 3, with the second gateway (open question 11) |
| A real vLLM server on the list | vLLM sends no heartbeats. Something beside it has to: watch its `/health` and send them | Phase 2 |
| A request that arrives while no server is listed | Refused with `503` and `Retry-After`, at once by default, or after `wait_for_server_seconds` when that is set (note 18). A gateway that has just started has an empty list until the first heartbeats, up to a second | Open question 10 |
| The reading speed of a server | One number in the config for all servers | Phase 2 benchmarks (open question 11) |
| Idempotency keys | No key is read. The gateway's own retries never run twice (note 13) | Open question 4 |
| A server that just failed is avoided by other requests | Only the request it failed avoids it. Other requests still try it and pay one failed try, until it has been silent for `drop_after` and leaves the list. A server that keeps sending heartbeats and fails every request stays listed | Phase 3 failover (health checks and circuit breakers) |
| A model server whose machine vanishes without closing its connections | Cannot be staged on one laptop. `kill -9` still lets the kernel close them | Phase 2 |
| Prometheus and Grafana containers, dashboards | `/metrics` only | Not assigned yet |

## Who owns what

Three pieces are built next, in parallel. Each has its own folders, so they should rarely touch the same file.

| Piece | Owns | Plugs in at |
| --- | --- | --- |
| Redis waiting line and slots | `internal/admission/line.go` and `order.go`, and `internal/admission/redisstore` | Implements `admission.Admitter`, `admission.Ledger` and `admission.DeadLetters`, passes `admissiontest`, and is chosen in `cmd/gateway/main.go` when the config has a Redis address |
| Gateway streaming, cancels and retries | `internal/gateway` | The marked retry point in `handleChat`, using `Request.Attempt` and `Request.Avoid` |
| Fake servers and failure tests | `internal/fakeserver`, `test/`, `scripts/` | `fakeserver.Behavior` and the `/fake/` endpoints |
| The list of servers and routing (phase 3) | `internal/registry`, `internal/admission/route.go`, `internal/gateway/fingerprint.go` | `registry.Registry` for who is alive, `Request.Prefixes` and `Request.Conversation` for what a prompt is, `place` in `route.go` for where it goes |
| Autoscaling (phase 4) | `internal/autoscale`, `cmd/scalesim` | `autoscale.Decide` and `autoscale.Reconcile` for the decision, `sim.Run` to try a rule on simulated load. `docs/autoscaling.md` has the design and the measurements |

Shared contracts. A change to any of these changes what the other pieces rely on, so it goes in its own small pull request first:

- `internal/core` (Source, Priority, Server, and the types of their names: `ServerID`, `SourceName`)
- `internal/admission/admission.go` (the interface, and `RequestID`, `LeaseID`, `GatewayID`) and `admissiontest` (what it promises)
- `internal/openai` (the wire format, which is also the contract between the gateway and any model server)
- `internal/metrics` (metric names)

Files more than one piece will need to edit: `cmd/gateway/main.go`, `internal/config`, and `admissiontest/suite.go` when new promises such as priorities are added. Keep edits there small.
