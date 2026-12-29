# AgentGate

[![CI](https://github.com/alanyangrice/agentgate/actions/workflows/ci.yml/badge.svg)](https://github.com/alanyangrice/agentgate/actions/workflows/ci.yml)
[![Kubernetes](https://github.com/alanyangrice/agentgate/actions/workflows/k8s.yml/badge.svg)](https://github.com/alanyangrice/agentgate/actions/workflows/k8s.yml)
[![Dashboards](https://github.com/alanyangrice/agentgate/actions/workflows/dashboards.yml/badge.svg)](https://github.com/alanyangrice/agentgate/actions/workflows/dashboards.yml)

A gateway, written in Go, that lets a swarm of coding agents and a person share a small pool of GPU model servers through one OpenAI-compatible address. It decides whose request runs next, which server runs it, what happens when a server or a gateway dies in the middle of a reply, and how many servers should be on.

> **Where it stands.** The gateway, the autoscaler, Redis and the Kubernetes chart are the real programs. The model servers are fakes that stand in for [vLLM](https://github.com/vllm-project/vllm), and the clouds are two groups of those fakes with a stand-in for the network between them. No real GPU has served a request yet. Every number on this page was measured on the fake servers or on a simulator, and says which.

## The problem

Agents that write code are an odd kind of traffic, and a plain load balancer handles it badly.

- **A reply streams for minutes.** If its server dies half way, an agent working alone takes the cut-off reply as final and stops until a person types "continue".
- **Every turn repeats the whole conversation.** The server that read the earlier turns has them cached and only reads the new part. Any other server reads everything again.
- **A GPU server is paid for by the hour, takes minutes to start, and holds a fixed amount of conversation.** Too few servers and they push each other's conversations out of memory. Too many and most of the bill is for idle machines.
- **A person's quick question should not wait behind twenty agents.**

## How it fits together

```mermaid
flowchart LR
  agents["Coding agents"]
  person["A person"]
  fd["Front door<br/>beside each client"]
  subgraph gateways["Gateways"]
    g1["Gateway in use<br/>keys, waiting line,<br/>routing, failover"]
    g2["Gateway standing by"]
  end
  redis[("Redis<br/>slots in use,<br/>dead letters")]
  subgraph cloudA["Cloud A"]
    s1["Model server"]
    s2["Model server"]
  end
  subgraph cloudB["Cloud B"]
    s3["Model server"]
  end
  scaler["Autoscaler<br/>forecast, spending cap"]

  agents --> fd
  person --> fd
  fd --> g1
  fd -. "if the first is down" .-> g2
  g1 <--> redis
  g2 <--> redis
  g1 --> s1
  g1 --> s2
  g1 --> s3
  cloudA -. "heartbeats" .-> gateways
  cloudB -. "heartbeats" .-> gateways
  g1 -. "reports the load" .-> scaler
  scaler -- "starts and stops" --> cloudA
  scaler -- "starts and stops" --> cloudB
```

One request: the gateway turns the key into a source, estimates the prompt's tokens, and puts the request in the waiting line. The line gives it one slot on one named server. The gateway forwards the request as the bytes it received and passes each piece of the reply on as it arrives. If the server fails, the request goes back in the line and the reply is carried on elsewhere. [docs/design.md](docs/design.md) walks through it and gives the reason for each choice, in 32 numbered notes.

## What it does

**Who goes next (admission and fairness)**

- One gateway key per source (laptop, phone, swarm), each mapped to a priority.
- A request is admitted by tokens as well as by slots, so a server is never promised more conversation than it can hold.
- People go before background work, sources take turns so that a swarm of twenty counts as one, a small request gets a short head start, and a background request that has waited long enough is promoted so that it is never starved. One slot is kept back for people.
- A client that disconnects stops generation on the model server and frees its slot.

**Which server (routing)**

- Each request goes to the server expected to start its reply soonest: the wait for a slot, plus the time to read what that server has not already cached. An agent's next turn goes back to the server that read the earlier ones.
- When servers are level, a hash of the conversation picks one (rendezvous hashing), so any gateway picks the same server, also after a restart.
- A server in another cloud is further away. That delay is counted only for requests short enough for it to matter.

**When a model server fails**

- Model servers register themselves and send a heartbeat every second that says whether they are starting, serving or draining. One that goes silent is dropped, and one that comes back is listed again.
- A failure before any of the reply reached the client is retried on another server, with backoff. The client sees one normal reply.
- A server that fails, dies or goes silent in mid-reply is hidden from the client too. Another server is asked to write on from the part the client already has, and the client gets one whole reply. A tool call is sent whole or not at all. If the reply cannot be finished, the client gets a clear error and never a hung request.
- A server that keeps failing is set aside for a while and then tried with a single request (a circuit breaker).

**When a gateway fails, or is upgraded**

- Two gateways run. One takes the requests and the other stands by ([design note 24](docs/design.md) says why).
- The front door is a small program beside each client that sends each request to the first healthy gateway. When a gateway dies, the requests it had not begun to answer move to the other with no error.
- The two gateways share one thing, the count of slots in use, through Redis. Taking a slot is one Lua script. A gateway's entries are a lease that runs out, so a crashed gateway's slots free themselves. If Redis goes down, each gateway carries on from its own count.
- A gateway or model server that is told to stop finishes the requests it has first, so a planned restart costs no client an error.

**How many servers (autoscaling)**

- The autoscaler adds up every active agent's conversation at the size it will have reached by the time a new server could be ready, and keeps enough servers on to hold them. With nobody working it goes to zero.
- Growing is immediate. Shrinking waits for a whole quiet period, removes one server at a time, and drains it first.
- A spending cap that outlasts a restart. At the cap the answer is zero servers.
- With two clouds, the next server starts in the cheapest cloud that has a machine, moves back when the cheaper cloud has machines again, and one cap covers both. If the link between the clouds breaks, the requests on the far servers move to the near ones, and the far servers are stopped by the autoscaler and turn themselves off.

**Running it**

- One Helm chart runs the gateway, Redis and the model servers on Kubernetes. The gateway is replaced under load without dropping a request, and KEDA can scale the model servers to zero and back ([docs/kubernetes.md](docs/kubernetes.md)).
- Prometheus metrics from the first request: queue wait, time to first token, tokens, outcomes. `/debug/admission` shows the line as it is now.
- Two Grafana dashboards on those numbers, with Prometheus beside the programs: whether it is healthy, fast and efficient, what it costs, what the autoscaler is doing, and each model server by itself. Nine alerts, among them a wait that is too long, a request stuck in line, work with no server on, the bill at 50, 75 and 90% of the cap, and a server that is paid for with nothing to do ([docs/monitoring.md](docs/monitoring.md)). The panels for a GPU's own numbers stay empty until there is a real one.

## What was measured

None of this ran on a GPU. The reading speed, the startup time and the memory of a server are estimates, so the tables rank the choices against each other. They do not predict a bill.

**Routing by what each server has cached** (20 agents, `make load` with four small fake servers; [design note 16](docs/design.md))

| Rule | Prompt tokens found cached | Time to first token |
| --- | --- | --- |
| Least loaded server, cache ignored | 44% | 406 ms |
| Hash of the conversation only | 53% | 389 ms |
| **Soonest to start the reply** (built) | **80%** | **337 ms** |

About 81% is the most that can be reached on this load, because the first turn of a conversation is never cached.

**Scaling rules** (a simulator, ten loads, thirty hours of load for each rule, five seeds, `make scale`; [docs/autoscaling.md](docs/autoscaling.md))

| Rule | Cost | A swarm request takes | Tokens read again |
| --- | --- | --- | --- |
| One server always on | $100.80 | 38.0 s | 1,174M |
| Three servers always on | $302.40 | 18.3 s | 0M |
| Start a server when a request has waited 3 s | $90.60 | 20.6 s | 69M |
| **Forecast** (built) | **$92.92** | **19.8 s** | **7M** |
| Forecast, with one spare always warm | $151.71 | 19.7 s | 1M |

The forecast comes within 1.5 seconds of three servers always on, for under a third of the cost. It was chosen over the reacting rule by a small margin, and the note says so. A permanent warm spare costs 63% more and makes requests under 1% faster.

![What each scaling rule costs, against how long a swarm request takes](docs/autoscaling-cost.svg)

**Is the simulator right?** `make scale-real` plays the same load, request for request, against the simulator and against the real gateway, autoscaler and fake servers. The same servers start within a second of each other, the cost is within 3%, and the time requests take is within 2%. Given a wrong picture on purpose (a slower start, twice the memory, another rule), the comparison fails.

**A second cloud** (the simulator again). When the cheaper cloud has no machine for 30 minutes, one cloud alone leaves a person waiting 188 seconds for a first token. With a second cloud it is 16 seconds, for $41 more over the run, and nothing extra while the first cloud has machines.

**Nothing left running** (`make soak`, the real programs). The autoscaler, the gateway and the servers are killed with `kill -9` at random under load, and the servers are counted from outside, the way a bill counts machines. In 25 minutes the autoscaler was killed 201 times, a server 121 times and the gateway 90 times. Never more than the three servers allowed were on, and none was left running with nobody to stop it. A later run also froze servers, as a machine that hangs and is still paid for, with the same result.

**Every order of events** (`make model`). The rules by which two gateways share slots through Redis are written in about 300 lines of TLA+ and checked in every order the steps can happen in: 1,188,487 states, with gateways crashing and restarting. The model found a case that no test had reached, and six mistakes put in on purpose are each caught.

## How it is checked

- **By running the real programs.** `make verify` starts them and checks from outside with `curl`, including killing a model server in mid-reply and killing the gateway in use. `go test ./test/failure -v` kills, freezes and stops them under load.
- **Every waiting line passes one test suite**, written against the interface only: the line with Redis, without it, and with a Redis that can never be reached.
- **A check must be able to fail.** A new test or verify check is run once against the behaviour broken on purpose, to see that it fails.
- **Failures are predicted before they are run.** [docs/failures/predictions.md](docs/failures/predictions.md) has 22 scenarios to answer first. What happened is in a second file, so that it is not read by accident.
- **A dashboard is checked like a program.** `make dashboards-verify` runs the real programs with Prometheus and Grafana beside them, asks every panel's question through Grafana and fails on a panel with nothing to draw, and makes the alerts that can be staged in three minutes fire or go pending. Each alert is also held just under and just over its limit.
- **GitHub runs all of it** on every pull request: lint, tests with the race detector, `make verify`, the load test, the TLA+ model, the chart on a Kubernetes cluster, and the dashboards.
- **Choices are written down with their evidence.** [docs/open-questions.md](docs/open-questions.md) has each open design question, what was chosen, what was measured and what the alternatives were.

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

## Commands

| Command | What it does |
| --- | --- |
| `make test` | Unit and end-to-end tests with the race detector |
| `make verify` | Starts the real programs, then checks them from outside with `curl`, including killing a model server mid-reply and killing the gateway in use |
| `make load` | Starts the real programs and runs a k6 load test against them: 20 agents and one person. The first run builds k6, which takes a minute or two. `scripts/local.sh` lists the settings that give it another shape, for comparing routing settings |
| `make scale` | Plays ten simulated loads against each scaling rule and prints what each cost and how long requests took, and then the same loads with servers in two clouds. Starts nothing |
| `make scale-real` | Plays two loads against the simulator and against the real gateway, autoscaler and fake servers, request for request, and fails where the two differ. Takes six minutes |
| `make soak` | Kills the autoscaler, the gateway and servers at random under load and counts the servers from outside. Fails if one is left running with nobody to stop it. Eight minutes, or `SOAK=1h make soak` |
| `make lint` | Formatting, `go vet` and golangci-lint |
| `make check` | Lint, tests, `make verify` and `make load` |
| `make model` | Checks the model of two gateways sharing slots, in every order of events. Needs Java, and downloads the TLA+ checker once. About half a minute |
| `make k8s-verify` | Runs the gateway, Redis and the fake model servers on a Kubernetes cluster on this machine and checks them from outside: probes, config, a pod killed, the gateway replaced under load, KEDA scaling the servers. Needs Docker, kind, kubectl and helm. About six minutes. `make k8s-up` leaves it running, `make k8s-down` deletes it |
| `make dashboards-demo` | Starts everything with an autoscaler and load, and Prometheus and Grafana beside it, until Ctrl-C. The dashboards are at http://localhost:3000. Needs Docker. `make dashboards` starts only the two beside `make run`, `make dashboards-down` stops them |
| `make dashboards-verify` | Runs the same for three minutes on ports of its own and checks from outside that every panel draws something and that the alerts it can stage fire or go pending. `make dashboards-test` checks only the alert rules, in a few seconds |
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
| `test/scale` | The simulator against the real programs (`make scale-real`), and the long run with everything killed (`make soak`) |
| `test/load` | The k6 load test |
| `formal` | The TLA+ model of two gateways sharing slots (`make model`) |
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
| `docs/open-questions.md` | Design questions: what was chosen, the evidence, and what is still open |
| `docs/failures` | Failure scenarios to predict before running them, and what was observed |
| `docs/index.html`, `docs/fonts` | The one-page website and its two typefaces, served by GitHub Pages from the `docs` folder at https://alanyangrice.github.io/agentgate/ |

The project name appears only in the Go module path and the docs. The programs, environment variables and metric names say "gateway", so a rename stays small.

## Not built yet

- **A real GPU.** A real vLLM server behind the gateway, the reading speed and memory measured on it, and a real model writing on from a partial reply.
- **Real clouds.** Starting and stopping machines in AWS and Azure. Today a "cloud" is a group of fake servers on one machine.
- **A real agent as the client.** The gateway has been driven by `curl`, the tests and k6, not yet by OpenCode.
- **Where an alert goes.** The alerts show in Prometheus and on the dashboard. Nothing sends one to a phone yet.

[docs/design.md](docs/design.md) lists the smaller gaps under "What the skeleton does not do".
