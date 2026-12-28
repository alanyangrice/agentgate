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
```

All of it is in `handleChat` in `internal/gateway/gateway.go`, read top to bottom.

## The design choices

**1. The waiting line is one small interface.** The request handler asks one question: may this request run, and on which server? It calls `Admit`, waits, and gets a `Lease`. When the reply ends for any reason, it calls `Release`.

It works like the host at a restaurant. You give your party size, you wait, you are taken to one specific table, and you hand the table back when you leave. You never see how the host decides who is next. That is the point: priorities, fair turns between sources, aging and Redis all live behind `Admit`, and the handler does not change when they arrive.

**2. Choosing a server and reserving it are one step.** `Admit` returns a lease on a named server. If choosing and reserving were two calls, twenty agents arriving together could all see the same idle server and pile onto it. The plan's routing rule for phase 3 asks for the same thing, so this interface already has room for cache-aware routing.

**3. Admission counts tokens, not only requests.** A server has a number of slots and a number of tokens it can hold. Each request reserves its prompt plus a guessed reply length, and a share of each server stays unreserved. `Grow` raises a reservation when a reply runs past the guess. The guess is bookkeeping only. It is never sent to the model server as a limit, because that would cut replies short. These numbers are the plan's proposed defaults and live in the config file.

**4. A slot is freed in one place, and freeing twice is harmless.** Every way a request can end, finished, canceled, failed or refused, comes back to the single release in `handleChat`. It is also deferred, so a bug that makes the gateway's own code panic mid-request still gives the slot back. `Release` takes no context on purpose: a slot must be freed even when the request's own context is already dead.

**5. One wire carries a cancel everywhere.** The request's context ties the steps together. When the client disconnects, a waiting request leaves the line, the call to the model server is dropped, the model server sees its caller go away and stops generating, and the slot is released. This is decision 1 in the plan (stop at once and free the slot).

**6. Bodies pass through as the bytes received.** The gateway reads a few fields, such as the model name and the reply cap, and forwards the original bytes. Fields it has never heard of survive. A gateway that decoded and re-encoded requests would silently drop whatever a new client or a new vLLM version added.

**7. A failure after the reply has started travels inside the stream.** Once the client has been sent `200`, the status cannot be changed. So a model server dying mid-reply becomes an error event, and the stream ends without its closing `[DONE]`. A client can tell a cut-off reply from a complete one. Before any text is sent, the same failure is an ordinary `502`. This covers a cut connection only. A server that reports its own failure inside the stream is a known gap, listed below.

**8. Every waiting line must pass the same tests.** `internal/admission/admissiontest` is a test suite written against the interface only. The in-memory line passes it today. The Redis line has to pass it too, so "works like the in-memory one" is checked by a machine and not by reading code. It includes a random-load test that hammers the line from 16 goroutines and checks that no server is ever over its limits.

**9. The in-memory line is a real line, not a mock.** It is correct for one gateway. The plan's decision for a Redis outage is that a single gateway keeps serving from its own slot counts, and this is that bookkeeping. Whether the Redis line falls back to it is for the piece that builds the Redis line. One thing to watch: if the ordering rule (priorities, turns, aging) is written only as Redis scripts, a Redis outage quietly falls back to first come, first served. Writing the ordering once in Go, for both lines to use, avoids that.

**10. The fake model server can be changed while it runs.** Speed, reply length, failing with an error, dying after N tokens, failing the way vLLM does and going silent can be set from Go or over HTTP. Tests do not need a special build of the server to break it at a chosen moment, and neither do load tests.

The fake also models a GPU's memory, because admission by tokens cannot be tested against a server that never runs out. A request starts only when its prompt fits, in order of arrival, and when running replies outgrow the limit the newest one is preempted and computed again later. Those are the rules of vLLM's scheduler, and the fake counts both. It reports the repeated start of a prompt as cached and reads it in no time. `internal/fakeserver/memory.go` says what is modelled and why. None of it has been checked against a real GPU yet. That is for phase 2.

**11. Metric names are fixed now.** The plan says the "before" numbers cannot be recreated later, so queue wait, time to first token, tokens and outcomes are recorded from the first request, under names that should not change.

## What the skeleton does not do

These are deliberate gaps, each owned by one of the next pieces.

| Gap | Today | Owner |
| --- | --- | --- |
| Priorities, fair turns, aging, small-first | First come, first served | Redis waiting line |
| Shared state, leases that expire when a gateway crashes | Kept in the gateway's memory | Redis waiting line |
| Dead-letter store | Written to the log | Redis waiting line |
| Retries with backoff | One attempt, then an error to the client | Gateway streaming |
| Timeouts between gateway and model server | None | Gateway streaming |
| A server that reports a failure inside the stream and still ends with `[DONE]`, as vLLM does | Passed through and counted as completed | Gateway streaming. The fake server needs this way of failing too |
| Exact token counts when the client does not ask for usage | Estimates: bytes divided by 4 for the prompt, one per event for the reply, no cache count | Open question 5 |
| A request's conversation, and how much of its prompt is probably cached | Not on `admission.Request` | Redis waiting line, as a contract change ("small" is judged by the uncached part) |
| Idempotency keys | None | Open question 4 |
| A server that just failed is avoided next time | It is tried again | Gateway streaming (`Avoid`), then phase 3 health checks |
| Failure tests that need retries, timeouts, priorities or Redis | Written as scenarios 6 to 12 in `docs/failures/predictions.md`, not yet as tests | Fake servers and failure tests, as each piece is merged |
| A model server whose machine vanishes without closing its connections | Cannot be staged on one laptop. `kill -9` still lets the kernel close them | Phase 2 |
| Prometheus and Grafana containers, dashboards | `/metrics` only | Not assigned yet |

## Who owns what

Three pieces are built next, in parallel. Each has its own folders, so they should rarely touch the same file.

| Piece | Owns | Plugs in at |
| --- | --- | --- |
| Redis waiting line and slots | A new package under `internal/admission/` | Implements `admission.Admitter` and `admission.DeadLetters`, passes `admissiontest`, and is chosen in `cmd/gateway/main.go` |
| Gateway streaming, cancels and retries | `internal/gateway` | The marked retry point in `handleChat`, using `Request.Attempt` and `Request.Avoid` |
| Fake servers and failure tests | `internal/fakeserver`, `test/`, `scripts/` | `fakeserver.Behavior` and the `/fake/` endpoints |

Shared contracts. A change to any of these changes what the other pieces rely on, so it goes in its own small pull request first:

- `internal/core` (Source, Priority, Server)
- `internal/admission/admission.go` (the interface) and `admissiontest` (what it promises)
- `internal/openai` (the wire format, which is also the contract between the gateway and any model server)
- `internal/metrics` (metric names)

Files more than one piece will need to edit: `cmd/gateway/main.go`, `internal/config`, and `admissiontest/suite.go` when new promises such as priorities are added. Keep edits there small.
