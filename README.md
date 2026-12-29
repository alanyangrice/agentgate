# AgentGate

A gateway that lets several coding agents share a small cluster of GPU model servers through one OpenAI-compatible address. It queues requests, sends each one to a server with room for it, and streams the reply back.

This is phase 1 of the project plan: everything runs on a laptop against fake model servers, with no GPU and no cloud spending.

## What works today

This is the skeleton. One request can travel the whole path, and the seams where the rest plugs in are fixed.

- `POST /v1/chat/completions`, streamed or whole, passed through to a model server.
- One gateway key per source (laptop, phone, swarm), each mapped to a priority.
- A waiting line that admits by tokens and by slots. Interactive sources go first, sources take turns, and one slot is kept free for interactive requests.
- With a Redis address in the config, slots are recorded in Redis: a crashed gateway's slots free themselves, and dead letters are kept in a Redis Stream. If Redis goes down, the gateway keeps serving from its own counts.
- A client that disconnects stops generation on the model server and frees its slot.
- A model server that fails before any of its reply reached the client is retried on another server, with backoff. The client sees one normal reply.
- A model server that fails, dies or goes silent mid-reply is hidden from the client too: another server is asked to write on from the part the client already has, and the client gets one whole reply. A tool call is never sent in part. If the reply cannot be finished, the client gets a clear error, never a hung request. Proven on the fake model servers only, not yet on a real model.
- A model server that keeps failing is set aside for a while, and tried again with one request (a circuit breaker).
- Model servers register themselves with the gateway and send a heartbeat every second that says whether they are starting, serving or draining. One that goes silent is dropped from the list, and one that comes back is listed again. A draining server gets no new requests and finishes the replies it is writing.
- Each request goes to the server expected to start its reply soonest: the wait for a slot, plus the time to read what that server has not already cached. An agent's next turn goes back to the server that read the earlier ones.
- Two gateways, so that no single machine can stop the agents. One takes the requests and the other stands by. A small program beside each client, the front door, sends each request to the first healthy gateway. When a gateway dies, the requests it had not begun to answer move to the other with no error, and a planned restart costs no client anything.
- Model servers in two clouds behind one gateway. Routing counts a far server's extra network delay for the requests short enough for it to matter. The autoscaler starts the next server in the cheapest cloud that has a machine, moves it back when the cheaper cloud has machines again, and holds both clouds to one spending cap that outlasts a restart. If the link between the clouds breaks, the requests on the far servers move to the near ones, and the far servers are stopped by the autoscaler and turn themselves off. Proven on two groups of fake servers and a stand-in for the link, not on real clouds.
- A model of how two gateways share slots through Redis, checked in every order of events (TLA+).
- Prometheus metrics from the first request: queue wait, time to first token, tokens, outcomes.
- Dashboards and alerts on those numbers, with Prometheus and Grafana: whether it is healthy, fast and efficient, what it costs, what the autoscaler is doing, and each model server by itself. Every panel is checked to draw something on the real programs, and every alert is held to its limit ([docs/monitoring.md](docs/monitoring.md)). The panels for a GPU's own numbers stay empty until there is a real one.
- A fake model server whose speed, reply length, memory and failures can be changed while it runs.
- A k6 load test, and tests that kill the real programs in mid-request.
- A gateway or a fake model server that is told to stop finishes the requests it has first. With that, the whole thing runs on a local Kubernetes cluster from one Helm chart, the gateway can be replaced under load without dropping a request, and KEDA can scale the model servers down to zero and back ([docs/kubernetes.md](docs/kubernetes.md)).

[docs/design.md](docs/design.md) lists what is not built yet and where each piece plugs in.

## Try it

You need Go 1.27 or newer and `curl`.

```sh
make run
```

That starts two gateways on ports 8080 and 8081, the front door for both on port 8082, and two fake model servers. In another terminal:

```sh
curl -N http://localhost:8082/v1/chat/completions \
  -H "Authorization: Bearer dev-laptop-key" \
  -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}'
```

`curl -s localhost:8082/frontdoor/status` says which gateway is in use. Kill that gateway and ask again. A gateway can also be used directly, on its own port.

The keys in `config.example.yaml` are for local use only. For real keys, copy the file to `config.yaml`, which git ignores, and point each source's `key_env` at an environment variable.

## Check it

| Command | What it does |
| --- | --- |
| `make test` | Unit and end-to-end tests with the race detector |
| `make verify` | Starts the real programs, then checks them from outside with `curl`, including killing a model server mid-reply and killing the gateway in use |
| `make load` | Starts the real programs and runs a k6 load test against them: 20 agents and one person. The first run builds k6, which takes a minute or two. `scripts/local.sh` lists the settings that give it another shape, for comparing routing settings |
| `make scale` | Plays ten simulated loads against each scaling rule and prints what each cost and how long requests took, and then the same loads with servers in two clouds. Starts nothing |
| `make scale-real` | Plays two loads against the simulator and against the real gateway, autoscaler and fake servers, request for request, and fails where the two differ. Takes six minutes |
| `make soak` | Kills the autoscaler, the gateway and servers at random under load and counts the servers from outside. Fails if one is left running with nobody to stop it. Eight minutes, or `SOAK=1h make soak` |
| `make lint` | Formatting, `go vet` and golangci-lint |
| `make check` | All of the above, as CI runs them |
| `make model` | Checks the model of two gateways sharing slots, in every order of events. Needs Java, and downloads the TLA+ checker once. About half a minute |
| `make k8s-verify` | Runs the gateway, Redis and the fake model servers on a Kubernetes cluster on this machine and checks them from outside: probes, config, a pod killed, the gateway replaced under load, KEDA scaling the servers. Needs Docker, kind, kubectl and helm. About six minutes. `make k8s-up` leaves it running, `make k8s-down` deletes it |
| `make dashboards-demo` | Starts everything with an autoscaler and load, and Prometheus and Grafana beside it, until Ctrl-C. The dashboards are at http://localhost:3000. Needs Docker. `make dashboards` starts only the two beside `make run`, `make dashboards-down` stops them |
| `make dashboards-verify` | Runs the same for three minutes on ports of its own and checks from outside that every panel draws something and every alert goes off. `make dashboards-test` checks only the alert rules, in a few seconds |
| `make redis` then `make test-redis` | Also runs the tests that need a real Redis (needs Docker) |
| `make redis` then `make verify-redis` | `make verify` through the Redis-backed waiting line, plus a gateway killed with `kill -9` |

## Where things are

| Path | What it holds |
| --- | --- |
| `cmd/gateway`, `cmd/fakeserver` | The gateway and the fake model server |
| `cmd/frontdoor` | The program a client runs when there are two gateways |
| `cmd/autoscaler` | Starts and stops fake model servers to follow the load, from the gateways' counts. With `-cloud` given more than once the servers are in several clouds, each with its own price, and the next one starts in the cheapest that has a machine |
| `cmd/scalesim` | Compares scaling rules on simulated load (`make scale`) |
| `cmd/link` | Stands in for the network between two clouds: it holds what passes for a set time, and can be cut |
| `internal/gateway` | The gateway's HTTP handlers and the path of one request |
| `internal/frontdoor` | Which gateway a request goes to, and what a client sees when a gateway dies |
| `internal/admission` | The waiting line: its interface, the line and its ordering rule, the Redis store, and the test suite every version must pass |
| `internal/fakeserver` | The stand-in for a vLLM model server |
| `internal/autoscale` | How many model servers should run: the decision as plain functions, a simulator to try rules on, and the loop, pool and claim that carry it out |
| `internal/openai` | The part of the OpenAI chat API both sides agree on |
| `internal/core`, `internal/registry`, `internal/auth`, `internal/config`, `internal/tokens`, `internal/metrics` | Shared types, the server list, keys, config, token estimates, metric names |
| `test/e2e` | Tests of the gateway and fake servers together over real HTTP |
| `test/failure` | Tests that kill, freeze and stop the real programs in mid-request |
| `formal` | The TLA+ model of two gateways sharing slots (`make model`) |
| `test/load` | The k6 load test |
| `scripts/local.sh` | `make run`, `make verify` and `make load` |
| `scripts/model.sh` | `make model` |
| `deploy` | The Helm chart, the image and the cluster config for running on Kubernetes |
| `scripts/k8s.sh` | `make k8s-up`, `make k8s-verify` and `make k8s-down` |
| `deploy/monitoring` | The Prometheus config and alert rules, and the Grafana dashboards |
| `scripts/monitoring.sh` | The `make dashboards` targets |
| `test/monitoring` | Tests that hold the dashboards and alert rules to what they promise |
| `docs/design.md` | How a request flows, the design choices, and who owns what |
| `docs/autoscaling.md` | The scaling decision, the rules that were compared and what was measured |
| `docs/kubernetes.md` | What each Kubernetes part does here and what it replaces, how the gateway is replaced without dropping a request, and what `make k8s-verify` checks |
| `docs/monitoring.md` | What Prometheus and Grafana do here, every panel and alert, and what `make dashboards-verify` checks |
| `docs/open-questions.md` | Design decisions that are still open |
| `docs/failures` | Failure scenarios to predict before running them, and what was observed |

The project name appears only in the Go module path and the docs. The programs, environment variables and metric names say "gateway", so a rename stays small.
