---
name: check-slot-model
description: Check a change to how gateways take, renew and give back model-server slots against the TLA+ model of two gateways sharing slots through Redis, in every order of events. Use when a change touches the ledger code in internal/admission/line.go or anything in internal/admission/redisstore, and before merging it.
---

# Check the slot model

Two gateways share each model server's slots through a ledger in Redis. `formal/Slots.tla` is a small model of those rules, and TLC, the TLA+ model checker, tries every order the steps can happen in. Tests cannot do that: they see the orders that happen to occur.

**The promise:** a model server never runs more requests than it has slots, while Redis can be reached, keeps what it is told, and no gateway stalls for longer than its lease.
**The harm when it breaks:** the server is overfilled, so it slows every reply it is running, or pauses some and computes them again.

TLA+ was chosen because the question is "can these steps happen in a bad order", across two processes, Redis and a clock. That is a question about the design, and a model checker over a small model of it answers it in half a minute. A tool that runs on the Go code cannot see the Lua script and the Go code as one system.

## 1. Does your change touch the model?

The model stands for this code. If you change any of it, the model may no longer describe it.

| Step in the model | Code |
| --- | --- |
| `Ask`, `Publish`: a gateway picks a waiter, or has a change to report, and sends its list to the ledger | `Line.dispatch` in `internal/admission/line.go`, up to the call to `m.ledger.Sync`. It runs with the line locked, so it is one step |
| `Script`: Redis runs the script | `syncScript` in `internal/admission/redisstore/slots.go`. Redis runs a script with nothing in between, so it is one step |
| `CallFails`: the call returns an error, whether or not Redis ran the script | `Slots.Sync` returning an error |
| `Reply`: the gateway acts on the answer | `Line.dispatch` after `m.ledger.Sync` returns: `granted`, `m.others`, `m.alone` |
| `Release`: a reply ends and its slot is given back | `lease.Release` in `internal/admission/line.go` |
| `ProbeSend`, `ProbeScript`, `ProbeFails`, `ProbeReturn`: a gateway that could not reach the ledger asks whether it is back | `Line.probe` in `internal/admission/line.go` |
| `Crash`, `Restart`: a gateway dies and a new process takes its place | `kill -9`, and `NewShared` giving the new process a new name in the ledger |
| `Expire`: a gateway's list in the ledger passes its use-by time | `until_ms` in `syncScript`, and `redis.lease_ttl_seconds` |
| The first call before anything is granted | The `m.dispatch(true)` at the top of `Line.run` |

`formal/covered` records the contents of `internal/admission/line.go` and `internal/admission/redisstore/slots.go` at the moment someone last confirmed that the model describes them. `make model` ends with a note for each of the two that has changed since. A note is not a failure. It means: do step 4 before you trust a pass.

Not every change to `line.go` matters. The order of the line, routing, token budgets and the wait for a first server are not in the model. What matters is anything that changes when the ledger is called, what is sent to it, what the gateway does with the answer, or when `m.held`, `m.others`, `m.alone` or `m.unpublished` change.

## 2. Run it

```sh
make model                                # every check, one line each, about 30 seconds
scripts/model.sh promises-redis-healthy   # one check, with TLC's own output
```

It needs Java. The checker (TLA+ tools 1.8.0) is downloaded once to `~/.cache` and its checksum is verified. CI runs `make model` on every push.

There are three kinds of check, and all twelve must come out as expected:

| Checks | Must | Why |
| --- | --- | --- |
| `promises-redis-healthy`, `promises-redis-fails`, `promises-dead-gateway` | hold | The promises: `NoOverfill`, `OwnLimit`, `Bounded`, `InStep`, `DeadSlotsComeFree`. Each is explained above its definition at the end of `formal/Slots.tla` |
| `limit-redis-down`, `limit-redis-forgets`, `limit-gateway-stalls` | break `NoOverfill` | Cases the design does not cover (section 5). If one of them stops breaking, either the design got better or the model stopped modelling the case. Find out which |
| `mistake-*` | break the named promise | Each puts one mistake into the model on purpose. A check that cannot fail proves nothing |

The mistakes, and the code change each one stands for:

| Check | The same mistake in the code |
| --- | --- |
| `mistake-script-ignores-others` | `syncScript` adds up only the caller's own list when it decides whether there is room |
| `mistake-refusal-ignored` | `Line.dispatch` keeps the lease when the ledger answers `granted == false` |
| `mistake-grant-before-answer` | `Line.dispatch` hands a request its slot before `ledger.Sync` has answered for it |
| `mistake-release-not-published` | `lease.Release` does not set `m.unpublished`, so the ledger is not told |
| `mistake-probe-trusts-its-list` | `Line.probe` does not set `m.unpublished` when the ledger is back, so the list it sent, which may be out of date, stands |
| `mistake-lists-never-expire` | `syncScript` counts lists that are past `until_ms` |

## 3. Read the result

Read every result with the pstack `/statechart` skill, a pass as well as a failure. For a broken promise it tells the shortest path to the break in plain words, and for a pass it draws how the system moves between states. Without it, `scripts/model.sh <name>` prints TLC's trace: a numbered list of states, each naming the step that led to it (`Ask`, `Script`, `Reply`, ...) and the variables it changed.

Tell the path as a story in the code's words before you decide anything. For example, the path for `limit-redis-forgets`: gateway `a` holds a slot and Redis has it. Redis restarts empty. Gateway `b` calls the script, which finds no other list, and is granted the same slot. The server now runs two requests with one slot.

Then decide which of these it is.

- **A real bug.** Every step of the path can happen in the code, in that order. Check each against the table in section 1: is it really one step there, and can the next one really follow? Then it is a finding. Report it with the path. Do not weaken the promise or the model to make it pass, and do not change product code beyond what you were asked to do.
- **A mistake in the model.** Some step of the path cannot happen in the code. Usually the model lets two things happen apart that the code does under one lock, or the other way round. Fix the model so that the step matches the code, say in the pull request what was wrong, and run everything again.
- **A promise that was never made.** The path needs Redis down, Redis forgetting, or a stalled gateway. Those are the known limits. The `promises-*` checks do not allow them, so if one shows up there, the configuration in `scripts/model.sh` is wrong.

A pass means: within the bounds, no order of the modelled steps breaks the promises. It does not mean the Go code is right. The bounds are two gateways, one model server of 1 or 2 slots, 2 or 3 slots asked for in a gateway's life, and 1 or 2 starts per gateway. Larger sizes were tried once (29.6 million states, six minutes) and found nothing more.

## 4. When the code changes on purpose

1. Change the step in `formal/Slots.tla` that stands for the code you changed, so that it says what the code now does. Keep the comment at the top of the file, which maps steps to code, true.
2. If you added a new way for things to go wrong, add a `mistake-*` line to the table in `scripts/model.sh` that puts it in, and see it caught. A new promise needs one too.
3. Run `make model`. All twelve lines, or more, must come out as expected.
4. Run `scripts/model.sh confirm` and commit `formal/covered`. Do this only after you have read the changed code against section 1 and are sure the model describes it. It is the record the next agent relies on.
5. Put the output of `make model` in the pull request.

If the change was to covered code and you are sure it does not touch what the model describes, steps 3 and 4 are enough.

## 5. What it does not cover

Three cases break `NoOverfill`, and the model shows each one breaking:

- **Redis is down.** Each gateway serves from its own count, by design. `OwnLimit` and `Bounded` still hold: a server is filled at most once per gateway.
- **Redis forgets.** A Redis that restarts empty lets another gateway take a slot that is in use, until the first gateway's next call, one renewal at most (`TestSlotsAreBackInRedisWithinOneRenewalAfterRedisLosesItsMemory`). Found by this model.
- **A gateway stalls for longer than its lease** while its replies keep running. `go test ./test/failure -run TestGatewayFreezesUnderLoad -v` shows it on the real programs.

`docs/open-questions.md`, questions 7 and 19, has what each would cost to close.

Left out of the model: tokens (a reply may grow past its reservation on purpose, so "never over" is not promised for them), the order of the waiting line (any gateway may ask at any time, which covers every order), every model server but one (the script counts each server by itself), the front door, and time itself. A lease running out is a step that may happen at any moment, so the model says nothing about how long anything takes. It also takes a call from a gateway that then crashes to reach Redis before the crash or not at all, and a call that fails to have run in Redis by then or never. A call that timed out can still run later. With that step added to a copy of the model, `InStep` breaks until the gateway's next call (design note 26). If the code ever stops sending the whole list with every call, that assumption has to go into the model first.

To bring the model back in line after changes that did not recheck it, use the pstack `/maintain-formal-verification-skill` skill.
