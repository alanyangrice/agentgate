---
name: verify
description: Prove that a change to the gateway, the waiting line or the fake model server works by running the real programs. Use before saying a change works and before opening or merging a pull request.
---

# Verify a change

A green build is not proof. Match the check to what changed, run it, and put the output in the pull request.

## 1. Run the checks

```sh
make check          # lint, tests with the race detector, then the real programs
```

If the change touches Redis, also run:

```sh
make redis && make test-redis      # the tests that need a real Redis
make verify-redis                  # make verify through the Redis-backed waiting line
```

If the change touches how a gateway takes, renews or gives back slots (`internal/admission/line.go`, `internal/admission/redisstore`), also run `make model` and follow the `check-slot-model` skill.

`make verify` builds the programs, starts a gateway and two fake model servers on ports 18080, 19001 and 19002, a second gateway on 18081 and later the front door on 18082, and checks from outside with `curl`: both model servers registering themselves, a streamed reply, a refused key, a client that disconnects, an agent's next turn going to the server that read the last one, a model server killed with `kill -9` mid-reply and the reply carried on whole by the other one, new requests retried on the server that is left, the killed server dropped from the list and listed again once restarted, the metrics page and the numbers a dashboard draws from it (the line, the servers by cloud and state, the list of model servers for Prometheus, each fake server's work under vLLM's names, and later the autoscaler's bill by cloud), a server drained and put back, a server that fails every request set aside and taken back once it is well, the gateway in use killed with `kill -9` while a request waits in its line (the request arrives whole from the other gateway) and used again once restarted, the gateway in use told to stop with a reply running through it (no client sees an error), a request that arrives with every model server stopped waiting in line for the first one to start, and the autoscaler (port 18090) starting one server for a request that finds none on, still counting that server after it is itself started again with a server setting changed, then draining and stopping it once the agent is quiet, with no server process left. Last come a model server and then a lone gateway told to stop (SIGTERM): each finishes what it has, the gateway refuses a new request once its handover is over, and a second signal ends it at once. It prints one `ok` line per check and stops everything.

`make load` does the same on ports 28080, 29001 and 29002 and runs the k6 script `test/load/chat.js`: 20 agents and one person for 20 seconds. It passes when no request fails, every reply is whole, nothing is held afterwards, no fake server ran out of memory (no request waited inside one, none preempted) and none worked on more requests at once than its slots (`peak_in_flight` in `/fake/stats`). The default shape has 8 slots a server and never fills them, so that last check only bites in a shape that does, such as the one below. It ends with the share of prompt tokens found cached and the average time to first token. To compare routing settings, give it a shape where the cache can hold the agents: `LOAD_SERVERS=4 LOAD_SLOTS=2 LOAD_CACHE_TOKENS=40000 MOVE_MARGIN=3 make load`. To see what a broken server costs, `LOAD_BROKEN=1 make load` makes one server answer 500 to everything and prints the tries that failed on it.

`make k8s-verify` runs the gateway, Redis and the fake model servers on a Kubernetes cluster on this machine (kind) and checks them from outside: the probes, the config and keys, a gateway and a model server killed, Redis replaced, the gateway replaced under load with no request lost, and KEDA scaling the model servers to zero and back. It takes about six minutes and needs Docker, kind, kubectl and helm. Run it after a change to `deploy/`, to how a program starts or stops, or to the heartbeat. In a Claude cloud session start Docker first (`dockerd &`) and set `KIND_CONFIG=deploy/kind-restricted.yaml`. `docs/kubernetes.md` lists the checks.

`make dashboards-verify` runs two gateways, the front door, the autoscaler with fake servers in two clouds, and Prometheus and Grafana beside them, sends load, and checks from outside: that Prometheus finds the model servers through the gateway's list, that every panel of both dashboards has something to draw, that every number a panel or an alert reads is one a program reports, and that the alerts it can stage in that time fire or go pending (three of them, the two for a long wait and the one for a request stuck in line, are held by the rule tests only). It takes about three minutes and needs Docker. Run it after a change to `deploy/monitoring`, to a metric's name or labels, or to what a `/metrics` page reports: a renamed metric breaks no test and leaves a panel empty. `make dashboards-test` holds only the alert rules to their limits, in a few seconds. `docs/monitoring.md` lists the checks.

`go test ./test/failure -v` runs the real programs as separate processes and breaks them: a model server killed before, during and after the text of a reply, silent or failing in mid-reply, the gateway killed, Redis gone, clients leaving at random moments, a wrong memory size, and with two gateways one of them killed, frozen or told to stop. The scenarios that need Redis are skipped without `REDIS_URL`. Add a scenario there when a change is about what happens after something dies.

## 2. Check the thing you changed, by hand

`make run` leaves the programs running: two gateways on ports 8080 and 8081, the front door on 8082 and two fake model servers. Then use the same views an operator has:

| To see | Run |
| --- | --- |
| A streamed reply | `curl -N localhost:8080/v1/chat/completions -H "Authorization: Bearer dev-laptop-key" -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hi"}]}'` |
| Slots and tokens held, requests waiting | `curl -s localhost:8080/debug/admission -H "Authorization: Bearer dev-laptop-key"` |
| Counters and timings | `curl -s localhost:8080/metrics \| grep ^gateway_` |
| The same as dashboards | `make dashboards`, then http://localhost:3000. `make dashboards-demo` instead of `make run` adds an autoscaler and load |
| The model servers Prometheus is told to read | `curl -s localhost:8080/debug/targets -H "Authorization: Bearer dev-laptop-key"` |
| A fake server's numbers under vLLM's names | `curl -s localhost:9001/metrics \| grep ^vllm` |
| Every model server the gateway knows, its state and what is running on it | `curl -s localhost:8080/debug/servers -H "Authorization: Bearer dev-laptop-key"` |
| What a fake server saw | `curl -s localhost:9001/fake/stats` |
| Drain a fake server, or call the drain off | `curl -X PUT localhost:9001/fake/drain -d '{"draining":true}'` |
| The slots each gateway holds in Redis | `redis-cli HGETALL gateway:slots` |
| Which gateway the front door uses, and which are up | `curl -s localhost:8082/frontdoor/status` |
| Which gateway answered a request | The `X-Gateway` header of the reply: add `-i` to the `curl` above and send it to port 8082 |
| Requests that failed for good | `redis-cli XRANGE gateway:dead_letters - +` |
| Make a fake server slow, failing, dying, failing like vLLM or silent, or have it think first and end with a tool call | `curl -X PUT localhost:9001/fake/behavior -d '{"reply_tokens":100000,"tokens_per_second":50,"drop_after_tokens":0,"fail_status":0,"error_after_tokens":0,"stall_after_tokens":0,"reasoning_tokens":0,"tool_call_pieces":0}'` |

After any failure you cause, `/debug/admission` must go back to zero slots in use, zero tokens reserved and nobody waiting. A slot that stays held is the bug this project exists to prevent.

## 3. Make the check permanent

If you added behaviour a client or operator can see, add it where the next agent gets it for free:

- a test in `test/e2e` that states the behaviour in its name, and
- one `pass` line in the verify part of `scripts/local.sh` when it matters on the real programs.

Then break your change on purpose and confirm the new test fails. A test that cannot fail proves nothing. A test that hangs on failure is also a bug: it must report and stop.

## 4. Report

In the pull request, paste the output of `make verify` and say what you broke on purpose and which test caught it. If something could not be checked, say so plainly.
