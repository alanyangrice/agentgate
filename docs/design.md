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
    Note over G,L: if the server failed, wait a moment and Admit again, avoiding that server. A reply the client already has part of is carried on from that part (note 19)
```

All of it is in `handleChat` and `attempt` in `internal/gateway/gateway.go`, read top to bottom. `handleChat` is the loop over tries, and `attempt` is one try on one server. `stream` in `failover.go` copies a streamed reply to the client and keeps note of what the client holds.

## The design choices

**1. The waiting line is one small interface.** The request handler asks one question: may this request run, and on which server? It calls `Admit`, waits, and gets a `Lease`. When the reply ends for any reason, it calls `Release`.

It works like the host at a restaurant. You give your party size, you wait, you are taken to one specific table, and you hand the table back when you leave. You never see how the host decides who is next. That is the point: priorities, fair turns between sources, aging and Redis all live behind `Admit`, and the handler does not change when they arrive.

**2. Choosing a server and reserving it are one step.** `Admit` returns a lease on a named server. If choosing and reserving were two calls, twenty agents arriving together could all see the same idle server and pile onto it. The routing rule (note 16) relies on it: the server it picks is taken before the next request is looked at.

**3. Admission counts tokens, not only requests.** A server has a number of slots and a number of tokens it can hold. Each request reserves its prompt plus a guessed reply length, and a share of each server stays unreserved. `Grow` raises a reservation when a reply runs past the guess. The guess is bookkeeping only. It is never sent to the model server as a limit, because that would cut replies short. These numbers are the plan's proposed defaults and live in the config file.

**4. A slot is freed in one place, and freeing twice is harmless.** Every way a try can end, finished, canceled, failed or refused, comes back to the single release in `attempt`. A request that is retried holds one slot at a time: the failed try's slot is given back before the request waits and joins the line again. The release is deferred, so a bug that makes the gateway's own code panic mid-request still gives the slot back. `Release` takes no context on purpose: a slot must be freed even when the request's own context is already dead.

**5. One wire carries a cancel everywhere.** The request's context ties the steps together. When the client disconnects, a waiting request leaves the line, the call to the model server is dropped, the model server sees its caller go away and stops generating, and the slot is released. This is decision 1 in the plan (stop at once and free the slot). The slot is released when the gateway drops its call, which is a moment before the model server has noticed. Hanging up has no reply, so the gateway cannot wait for one. A request that takes the slot in that moment arrives while the old reply is still being stopped, and for that moment the server works on more requests than it has slots. So a slot count is what the gateway has asked for, not what the server is doing: when many clients leave together, a fake server with two slots was seen working on three or four requests. vLLM takes this in its stride, because it puts the requests it is given into one batch and has no hard slot limit. The fake model server reports the most it ever worked on at once as `peak_in_flight` in `/fake/stats`. While no client leaves, that number never passes the slots, and a test and `make load` hold the gateway to it.

**6. Bodies pass through as the bytes received.** The gateway reads a few fields, such as the model name and the reply cap, and forwards the original bytes. Fields it has never heard of survive. A gateway that decoded and re-encoded requests would silently drop whatever a new client or a new vLLM version added.

**7. A failure the gateway cannot hide travels inside the stream.** Once the client has been sent `200`, the status cannot be changed. So when a reply that has started cannot be finished, the client gets an error event, and the stream ends without its closing `[DONE]`. A client can tell a cut-off reply from a complete one. That is now the last resort: a server failing mid-reply is first answered by carrying the reply on elsewhere (note 19). Before anything is sent, a failure is retried (note 13), and if every try fails it is an ordinary `502`.

A server can fail mid-reply in three ways, and the gateway treats them alike: the connection is cut, the server goes silent, or the server reports its own failure as an error event. vLLM does the last one and then still sends `[DONE]`, so the gateway reads every event for an `error` field and never passes that `[DONE]` on. The error's `code` is an HTTP status. In the 400s the server is refusing the request itself, so the event is passed on unchanged and nothing is retried, the same as a `4xx` answer.

Not yet checked: that OpenCode retries by itself when it sees the gateway's error event (`type: upstream_error`, `code: 502`). The plan relies on that, and it needs a test against real OpenCode in phase 2.

**8. Every waiting line must pass the same tests.** `internal/admission/admissiontest` is a test suite written against the interface only. It is run three times: on the line with no ledger, on the line with Redis, and on a line whose ledger can never be reached. So "works the same with Redis, without it, and while it is down" is checked by a machine and not by reading code. The suite includes the order of the line, and a random-load test that hammers the line from 16 goroutines and checks that no server is ever over its limits. Each line is built over a list of servers that the suite can change while requests wait, because that is what an autoscaler does to it. So the suite also holds every line to this: a request whose last server, or whose only server large enough, leaves the list holds nobody back, is served if the server returns, and is refused once it has been without a server for the whole wait, counted afresh each time the server leaves.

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

**13. A try leaves no trace until its first reply text.** A reply opens with an event that names the role and carries no text. The gateway holds such events back, and sends the client nothing, not even the `200`, until the first event that carries something arrives. "Something" is anything in the event besides the role and empty values, so reasoning, tool calls, and kinds of output the gateway has never heard of all count, and none is delayed. Until then the client cannot tell which server is answering, so a server that fails can be swapped for another without the client noticing. It is like a waiter who finds the kitchen has dropped your plate before it left the kitchen: you get a fresh plate a little later and never hear about it. Once part of the plate is on the table, a fresh plate will not do, and the kitchen has to finish the one you have (note 19).

The retry rule, all in `handleChat`: a try that fails before any reply text is followed by a short wait, then the request joins the line again with the failed server in `Request.Avoid`. The wait doubles each time and a random part of it is cut off, so that twenty requests that failed together do not return together. After the last try the client gets `502` and the request is recorded as one dead letter.

Giving up on a try ends that try's context, which drops the call to the model server, which makes it stop generating. That is the same wire as a client disconnect (note 5), so a retry never runs beside the try it replaces. The gateway does not wait for proof that the old server stopped.

**14. Silence is a failure, slowness is not.** A server that is switched off refuses the connection at once. A server that hangs says nothing, forever. So during a streamed reply the gateway runs a clock that restarts before each read from the server. If the server sends nothing for the limit, the try has failed, in the same way as a cut connection. The clock measures gaps, not the length of the reply, and time spent writing to a slow client is not counted. An unstreamed reply is silent until it is complete, so no clock runs there.

There are two limits, because silence means two different things. Before a reply begins, the server is reading the prompt, and a long conversation that is not in its cache takes a long time to read: `idle_timeout`, 2 minutes. Once the server has sent the first piece of a reply, the pieces follow each other in a fraction of a second, so a long gap is a hang: `stall_timeout`, 30 seconds. The second one matters more since note 19, because noticing the hang is now followed by finishing the reply elsewhere, and the client waits for exactly that long. Both numbers are placeholders (open question 9). A server whose heartbeats have stopped as well is not waited for that long: see note 31.

**15. Model servers put themselves on the list, and silence takes them off.** The gateway's config file no longer has to name the model servers. A server tells the gateway "I am here, at this address, with this many slots and this much memory", and repeats it every second. That repeat is the heartbeat. A server that has said nothing for `drop_after` (3 seconds) is taken off the list. It is the way a hotel front desk treats a guest who checks in and must wave at the desk every day: nobody has to report that the guest left.

The server calls the gateway, and not the other way round, because a server knows where the gateway is and the gateway cannot know about a server that was started a minute ago. That is what autoscaling needs later.

This is the interface the next pieces build on:

| What | Where |
| --- | --- |
| The list of servers that are alive now | `registry.Registry.Servers(ctx)`. The waiting line asks it every time it places a request, so a change takes effect at the next request. Sorted by ID |
| The kind used by the gateway | `registry.Live`, made by `registry.NewLive(fixed, limits, log)`. Servers named in the config file are `fixed`: always listed, never dropped |
| A heartbeat | `PUT /servers/{id}` with `Authorization: Bearer <server key>` and the body `{"url": "http://host:port", "slots": 2, "cache_tokens": 200000, "state": "serving"}`. `state` is `starting`, `serving` or `draining`, and left out it means `serving` (note 22). The body may also carry `"cloud": "azure"` and `"delay_ms": 31.5` (below). `204` when taken, `401` for a wrong key, `400` for a bad body, an unknown state, a cloud name that is not lower-case letters, digits and dashes, a delay below zero, or the ID of a fixed server. Sending the same one again is harmless, and a changed address, size or state replaces the old one |
| The sender | `registry.Announce`, which `cmd/fakeserver` runs with `-register <gateway url>`. It sends heartbeats from the moment the process is up, and each says what state the server is in |
| Seeing the list | `GET /debug/servers` for every server the gateway knows of and its state (note 22). `servers` in `/debug/admission` for the ones that are given requests. The log lines `model server registered`, `model server changed state`, `model server set aside` and `model server dropped: no heartbeat` |

*Where a server is.* A server may say which cloud it runs in, such as `aws` or `azure`, and how many milliseconds a message takes to reach this gateway and come back. Both are in `GET /debug/servers`, and both are in the `core.Server` that the waiting line is handed, as `Cloud` and `Delay`. Routing counts the delay (note 16). The cloud is there for the autoscaler, to know what each server costs.

The server measures the delay, with the heartbeats it sends anyway: it times each one and reports the shortest of the last eight. The gateway cannot time the path itself, because it is the server that calls. The shortest, because the network's delay is the part no heartbeat can go under, and one slow heartbeat only shows that a machine was busy for a moment. It is the same idea as timing a commute by the quickest of the last few trips: traffic adds to it, and nothing takes away from it. If the path gets longer for good, the report follows within eight heartbeats. A path that gets shorter shows with the next one. A server that says neither is listed as before, with no cloud and a delay of zero, and so is a server named in the config file.

Three limits of that number. The heartbeats share one connection that stays open. If something between the two closes it each time, every heartbeat opens a new one, which is one more trip there and back, and the report is about twice the path. A heartbeat must be answered before the next is due, so the time between heartbeats (`-heartbeat`) has to be longer than the round trip, and longer than two round trips for the first. And a report below zero or above a minute is refused with `400`, because routing weighs the number against reading time and a wrong one must not get in.

What dropping does, each line a test in `test/e2e/servers_test.go`: no new request is sent there, a reply already running there is left to finish, a request waiting in line is served by a server that registers while it waits, and a server that is heard from again is listed again. The gateway also forgets what it believed was in that server's cache, because a server that comes back is a new process with an empty one.

What it does not do, on purpose, is in the table of gaps below: the list is in one gateway's memory, and a real vLLM server sends no heartbeats by itself. A heartbeat proves only that the server's process can reach the gateway. A server that sends them and fails its requests is caught by what the gateway sees of those requests (note 21).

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

*Distance.* A server in another cloud is further away, and its heartbeats say by how much (note 15). The plan was to add that delay to the server's estimate. Measured, that is worse than leaving the delay out, and the rule built is narrower: **the delay is added only for a request that takes less time to read on that server than the delay itself**. A person's short question is such a request. An agent's first turn with a long task is not.

The reason is memory. Every new conversation is level between servers until the delay is added, and then each one picks a nearer server. Those servers do not have room for all of them, so they push one another out, and each next turn reads its conversation again. It is a short walk to the nearest car park, and it helps nobody once that car park is full. A request that reads faster than the delay cannot do that harm: what it pushes out is no bigger than itself, so reading that again costs less than the delay it saved.

Measured on four fake servers, two beside the gateway and two behind `cmd/link`, which holds everything that passes for a set time in each direction. 20 agents pause a second between turns, so slots are free and memory is what fills: 8 slots and 12,000 tokens a server, for 60 seconds (`LOAD_SERVERS=4 LOAD_FAR=2 LOAD_SLOTS=8 LOAD_CACHE_TOKENS=12000 THINK=1 DURATION=60s MOVE_MARGIN=3 make load`, with `LOAD_DELAY_MS` as in the first column). Each cell is the share of prompt tokens found cached, the agents' time to first token, and the time to first token of one person's short question that repeats. With all four servers beside the gateway it is 80%, 21 ms and 7 ms.

| Link, each way | Delay left out | Added for every request | Added when reading takes less (built) |
| --- | --- | --- | --- |
| 15 ms | 78%, 38 ms, 31 ms | 24%, 64 ms, 7 ms | 78%, 38 ms, 7 ms |
| 30 ms | 79%, 52 ms, 50 ms | 23%, 66 ms, 7 ms | 68%, 46 ms, 7 ms |
| 50 ms | 75%, 79 ms, 85 ms | 24%, 68 ms, 7 ms | 27%, 69 ms, 7 ms |
| 15 ms, three near and one far | 78%, 32 ms, 12 ms | 70%, 29 ms, 7 ms | 78%, 32 ms, 7 ms |
| 15 ms, every slot busy | 79%, 378 ms, 36 ms | 78%, 378 ms, 25 ms | 79%, 379 ms, 22 ms |

What the numbers say:

- Adding the delay for every request gives the person's question the near server, and costs the agents two thirds of their cache at every delay. At 15 ms their replies start in 64 ms and not 38.
- The rule built gives the person's question the same 7 ms and costs the agents nothing at 15 ms. At 30 ms it is the best of the three for the agents too.
- At 50 ms each way the rule built behaves as "every request" does. These fake servers read a whole first turn in 60 ms, which is less than that link's round trip, so nearly every request counts as short. The cached share falls to 27%, and replies still start sooner than with the delay left out, 69 ms against 79, because here reading again really is cheaper than crossing the link. A real GPU reads a long conversation in seconds and two clouds are tens of milliseconds apart, so there the rule moves short questions and nothing else.
- When every slot is busy the wait for a slot hides the delay, and the three are level. The person's number in that row is over about eleven replies and moves from run to run.
- With three servers near and one far, adding the delay for every request starts the agents' replies 3 ms sooner. That is the size of the difference between two runs of one setting (38 and 40 ms), and it shows what the rule built leaves unused: nearer memory that has room. Open question 11 has it.

The first two columns were made with a switch that existed only for the measurement. Two details of the rule: servers within 5 ms of the nearest count as equally near, because two servers in one building report delays that differ by a fraction of a millisecond from one heartbeat to the next and that noise must not undo the spread; and with no `prompt_tokens_per_second` set there is no reading time to weigh the delay against, so it is left out. Five promises in `admissiontest` hold every waiting line to the rule, `test/e2e/cloud_test.go` shows it on the real gateway, and `make verify` puts a third server behind a 20 ms link and checks that twelve short questions are all answered beside the gateway.

Two limits of the measurement. With two servers of four slots the margin made no difference (80% with 0 and with 3), so it matters more the more servers there are. And when the servers' memory cannot hold the agents' conversations at all, which is the default shape of `make load`, about 1% is found cached under every rule: routing cannot save a cache that is too small, and that is a signal for adding servers (phase 4). All of it is on fake servers. The reading speed and the margin are to be measured again on a real GPU (open question 11).

**17. A name has the type of the thing it names.** A server's ID, a source's name, a gateway's ID, a request's ID and a lease's ID are all short strings, and the gateway passes them around side by side: a lease names its server, the ledger maps a gateway to the slots it holds on each server, a retry carries the servers to avoid. As plain strings, any one of them could be handed over where another was meant and the program would still compile. Each is now a type of its own, so the compiler refuses that. It is the difference between five unlabelled keys on one ring and five keys that each fit one lock.

A plain string becomes one of these in one place, where it enters the program: the config file, the address of a heartbeat, the fake server's `-id` flag, or the code that makes up a new ID. `core.ParseServerID` and `core.ParseSourceName` are those doors. Going out again, to a metric label, a header or Redis, is a visible `string(...)`.

Token counts and slot counts are still plain numbers. They are mixed in arithmetic with speeds and times all through the routing rule, and typing them would cost more conversions than it prevents mistakes. Lint also checks that a switch over a type with a fixed set of values, such as a priority or an outcome, names every value, so that a new value cannot be forgotten somewhere.

**18. A request may wait for the first server.** With `admission.wait_for_server_seconds` set, a request that arrives while no server is listed joins the line like any other. It keeps its place in the line's order, and `/debug/admission` counts it as waiting. When the first server registers, the request is checked as it would have been on arrival: one that no server can ever hold is refused, and the rest are served in the line's order. If no server appears in the time set, it is refused with the same `503` as before. A retry that finds no server gets the whole time again, because the server that just died under it is the likeliest reason the list is empty. So a request that is retried can wait nearly twice the setting in all.

This is for scaling to zero. When every server is stopped, the first request is what tells an autoscaler to start one, like a customer who rings the bell at an empty counter. If the bell answered "closed", nobody would come to the counter and nobody would ever be served. The setting is off by default, so a gateway with no autoscaler still refuses at once, and a client is not left waiting for a server that nothing will start.

The same limit holds for a request that was already in line when the last server left the list: it is refused once the list has been empty for the time set. That is the first server of the day registering, taking one request and dying. Without the limit, the requests behind it would wait until their clients gave up, and an agent with nobody watching would be stuck. Each empty spell is counted on its own, so a server that drops off the list for a moment and comes back refuses nobody.

The list does not have to be empty for a request to have no server. With servers of different sizes, a large request can be in line for the one server large enough to hold it when that server leaves, while smaller servers stay listed. Nothing that happens on those would ever make room for it. The same rule covers it: it is refused with the `503` once it has gone the time set without a server that could hold it, and the time starts over if that server comes back. Meanwhile it holds nobody back. The requests behind it are served as if it were not there, where before the fix they waited behind it with a free server standing by. A request of that size that arrives while the server is away is refused as too large at once, as it always was: only a request that was accepted while a server could hold it is given time for that server to return. A server that is draining, or that the gateway has set aside for failing, is not listed either, so with the wait set a request that only it can hold is refused after the wait though the server is only resting.

What is not changed: with the setting off, a request already in line when its last server leaves waits as it did before, with no limit of its own. And while a server that could hold it is listed, no request is refused for waiting, however long.

**19. A server that dies in mid-reply is not the client's problem.** A client such as OpenCode takes a cut-off reply as final, and an agent working alone then stops until a person types "continue". So the gateway finishes the reply on another server, and the client holds one whole reply that arrived a little late. All of it is in `internal/gateway/failover.go`.

What the next try is asked depends on what the client already holds:

| The client holds | The next try | What the client sees |
| --- | --- | --- |
| Nothing | The same request again (note 13) | One clean reply |
| Only the model's thinking | The same request again. The model thinks again from the start | The thinking starts over, then one answer |
| Reply text | The request with that text attached as the start of the answer, and the server is asked to write on from it | One reply, each token once |
| Text, and the server died inside a tool call | The same as for text: the client was sent nothing of the call (note 20) | The text, then the call, whole |
| The reply's finish event, and only the closing `[DONE]` is missing | None. The reply is whole, and the gateway sends `[DONE]` itself | One clean reply |
| Output the gateway cannot hand over: a kind it does not know, or a second alternative reply | None | An error event and no `[DONE]` (note 7) |

Writing on is a feature of vLLM, checked in its source on 28 Dec 2026. The request's messages end with the partial answer as an assistant message, `continue_final_message` is true, and `add_generation_prompt` must be sent as false, or vLLM refuses the request. The server then sends only what comes after the part it was given. It is like a relay race: the second runner is handed the baton where the first one fell, and does not go back to the start. The request is the client's own bytes with those three things added, so fields the gateway does not know still reach the server, and the earlier messages are the same bytes, which is how a server finds the conversation in its cache.

Three more things keep the join invisible. Events of a later try carry the first try's reply ID. The token counts at the end are for the whole reply: the last server counts what it was handed as prompt, and the gateway takes that off the prompt count and adds everything the client was sent to the reply's count. And the client's own cap on the reply (`max_tokens`) is lowered by what is handed over, so the parts together stay within it.

What the client was sent and what the next server is handed are counted apart. They are the same for text. They differ once a try has died thinking: its thoughts went to the client and are handed to nobody. Those thoughts count as reply tokens, because they were generated and sent, and they do not count against the cap, so that the client still gets the reply one healthy server would have written.

A half-finished thought cannot be handed over the way text can. vLLM takes the reasoning of an earlier message as a finished thought, so a model given half of one would answer from half a thought. Thinking again costs time and shows the client its thinking twice, and it keeps the answer sound. Once text has begun, the thinking is over, and it is handed over with the text.

Each try counts toward `max_attempts`, the same as before. If the tries run out, or the next server refuses to write on, the client gets the error event. A refusal is not held against that server, and no third server is tried: every server like it would refuse too. `gateway_reply_resumes_total` counts each time a next try starts with part of the reply already sent.

The plan proposed all of this, and it was built as proposed, with one thing the plan left open decided here: what to do while the model is only thinking. Open question 15 has the alternatives.

Proven on the fake model servers only, which now write on from a partial reply, and refuse the request where vLLM would. Three things can only be checked on a real model, in phase 2: that the model's chat template writes on cleanly, that it does so after thinking, and that it goes on to a tool call from text. They are in open question 15.

**20. A tool call reaches the client whole or not at all.** A model streams a tool call in pieces: first its name, then its arguments a few characters at a time. The arguments are JSON only when the last piece is there. An agent that held half a call when the server died could not use it, and no server can be asked to finish half a call. So from the first piece of a call, the gateway holds the events back and sends them together when the reply's finish event arrives. If the server dies in between, the client has seen none of the call, and the next server writes it again.

The cost is that a client no longer sees a call being typed. It gets it in one burst, later by the time the model took to write it. An agent does nothing with a call until it is complete, so nothing is lost. Text before the call is not held. A long call is silence to the client while it is written: a call that takes a minute shows nothing for a minute. OpenCode waits 15 minutes between events before it gives up, so that is within its patience.

The same holds on every try. A server that carries a reply on and dies inside the call has shown the client none of it either.

**21. A server that keeps failing is set aside.** The list drops a server that goes quiet (note 15). It did nothing about a server that sends heartbeats and fails every request, or about a server named in the config file, which is never dropped: every request sent there paid for a failed try, for as long as it stayed broken. Now the gateway counts what it sees. After three failed tries in a row on a server (`set_aside_after`), the server is given no requests for 5 seconds (`set_aside_for`). Then one request is allowed to try it: the server is offered with a single slot. If that works, it is back in full. If not, it is set aside for twice as long, up to 40 seconds.

This is a circuit breaker, named after the switch in a house that cuts the power when a wire shorts, so that one fault does not burn through everything plugged in. The code is `internal/registry/health.go`, and the gateway reports each try in `tried` in `internal/gateway/gateway.go`.

- *A try that works clears the count*, so only failures in a row add up. A client that hangs up says nothing about the server and is not counted. A server that refuses a request as invalid is working.
- *Three, because one bad request must not take a server out.* A request that fails wherever it is sent says something about the request. Its three tries over two servers put at most two on the same one. With a limit of one or two, a single such request set a healthy server aside (measured, in open question 16).
- *A server on trial that begins a reply gets its other slots back at once*, because a reply can run for minutes. It stays on probation until a reply has ended well: a server can begin every reply and finish none, and then one more failure sets it aside again.
- *A try that began before the server was set aside is old evidence, and is not counted.* A reply can run for minutes. One that began while the server was well can end well long after the server broke, and that must not put the server back in use. One that fails late is the fault that was already counted, and must not double the time aside. So the gateway reports when each try began, and the list ignores a result, or a first token, from a try older than the last time it set the server aside (found by the locking audit).
- *If every server is set aside, all are offered.* Leaving them all out would refuse every request for certain, and trying one may work.
- *The gateway learns of a failure before the slot is free*, so the request that takes the slot next is not sent to a server that has just been found failing.

Measured with `make load` and one of two servers answering 500 to everything: without this, 432 tries failed in 20 seconds and a person's reply took 196 ms to start. With it, 9 tries failed and it took 25 ms (`LOAD_BROKEN=1 make load`, and `SET_ASIDE_AFTER` to compare limits).

**22. A server says what state it is in, and only a serving one gets requests.** A heartbeat used to mean "send me requests". Now it means "I am running", and carries a state:

| State | Who says so | Given new requests | Shown in `GET /debug/servers` |
| --- | --- | --- | --- |
| `starting` | The server, while it loads its model | No | Yes, so that capacity on its way can be counted |
| `serving` | The server | Yes | Yes |
| `draining` | The server, after it was told to wind down | No. Replies it is writing are left to finish | Yes, with how many are still running |
| `set_aside` | The gateway, about a serving server whose requests keep failing (note 21) | No | Yes |

Draining is how a server is taken out of service without a client noticing, which is what scaling down needs. Whoever wants a server gone tells that server: for the fake, `PUT /fake/drain` with `{"draining": true}`, and `false` calls it off. The server's next heartbeat says `draining`, and the gateway stops sending it requests. A conversation that lived there moves at its next turn, by the ordinary routing rule. The server is empty when `GET /debug/servers` shows it draining with `running` at 0, and its own count of running requests agrees. Then it can be stopped.

One reading of "draining, 0 running" is not proof. A request that was given this server a moment before the drain is counted in `running` only once its try starts, and between the two the waiting line may spend up to a second on the shared ledger in Redis. Whoever stops the server should see it empty for a few seconds, or on two readings a few seconds apart, and should ask every gateway. Stopping too early is safe, because the reply that is cut is carried on by another server (note 19), and it is wasted work.

`GET /debug/servers` needs a gateway key and answers `{"servers": [{"id", "url", "slots", "cache_tokens", "cloud", "delay_ms", "state", "running"}]}`. `cloud` is left out for a server that named none (note 15). `running` is the tries this gateway has in flight on that server. The state names are fixed: the autoscaler reads them.

The state travels in the heartbeat, and not in a call to the gateway, because the heartbeat already reaches every gateway there is, and it repeats: a gateway that restarts learns the state within a second, and nothing has to be told twice. Open question 17 has the alternative.

**23. The gateway reports what an autoscaler decides from.** `/debug/admission` gains two things. `longest_wait_seconds` is how long the request that has been in line longest has waited. `conversations` lists every conversation that sent a request in the last half hour, with the size of its latest prompt and how long ago it was seen. The scaling rule adds up those sizes to see how much memory the agents need (`docs/autoscaling.md`), and it has to count an agent that is quiet for minutes while it runs a tool, which is why the list goes back further than the requests now running.

A conversation is noted when its request joins the line, so one that is waiting counts, and so does one that was refused because no server is listed: with every server stopped, that note is the only sign that someone is asking. A request too large for any server is not noted, because no number of servers would help it.

The autoscaler reads this view over HTTP from each gateway and adds the answers up. The other ways considered: the gateway writing each request to a Redis stream for the autoscaler to read (it would survive an autoscaler restart without a gap, and it makes scaling depend on Redis being up and adds a write to every request), and metrics (they cannot carry one line per conversation). A gateway that has just started has an empty list, so after a restart the autoscaler sees fewer agents than there are until each sends its next request. Servers are only removed after a whole quiet period, which covers the agents that are working. An agent that is in a long tool call across a gateway restart is not counted until it comes back.

**24. With two gateways, one takes the requests and the other stands by.** The goal is that no single machine can stop the agents: kill either gateway and they keep working. The obvious way is to send half the requests to each. That is right for a program that keeps nothing in memory between requests. A gateway is not one. It is a scheduler, and what it knows is in its memory: the waiting line (each waiting request is a connection held open to that gateway), whose turn it is, and what it believes each model server has cached. Split the requests over two gateways and there are two lines, each fair only inside itself, and two half-accounts of the caches.

So one gateway is in use and the other is ready. It is how schedulers are usually run: Slurm has a primary and a backup controller, and Kubernetes runs several copies of its scheduler and lets one of them act. Both gateways run all the time, both hear every model server's heartbeat, both are attached to Redis, and the standby takes over without loading anything.

Measured on the fake servers (4 servers of 2 slots and 40,000 tokens, 20 agents, 20 seconds, Redis attached):

| Gateways | Prompt tokens found cached | First token, agents | Replies |
| --- | --- | --- | --- |
| One | 79% | 346 ms | 840 |
| **Two, one in use** (`LOAD_GATEWAYS=2 make load`) | 79% | 340 to 347 ms | 840 |
| Two, both in use (`LOAD_GATEWAYS=2 LOAD_SPREAD=both make load`) | 64% | 375 ms | 816 to 828 |

*What stands in front.* A client such as OpenCode takes one address, so something has to stand at that address and pass requests on. If that something is a third machine, it is the new single point of failure, and making it safe takes a second copy and an address that can move between the two. The front door (`cmd/frontdoor`, `internal/frontdoor`) avoids that by running on the client's own machine. If it dies, one client is affected, and that client's machine was the thing that failed. It is the difference between one switchboard that everybody calls and each caller keeping both numbers, with a rule for which to try first.

The rule is short. The gateways are listed in order, and every request goes to the first one that is healthy.

| What happens | What the front door does |
| --- | --- |
| A gateway fails a health check (`GET /healthz` every second) twice in a row, or a request to it fails once | It is taken out of use. New requests go to the next gateway, and so do the requests it has not begun to answer. Replies that have begun are left to finish |
| A gateway gives no answer at all to fifteen checks in a row (`-give-up`) | The replies running through it are ended as well. A gateway that refuses a check has stopped or is stopping, and its replies end or finish by themselves. One that says nothing is frozen or cut off, and its replies would wait for ever. Fifteen and not two, because a gateway that pauses for a moment goes on with its replies when it wakes (below) |
| A gateway that was out of use passes three checks in a row | It is used again. Three, so that one that has just started has heard from the model servers, and one that dies again within three seconds of starting is never used. A gateway that crashes less often than that is used again each time (open question 18) |
| No gateway is healthy | The request is tried on each anyway, in order. Only when none answers does the client get `502` |

*What a client sees when the gateway in use dies.* It depends on how far its request had come, and note 13 is what makes the first row possible: a gateway sends nothing, not even the status, until the first text of a reply exists.

| The request was | The client sees |
| --- | --- |
| Waiting in line, or being read by a model server | Nothing. The front door sends the same request to the other gateway, and the reply arrives a little later |
| Part of the way through a streamed reply | The reply ends with the error event of note 7 (`type: upstream_error`, `code: 502`) and no `[DONE]`. Only whole events are passed on, so the client never gets half of one. The client has to send the request again. The front door does not carry the reply on through the other gateway the way a gateway does when a model server dies (note 19): open question 18 says why not yet |
| Part of the way through an unstreamed reply | The connection is cut, so the half-received body cannot be taken for a whole one |
| Not sent yet | Answered by the other gateway |

A gateway's own answers, such as `401`, `429` or `503`, are passed on as they are. They are answers, not failures of the gateway. A client that hangs up is not a failure of the gateway either, and does not take it out of use: agents cancel requests all the time, and every other request of that machine waiting in the gateway's line would lose its place.

A reply that has its `[DONE]` is whole. If the gateway dies in the moment after, the front door adds nothing, so the error event never follows a `[DONE]`.

*A pause is not a death.* A gateway can say nothing for a moment and be fine: its machine was busy, a virtual machine was paused, the network changed. After two checks without an answer the front door sends new requests, and the requests still waiting, to the other gateway. That is safe to do early, because nothing of them has been seen. Ending a reply that has begun is different: the client loses text it was about to get whole. So running replies are ended only after fifteen checks without an answer, fifteen seconds. The first version ended them after two, and the review measured what that cost: after a pause of three and a half checks, 4 of 4 replies through the front door were cut, and the same 4 sent straight to the gateway arrived whole. The front door made its clients worse off than no front door. Now a gateway frozen for four checks under load costs no client an error (`go test ./test/failure -run TestGatewayPausesForAMomentUnderLoad -v`).

Fifteen seconds is the default lease, and that is the reason for the number. With Redis, a frozen gateway's slots stay booked for one lease, so a reply ended sooner and asked for again would only wait in the other gateway's line for the rest of it. Without Redis the other gateway would start it at once, on servers that are still writing the frozen gateway's replies. Reasoned, not measured, and the gateway itself gives a silent model server thirty seconds (`stall_timeout`).

*A planned restart costs no client an error.* A gateway that is told to stop (`SIGTERM`) answers its health check with `503` and finishes what it has (note 28). The front door sees the refused checks, sends new requests to the other gateway, and moves the requests that were still waiting in the stopping gateway's line, which have been sent nothing. So the gateways can be upgraded one at a time while agents run. Without the front door the waiting requests stay where they are, and the stopping gateway serves them before it leaves.

*When the first gateway comes back* it is used again after three good checks, about three seconds. Replies running through the second gateway finish there, and new requests go to the first. The front door goes back, and does not stay where it is, because every client has its own front door and they do not talk to each other. A fixed order is what makes them all pick the same gateway. If each stayed with whichever gateway it last used, a laptop and a swarm that saw the failure at different moments would end up on different gateways for good, which is the case this note sets out to avoid.

The cost of going back is that the gateway that returns has forgotten what the model servers have cached. It was measured as the cost of a takeover, which is the same thing in the other direction: with the gateway in use killed 14 seconds into a load, the second gateway found 79% of prompt tokens cached afterwards, against 78% at the first before. The hash that breaks ties (note 16) sends a conversation the gateway does not know to the server it was most likely on. The conversations in this load last six turns, so few of them cross the takeover, and a real agent's much longer conversation is not measured here.

*The list of servers.* Each model server sends its heartbeat to every gateway (`fakeserver -register a,b`). The list did not move into Redis, because then a Redis outage would take the list with it, and today a Redis outage changes nothing a client can see.

To look: `make run` starts two gateways and the front door, on ports 8080, 8081 and 8082. `curl localhost:8082/frontdoor/status` says which gateway is in use and which are up, every reply carries the header `X-Gateway`, and the front door logs each time a gateway goes out of use or comes back.

**25. Two gateways share the count of slots, and nothing else.** The count is the ledger in Redis (note 9). The standby holds no slots, so the ledger only has work to do in the moments when both gateways hold some: during a takeover, when the first gateway comes back while replies still run through the second, when two front doors disagree for a moment about which gateway is up, and when somebody addresses the second gateway directly.

In those moments each gateway orders its own line, and between the two it is whoever asks Redis first. A line that both gateways read from Redis was not built (open question 1). It would cost a Redis round trip to decide each turn, it would make the order of the line depend on Redis being up, which note 12 avoids, and it would not help the larger loss in the table above, which is the cache.

One thing was changed for those moments. A gateway with a request waiting for a slot that another gateway holds used to learn that the slot was free at its next renewal, up to 3 seconds later. Now it asks the ledger every 100 ms for as long as that is the case. With both gateways in use that took the agents' first token from 469 to 493 ms down to 375 ms, and replies from 654 to 720 up to about 820.

*A takeover waits for the dead gateway's lease.* A gateway that is killed cannot give its slots back. Its replies have stopped, so the model servers are free, but its list in Redis says otherwise until the lease runs out (`lease_ttl_seconds`, 15). Under full load that list holds every slot, so the second gateway can start nothing until then. Measured with the same load and the first gateway killed at 14 seconds: the longest wait in the second gateway's line was between 10 and 20 seconds with the lease at 15, and between 5 and 10 with it at 5. Without Redis there is no ledger to wait for, and the second gateway starts at once. The number is still a placeholder (open question 7).

*With no Redis at all*, two gateways share nothing, and every handover with replies still running fills servers twice over for as long as those replies run: a planned restart, the return of the first gateway, a freeze. In the planned restart of the failure tests, run without Redis, the four requests that moved were started at once beside the four that were finishing, 4 at once on servers of 2 slots. No reply is lost. Two gateways are meant to be run with Redis, and without it they are safe only while nothing is handed over.

*While Redis is down* each gateway serves from its own count, as a single gateway does (note 9). With one gateway in use that is the whole story: a load test with Redis unreachable gave the same 840 replies and 372 ms as one with no outage. Only if both gateways are in use during the outage can they fill a server twice over between them. The model server then makes the extra requests wait inside it or pauses some. That is slower, and no reply is lost or wrong. The alternative in the plan, a fixed half of the slots for each gateway while Redis is down, was built once and measured. It halves the gateway in use for the whole outage (360 replies and 985 ms, against 840 and 372), to guard against a case the front door already makes rare. Open question 19 has the table.

When Redis returns, each gateway's next call publishes its whole list, and the counts are in step again within one renewal.

*One lost answer is not an outage.* A single call to Redis that fails puts a gateway on its own count, the same as an outage does. It used to stay there until its next renewal, up to 3 seconds of not seeing the other gateway's slots, though Redis was fine. Now it asks again within 100 ms, once. If that fails too it is an outage, and the gateway asks at each renewal as before, so a real outage does not turn into ten failed calls a second. Found by the audit of the locks in this piece.

**26. The rules for sharing slots are checked by a model, in every order of events.** A test tries the orders that happen to occur on the day. Two gateways, Redis and a lease that runs out make more orders than tests can reach, and the bug in such a design is usually one particular order. `formal/Slots.tla` is the same rules written in about 300 lines of TLA+, a language for describing a system as a set of small steps, and TLC, its checker, tries every order those steps can happen in. `make model` runs it in about half a minute. Each step in the model names the function it stands for (`Line.dispatch`, the Lua script, `lease.Release`, `Line.probe`).

What is promised, and held in every order TLC found:

| Promise | Holds when |
| --- | --- |
| A model server never runs more requests than it has slots (`NoOverfill`) | Redis can be reached, keeps what it is told, and no gateway stalls for longer than its lease. 1,188,487 states, with gateways crashing and restarting |
| One gateway alone never gives out more than the server's slots (`OwnLimit`) | Always, also with Redis failing at any step |
| So at worst a server is filled once per gateway (`Bounded`) | Always |
| When a gateway has nothing left to say, Redis holds exactly that gateway's slots (`InStep`) | Always, if a call that failed does not run in Redis later (see the end of this note). This is what lets the other gateway trust what it reads |
| A dead gateway's slots do not stay taken for ever (`DeadSlotsComeFree`) | Redis can be reached |

Three cases where `NoOverfill` breaks are part of the check, because they are real and a model that hid them would be wrong:

- *Redis is down.* By design (note 25).
- *Redis forgets.* A Redis that restarts empty is back and knows nothing. The other gateway reads an empty ledger and takes a slot that is in use. This was found by the model and was not known before. It lasts until the first gateway's next call, which publishes its whole list again: one renewal at most, and a test now holds it to that. It is not fixed (open question 19).
- *A gateway stalls for longer than its lease* while its replies keep running, and the other gateway takes its slots. This is the lease trade-off of open question 7. It can be seen on the real programs: `go test ./test/failure -run TestGatewayFreezesUnderLoad -v` freezes a gateway and prints how many replies a model server ran at once.

A check that cannot fail proves nothing, so six mistakes are put into the model on purpose, one at a time, and each must be caught: the script ignoring other gateways' slots, a refusal being ignored, a request being given its slot before the ledger has answered, a release not being published, the probe trusting its own old list, and lists that never run out.

The model leaves out tokens (a reply may grow past its reservation on purpose, so "never over" is not promised for them), the order of the line (any gateway may ask at any time, which covers every order), all servers but one (the script counts each by itself), and the front door.

It also assumes that a call to Redis which fails has either run by then or never will. A call that timed out can in fact still run in Redis later, after newer ones. The review added that step to a copy of the model, and `InStep` then breaks in 11 steps: a call fails, the gateway finds Redis again and takes a slot, and then the old call runs and leaves Redis with an empty list for a gateway that holds one. The harm ends at that gateway's next call, which sends its whole list, so it is the size of "Redis forgets" above. It could not be produced on a real Redis. So `InStep` holds always, if a failed call does not run late. The skill in `.claude/skills/check-slot-model` says when the model must change with the code, and how to tell a real finding from a mistake in the model.

**27. A heartbeat goes to every gateway its name stands for.** A model server is given a gateway's address, such as `http://gateway-pods:8080`. That name can stand for more than one gateway: on Kubernetes, for a moment during every upgrade, the old gateway and the new one both run. A program that sends to a name normally opens one connection and keeps it, so every heartbeat would reach the same one gateway, and the other would list no servers. It is like posting a notice to "the office" and having it pinned in one of two rooms.

So once every heartbeat interval the model server looks the name up, and keeps one sender going for each address the lookup returns (`registry.Announce`). A gateway that appears is told within an interval. One that leaves the list is no longer written to. If the lookup itself fails, the senders carry on as they are, so that a hiccup of the name service does not take every server off every gateway's list. A plain address such as `http://localhost:8080` is one name with one address behind it, so nothing changes there, and `-register a,b` (note 24) still names two.

Each sender still asks for the gateway by its name, and only its connection goes to its one address. The first version put the address into the request in place of the name. That works inside a cluster, and breaks the day the gateway is reached over `https`: the gateway's certificate is made out to its name, so a request for `https://10.0.0.7` is refused, and with it the heartbeat that carries the server key. A proxy in front of the gateways that tells sites apart by name would be lost in the same way. The review found it with a stand-in gateway whose certificate names only `gateway.test`. It is like a courier sent to "Dr. Lee, room 4": the room number says which door, and the name is still what is checked at the door.

The other ways considered. *Ask Kubernetes for the list of gateway pods*: exact and immediate, and it would put a Kubernetes client and its permissions into the model server, which a vLLM sidecar on a plain machine does not have. *Keep the list of servers in Redis for every gateway to read*: rejected in note 24, because a Redis outage would take the list with it. *Have the gateways pass heartbeats on to each other*: a new link between gateways with its own ways to fail. A name lookup works the same on a laptop, on Kubernetes and on plain machines with a DNS name.

A name can also list an address where no gateway listens. On a Mac `localhost` stands for `127.0.0.1` and `::1`, and a gateway told to listen on `127.0.0.1` only is not behind the second. The sender for that address logs one warning and keeps trying, which costs a refused connection per interval and nothing else.

Its limit: the list is as fresh as the name service. Kubernetes' own DNS answers for its Services without caching, so a new gateway is found within a second there. A DNS that caches for 30 seconds would delay it by that long (open question 21).

**28. A program told to stop finishes what it has.** `SIGTERM` is the polite request to stop. Ctrl-C sends its cousin, and a process manager or Kubernetes sends it before every upgrade, so it happens far more often than a crash. A program that treats it as a crash turns every upgrade into a small outage.

*The gateway* used to close its door at once and give running replies 30 seconds. Closing the door also shut out the heartbeats, so three seconds later the gateway had dropped every model server, and the requests in its line waited for nothing until the 30 seconds were over and were answered `500`. Now a gateway that is told to stop (`gateway.Stoppable`, in `internal/gateway/stop.go`):

- answers `/healthz` with `503`, which tells a front door or Kubernetes to send it nothing new,
- adds `Connection: close` to every answer, so that a client which keeps its connection open makes its next request on a new one, and that one is led to another gateway,
- keeps taking heartbeats and keeps serving: the replies it is writing and every request in its line,
- still takes new requests for a short handover (`shutdown_handover`, 5 seconds by default), because a front door needs a moment to see the failed checks,
- after the handover serves no new connection: a chat request on one is refused with `503` and `Retry-After`. A connection that was already open may bring one last request,
- and leaves as soon as no chat request is left, or when `shutdown_timeout` is over (30 seconds by default, counted from the signal; replies still running then are cut). A second signal ends it at once.

It is a shop at closing time: the sign is turned to closed and the last people through the door are still let in, then the door is locked, and everyone inside is served, which needs the tills to stay on.

The locked door is what makes it sure to end. The first version never locked it: "the sign says closed" was taken to mean nobody new comes. That holds for a front door and for Kubernetes, which read the sign. A client that sends straight to a gateway reads no sign. The review ran six such clients against one gateway and told it to stop: it served 71 more requests, never emptied, and at the 30 seconds cut the replies that had begun a moment before. With the door locked the same run ends 6.9 seconds after the signal, the handover and one reply of two seconds, and no reply is cut.

Two details of the lock were settled by measuring.

*Why a handover at all.* Refusing at once would be simpler. It would hand an error to every client whose request the front door passes on in the two seconds before it has noticed: the front door passes a `503` answer on as it is, and moves a request only when the gateway cannot be reached. On Kubernetes the handover is the moment the cluster needs to stop sending requests to a pod that is going away (note 29).

*Why a connection that is already open gets one last request.* Refusing by the clock alone failed 3 of 135 requests in the cluster's check of a replacement under load. An agent that was reading a long reply when the gateway was told to stop could not be asked to close its connection, because that reply's headers had been sent before. Its next request arrives on the same connection, after the handover, at the old gateway. Refusing it would punish a client for doing nothing wrong. So the rule is by connection: one opened after the handover is refused, and one opened before brings one more request, which is answered with `Connection: close`. No more requests can arrive than there are such connections, so the gateway still ends.

*The fake model server* used to exit at once and cut its replies, which the gateway then had to carry on elsewhere (note 19). Now it drains itself (note 22): its next heartbeats say `draining`, the gateway sends it nothing new, and it exits when its last reply is done. How long that may take is decided by whoever told it to stop. A real vLLM server will need the same, done by the program beside it that sends its heartbeats.

Both are checked on the real programs in `make verify`, and each check was seen to fail with the change taken out.

**29. On Kubernetes the cluster keeps the programs running, and the gateway still decides what they do.** `deploy/chart` describes the gateway, Redis and the fake model servers to Kubernetes, and `docs/kubernetes.md` explains each part. The division of work:

| Kubernetes does | The gateway still does |
| --- | --- |
| Starts each program, and starts it again when it dies or hangs | Notices within 3 seconds that a model server is gone (note 15), because requests are being sent there |
| Gives the gateway one address that survives its replacement | Picks the model server for each request (note 16). There is no Kubernetes Service in front of the model servers, because a Service would pick one at random |
| Replaces the gateway with a new version: new one first, old one told to stop | Finishes what the old one has (note 28), and keeps two gateways from overfilling a server meanwhile (note 25) |
| Starts a replacement for a model server that died | Finishes the reply that server was writing (note 19) |
| Changes the number of model servers, through KEDA | Reports the numbers that is decided from (note 23), and holds a request in line while the first server starts (note 18) |

One gateway pod runs, and a rolling update starts the new one before the old one is told to stop. With 20 agents sending requests through that swap, no request fails (`make k8s-verify`). The first measurement, before notes 27 and 28, lost 456 of 583 requests. Why one pod and not the standby and front door of note 24 is open question 21, and the scaling rule is open question 22.

**30. Model servers can be in two clouds, and the next one starts in the cheapest cloud that has a machine.** The same GPU can be rented from AWS and from Azure. One gateway serves both groups (notes 15 and 16 cover the heartbeat that names a server's cloud and the delay routing counts). What is new here is the autoscaler's side: where the next server starts, what happens when a cloud has no machine to give, and how one spending cap covers both.

The autoscaler is told, for each cloud, the price of a server for an hour, how long one takes to start, and how many it may run there (`-cloud name=aws,price=3.36,servers=2,...`, once for each cloud). The rules:

1. *The cheapest open cloud gets the next server.* At the same price, the one that starts sooner. A cloud's startup time is also what the forecast looks ahead by when the next server would start there.
2. *A cloud that fails is closed for a while.* Three things close it: it refuses a start because it has no machine, a server started there never becomes ready, or a server that was serving there is lost (note 31). It stays closed for `-retry-cloud`, a minute, and the wait doubles with each failure that follows, up to 32 times. A server that becomes ready there sets the wait back. While a cloud is closed the next server starts in the next cheapest. This is the plan's "if AWS has no GPUs, try Azure". Closing a cloud decides where the next server goes, and it must not leave the agents with no server at all. So when no server is on and no open cloud has one to give, one server is started in a closed cloud all the same. Clouds that keep failing are tried in turn, the one that failed longest ago first, and a failure while a cloud is still closed does not close it for longer. While any server is on, a closed cloud is waited for: the agents are being served, and a cloud that is cut off would otherwise be handed a server again and again, each paid for and never heard. With one cloud nothing is closed at all. A server that dies while serving does not close its cloud. The cloud gave a working machine, so the server is started again there at once.
3. *The dearest server is the first to go* when fewer are needed.
4. *A server in a dear cloud is moved back.* Rule 3 alone leaves the dear server on for as long as the load needs it, which can be all day. So when a cheaper cloud is open again and nothing else is changing (no server being added, none draining, the limit on servers not reached), one server is started in the cheaper cloud. When it is ready there is one server more than needed, and rule 3 drains the dear one. One at a time, and the dear server serves until its replacement is ready. One more condition holds the start back: the decision must already be sure that one server more would be one too many (`Decision.Spare`: it has watched a whole quiet period, and the rule never asked for more than are on now during it). The decision takes a server away only once that is so, and an autoscaler that has just started, taken over, or missed a gateway is not there yet. A replacement started before then stays on beside the dear server, the next look sees a dear server and a cheaper cloud again, and starts another: with a five-minute quiet period that turned on every allowed server for a load that needed one. The review of this piece found it on the real programs.
5. *One bill.* Each cloud's servers are charged at that cloud's price, and the sum is held against the one spending cap. The bill is kept in a file (`-bill`) that is written at every look with the moment it is counted up to. An autoscaler that is started again carries on from the file, so the cap no longer starts from zero, and of two autoscalers that share the file each second is charged once.

Why price decides and not startup time: both were run in the simulator on all ten loads, with AWS at $3.36 an hour and Azure at $6.38 (`make scale` prints the table, `docs/autoscaling.md` has it). If Azure started in one minute against three for AWS, starting there first would answer a person in 5.8 s in place of 16.1 s and cost $172 in place of $93. But the two clouds start the same GPU from the same disk image, so there is no reason to expect Azure to be three times faster, and at equal startup times fastest-first is the same order as cheapest-first. With AWS out of machines for 30 minutes, AWS alone keeps a person waiting 188 s for a first token and a swarm request 37.8 s, for $88.96. A second cloud brings those to 16.3 s and 20.0 s for $130.23. Without rule 4 the same run cost $155.23 and 75% of the server hours were in Azure. With it, 40%.

What stands in for a cloud here: a group of fake server processes with the cloud's name (`pool.Local`), and a file named `<cloud>.full` in the pool's folder makes that cloud refuse every start, as a cloud with no machine does. Open question 23 has the alternatives and what is not built, such as a move back when every allowed server is already running.

**31. Servers the gateway cannot reach lose their work, and are stopped from three sides.** The private link between the clouds can break while the far servers keep running. They can do nothing useful then, and they cost money. Three things have to happen, and none may depend on the link.

*Their requests move.* A server whose heartbeats stop is taken off the list after `drop_after` (note 15), which stops new requests. A request already sent there used to wait out `idle_timeout`: on the real programs 2 minutes and 1 second. Now each try looks at its server once every `drop_after`. If the server's heartbeats have stopped and the try has heard nothing since the last look, at two looks in a row, the try is given up and the request goes to another server, where a reply that had begun is carried on (note 19). The same run then answered in 6.1 seconds. Each half of the rule is there for a reason. A server reading a long prompt is silent and its heartbeats keep coming, so it keeps its request. A reply that keeps arriving while the heartbeats have stopped is left to finish, because the path that matters works. One late heartbeat is one look, not two. A server named in the config file sends no heartbeats and is never judged by them. This covers an unstreamed reply too, which had no clock at all.

*The autoscaler stops them and starts replacements elsewhere.* A server that was serving and that no gateway has listed for `-lost-after`, 30 seconds, is stopped. Only looks that every gateway answered count, as for a server that never came up. The stop goes to the cloud's own controls, which are not on the private link. The cloud is then closed for a while (note 30), so the replacement starts in the other cloud.

*Each server turns itself off.* If the autoscaler is gone as well, nothing would stop them. So a server started with `-stop-after-silence` exits when no gateway has taken one of its heartbeats for that long. It should be set longer than `-lost-after` so that the autoscaler acts first. If the server went away by itself first, the autoscaler would see a server that died and start it again in the same cloud. For a server that goes away before any gateway has listed it, the autoscaler does take that as a failed start and closes the cloud. A gateway that has been told to stop takes heartbeats to its end (note 28), so restarting the gateways on purpose turns no server off.

On a real cloud "turns itself off" has a trap that the fake server cannot show. An Azure machine shut down from inside is "stopped" and still billed. Only deallocating it ends the bill, so there the server must ask Azure to deallocate it, using the machine's own identity. On AWS an instance set to stop or terminate on shutdown ends its bill when the system halts. Open question 24 has the choices and their alternatives.

**32. The dashboards read what the debug pages read, and Prometheus finds the model servers through the gateway.** A dashboard is drawn by Prometheus, which collects each program's `/metrics` page every five seconds, and Grafana, which draws what Prometheus kept (`docs/monitoring.md`). Three choices shape what the programs report.

*The state of things is read when the page is asked for.* How many requests wait, which servers are in which state, how full each one is, what the autoscaler wants and what it has spent are not counted as things happen. Each `/metrics` page reads them from the same place its debug page does: the waiting line's snapshot, the server list, the autoscaler's last look. A counter that is raised and lowered in the code has to be kept right at every place a request can end, and a missed one shows a slot as held for ever. A number that is read cannot drift from the truth, the dashboard cannot disagree with `/debug/admission`, and a server that has gone leaves the page instead of standing there at its last value. A state with no server in it is still reported, as 0, because an alert for "no server is serving" has to read a 0. A number that is missing never fires it.

*The gateway tells Prometheus where the model servers are.* The autoscaler starts and stops them, so their addresses cannot be written into a config file. The gateway knows each one from its heartbeats, and `GET /debug/targets` serves that list in the form Prometheus asks for. A server that stops leaves the list when it leaves the gateway's, and Prometheus stops asking it. With a fixed list, every stopped server would show as broken.

*The fake model server reports under vLLM's names.* `vllm:num_requests_running`, `vllm:kv_cache_usage_perc` and the others, as vLLM v0.36.0 spells them. A dashboard built against the fake servers then shows the same panels on a real one. The numbers of the GPU itself come from NVIDIA's exporter beside each real server. There is none beside a fake one, so those four panels are empty until the first real GPU.

The bill is kept by cloud as well as in total, in the same file, because "what has Azure cost" would otherwise have to be worked out from prices and server states that Prometheus sampled, and would drift from the bill the spending cap goes by. The alerts are Prometheus rules, each held to its limit by a test just under and just over it. Open questions 25 and 26 have the alternatives.

## What the skeleton does not do

These are deliberate gaps, each owned by one of the next pieces.

| Gap | Today | Owner |
| --- | --- | --- |
| One fair line when both gateways take requests at once | One gateway is in use at a time (note 24). In the moments when both are, each orders its own line, and between them it is whoever asks Redis first | Not planned (open question 1) |
| Two gateways while Redis is down | Each serves from its own count. With one in use nothing changes. With both in use they can fill a server twice over between them (note 25) | Chosen, open question 19 |
| The reply-length guess learns from recent replies | A fixed number from the config. The plan's "about the 90th percentile of recent replies" is not built | Not assigned yet |
| Reading dead letters without `redis-cli` | A Redis Stream and the log | Not assigned yet |
| A limit on an unstreamed reply, and on connecting to a server | No limit on an unstreamed reply. Connecting uses Go's default of 30 seconds | Open question 9 |
| Carrying a reply on, on a real model | Proven on the fake servers only. Whether a real model writes on cleanly from a partial reply, after thinking, and into a tool call, is not known | Phase 2 (open question 15) |
| A reply cut off while the model is thinking | The next server thinks again from the start, and the client sees the thinking twice | Open question 15 |
| An unstreamed reply that fails part way | Sent again from the start, which the client cannot see. No part of it is reused | Not assigned yet |
| What two gateways know of a failing server | Each gateway counts the failures it sees itself and sets a server aside for itself | Phase 3, with the second gateway (open question 16) |
| Stopping a drained server | The gateway shows when a draining server is idle. Nothing stops it yet | Phase 4 autoscaling |
| Exact token counts when the client does not ask for usage | Estimates: bytes divided by 4 for the prompt, one per event for the reply, no cache count | Open question 5 |
| "Small" judged by the part of the prompt that is not cached | The line now knows what is cached where (note 16), and the order of the line still judges "small" by the whole prompt | Open question 6 |
| One list of servers for two gateways | Every server sends heartbeats to every gateway (note 24). A server that can reach only one gateway is listed only there | Open question 10 |
| What two gateways believe about the caches | Each knows only what it sent, and the one that takes over starts with nothing. The hash sends a conversation it does not know to the server it was most likely on. Measured for short conversations only (note 24) | Open question 11 |
| A real vLLM server on the list | vLLM sends no heartbeats. Something beside it has to: watch its `/health` and send them | Phase 2 |
| A request that arrives while no server is listed | Refused with `503` and `Retry-After`, at once by default, or after `wait_for_server_seconds` when that is set (note 18). A gateway that has just started has an empty list until the first heartbeats, up to a second | Open question 10 |
| The reading speed of a server | One number in the config for all servers | Phase 2 benchmarks (open question 11) |
| Idempotency keys | No key is read. The gateway's own retries never run twice (note 13) | Open question 4 |
| A model server whose machine vanishes without closing its connections | Cannot be staged on one laptop. `kill -9` still lets the kernel close them | Phase 2 |
| A reply that outlasts `shutdown_timeout` when its gateway is told to stop | Cut when the time is up, with no closing event: 30 seconds by default, a little under 15 minutes in the Kubernetes chart (note 28). The gateway could end it with the error event first, so that an agent can tell a cut from a hang | Not assigned yet |
| A client that sends straight to a gateway told to stop, with no front door | Served for the handover (5 seconds by default), then refused with `503` and `Retry-After` until the gateway has left. The client has to send the request again (note 28) | Phase 2, with real OpenCode |
| A gateway that crashes on Kubernetes | Started again in about six seconds. Requests sent in between are refused, and the replies that were running are cut. The standby gateway and the front door are not in the chart | Open question 21 |
| How many model servers run on Kubernetes | KEDA, from two numbers of the gateway's report, or our autoscaler. Not both, and not yet compared on the same load | Open question 22 |
| A client that cannot run the front door | A phone has nowhere to run it, so it is given one gateway's address and has no second one. One name for several machines on the private network (Tailscale Services) could do it and cannot be tried on one laptop | Phase 2 (open question 18) |
| The front door with real OpenCode | Checked with `curl` and the load test only. That OpenCode sends a request again after the error event is still unchecked (note 7) | Phase 2 |
| A reply cut off because its gateway died | Ended with the error event, and the client must ask again. Only a model server's death is hidden by carrying the reply on (note 19) | Open question 18 |
| A gateway that is up and cannot serve | The front door checks `/healthz`, which says only that the process answers. A gateway that hears from no model server, or cannot reach them, stays in use | Open question 18 |
| Redis restarting empty with both gateways in use | A server can be overfilled for up to one renewal (note 26) | Open question 19 |
| A gateway that stalls for longer than its lease | The other gateway may take its slots while its replies still run (note 26) | Open question 7 |
| A server in a dear cloud when every allowed server is running | It stays. The move back starts the cheap server first, and at the limit there is no room for one more (note 30) | Open question 23 |
| A cut-off server on Azure turning itself off | The fake server exits. A real Azure machine must ask to be deallocated or it is still billed (note 31) | Phase 2 (open question 24) |
| The bill of two autoscalers on two machines | The bill is a file, so both must see the same folder (note 30) | Open question 23 |
| Sending an alert to someone | The alerts show on the dashboard and on Prometheus's own page. Nothing sends them (note 32) | Open question 26 |
| Dashboards on Kubernetes | The chart starts no Prometheus or Grafana. They run beside the local programs only (`docs/monitoring.md`) | Open question 25 |
| The numbers of a real GPU | The panels and the job that collects them are written from NVIDIA's documented names and have never met a GPU | Phase 2 |

## Who owns what

Three pieces are built next, in parallel. Each has its own folders, so they should rarely touch the same file.

| Piece | Owns | Plugs in at |
| --- | --- | --- |
| Redis waiting line and slots | `internal/admission/line.go` and `order.go`, and `internal/admission/redisstore` | Implements `admission.Admitter`, `admission.Ledger` and `admission.DeadLetters`, passes `admissiontest`, and is chosen in `cmd/gateway/main.go` when the config has a Redis address |
| Gateway streaming, cancels and retries | `internal/gateway` | The marked retry point in `handleChat`, using `Request.Attempt` and `Request.Avoid` |
| Fake servers and failure tests | `internal/fakeserver`, `test/`, `scripts/` | `fakeserver.Behavior` and the `/fake/` endpoints |
| The list of servers and routing (phase 3) | `internal/registry`, `internal/admission/route.go`, `internal/gateway/fingerprint.go` | `registry.Registry` for who is alive, `Request.Prefixes` and `Request.Conversation` for what a prompt is, `place` in `route.go` for where it goes |
| Failover, the circuit breaker and draining (phase 3) | `internal/gateway/failover.go`, `internal/registry/health.go` | `stream` and `carryOn` for a reply that is cut off, `registry.Live.Tried` for how a try went, the heartbeat's `state` and `GET /debug/servers` for taking a server out of service |
| Autoscaling (phase 4) | `internal/autoscale`, `cmd/scalesim`, `cmd/autoscaler`, `test/scale` | `autoscale.Decide` and `autoscale.Reconcile` for the decision, `sim.Run` to try a rule on simulated load, `control.Controller.Step` for one look at the real programs, `pool.Local` for the servers and `leader.Lease` for which autoscaler acts. `docs/autoscaling.md` has the design and the measurements |
| A model in place of the clock (experiment) | `internal/autoscale/learn`, `cmd/scalelearn` | `learn.Guess` for which quiet conversations count, `learn.Train` and `learn.Grow` for the model, `sim.Counter` for where it plugs into the simulator, `learn.BurstGPT` for the stored real conversations. Nothing in the `autoscaler` program uses it. `docs/autoscaling-ml.md` has the results, `make scale-learn` repeats them |
| Two clouds | `internal/link`, `cmd/link`, `internal/autoscale/clouds.go`, `cmd/autoscaler/clouds.go`, `test/failure/two_clouds_test.go` | `link.Link` holds what passes for a set time in each direction and can be cut. `autoscale.Cloud` and `Closures` for where the next server starts, `pool.Local.InClouds` for two groups of fake servers, `registry.Live.Silent` for a try whose server has stopped being heard. `make load` with `LOAD_FAR` and six checks of `make verify` run model servers behind the link |
| The second gateway (phase 3) | `internal/frontdoor`, `cmd/frontdoor`, `formal/`, `scripts/model.sh` | `frontdoor.New` and its `-gateways` list for what stands in front, `formal/Slots.tla` and `make model` for the rules two gateways share slots by |
| Kubernetes (phase 5) | `deploy/`, `scripts/k8s.sh`, `.github/workflows/k8s.yml`, `internal/gateway/stop.go`, `docs/kubernetes.md` | The chart's `values.yaml` for every setting, `gateway.Stoppable` for what a gateway does when told to stop, `registry.Announce` for where heartbeats go, `make k8s-verify` for the checks |
| Dashboards and alerts | `deploy/monitoring`, `scripts/monitoring.sh`, `test/monitoring`, `internal/metrics/state.go`, `internal/fakeserver/metrics.go`, `internal/autoscale/control/metrics.go`, `docs/monitoring.md` | `metrics.State` for what the gateway's page reads at the moment it is asked for, `GET /debug/targets` for where Prometheus finds the model servers, `Controller.Metrics` for the autoscaler's page, `make dashboards-verify` for the checks |

Shared contracts. A change to any of these changes what the other pieces rely on, so it goes in its own small pull request first:

- `internal/core` (Source, Priority, Server, and the types of their names: `ServerID`, `SourceName`, `CloudName`)
- `internal/admission/admission.go` (the interface, and `RequestID`, `LeaseID`, `GatewayID`) and `admissiontest` (what it promises)
- `internal/openai` (the wire format, which is also the contract between the gateway and any model server)
- `internal/metrics` (metric names), and with them the autoscaler's in `internal/autoscale/control/metrics.go` and the fake server's in `internal/fakeserver/metrics.go`. The dashboards and alerts in `deploy/monitoring` read them by name, and a name that changes leaves a panel empty without an error. `make dashboards-verify` is what notices

Files more than one piece will need to edit: `cmd/gateway/main.go`, `internal/config`, and `admissiontest/suite.go` when new promises such as priorities are added. Keep edits there small.
