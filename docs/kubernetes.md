# Running on Kubernetes

This is phase 5, part A of the plan: the gateway, Redis and the fake model servers on a Kubernetes cluster on one machine. Nothing here costs money or touches a cloud. The finish line was that replacing the gateway with a new version drops no request, and `make k8s-verify` proves it on every pull request.

This page is written for someone who has not used Kubernetes. It says what each Kubernetes part is, what it does here, and which piece of this project it takes over. Just as much of it is about what Kubernetes does not take over, because that is where the design decisions are.

## Run it

You need Docker, [kind](https://kind.sigs.k8s.io), `kubectl`, `helm` and Go. On a Mac: Docker Desktop, then `brew install kind kubectl helm`.

| Command | What it does |
| --- | --- |
| `make k8s-up` | Makes a cluster, builds the programs, installs everything, and prints a `curl` to try. The gateway is on `http://127.0.0.1:8480` |
| `make k8s-verify` | The same, then checks it from outside: 20 checks, about six minutes. The list is [below](#what-make-k8s-verify-checks) |
| `make k8s-down` | Deletes the cluster |

Once it is up, these show what Kubernetes sees:

```sh
kubectl -n gateway get pods -w                 # every pod, and each change as it happens
kubectl -n gateway logs deployment/gateway -f  # the gateway's log
kubectl -n gateway rollout restart deployment/gateway   # replace the gateway, as a new version would
kubectl -n gateway describe pod <name>         # why a pod is not ready, or was restarted
helm -n gateway upgrade gateway deploy/chart --reuse-values --set keda.enabled=true   # let KEDA decide how many model servers run
```

`kind` runs a whole cluster inside one Docker container, which stands in for a machine. In a locked-down container that is not allowed to do everything a normal machine can, such as a Claude cloud session, use `KIND_CONFIG=deploy/kind-restricted.yaml make k8s-verify`. That file says what it switches off and why.

## The idea of Kubernetes in one paragraph

You do not tell Kubernetes what to do. You hand it a description of what should exist: "one gateway, built from this image, with this config; two model servers; one Redis with a disk". Kubernetes compares that with what is running and closes the gap, and it keeps doing that for ever. If a program crashes, the description still says "one gateway", so a new one is started. It is like a building manager with a staffing sheet: the sheet says two guards at the door, and whenever the manager counts fewer, they call one in. Nobody has to report that a guard went home.

The descriptions are the files in `deploy/chart/templates`. Until now `scripts/local.sh` did this job by starting three programs on a laptop, and when one of them died it stayed dead.

## The picture

```mermaid
flowchart LR
  client["curl, k6, OpenCode<br/>127.0.0.1:8480"]
  subgraph cluster["Kubernetes cluster (namespace: gateway)"]
    svc(["Service: gateway<br/>one address that stays"])
    gw["gateway pod<br/>(Deployment, 1 copy)"]
    hs(["headless Service: gateway-pods<br/>a list of every gateway pod"])
    fs1["fake model server pod"]
    fs2["fake model server pod"]
    redis[("redis-0<br/>(StatefulSet, with a disk)")]
    keda["KEDA<br/>(namespace: keda)"]
  end
  client --> svc --> gw
  gw -- "requests, to the pod it picked" --> fs1
  gw -- "requests" --> fs2
  fs1 -. "heartbeat, every second" .-> hs
  fs2 -. "heartbeat" .-> hs
  hs -.-> gw
  gw -- "slots in use" --> redis
  keda -. "reads /debug/admission" .-> svc
  keda -. "sets how many run" .-> fs1
```

## Each Kubernetes part, and what it replaces here

| Part | What it is, in plain words | What it does here | What it takes over from this project |
| --- | --- | --- | --- |
| **Pod** | One running copy of a program, with its own IP address. Pods are disposable: a replaced pod has a new name and a new address | One gateway, each fake model server, and Redis are a pod each | A process started by `scripts/local.sh` |
| **Deployment** | "Keep N copies of this pod running, and when the description changes, swap old for new in a controlled way" | The gateway (1 copy) and the fake model servers (2, or as many as KEDA says) | Starting the programs, and restarting one that died, which nothing did before |
| **Rolling update** | The controlled swap. Ours starts the new gateway first and removes the old one only when the new one is ready | Replacing the gateway with no moment without one | Nothing. The gateway could only be stopped and started before |
| **Service** | A name and address that stay the same while the pods behind them come and go. It hands each new connection to one pod that is ready | `gateway` is what clients and KEDA call. `redis` is what the gateway calls | A fixed `localhost:8080` |
| **Headless Service** | A Service with no address of its own. Looking up its name gives the list of every pod's address | `gateway-pods`: the model servers send their heartbeat to every address on the list | The `-register` flag's fixed address |
| **StatefulSet and its disk** | Like a Deployment, for a program that keeps data. The pod has a fixed name (`redis-0`) and its own disk, and a replacement gets the same disk back | Redis | `docker compose up redis` |
| **ConfigMap** | A file that Kubernetes puts inside the pod | The gateway's `config.yaml` | Copying the config file next to the program |
| **Secret** | The same for things that must not be shown, handed over as environment variables | The gateway keys and the model servers' key | The `key_env` variables you had to export yourself |
| **Readiness probe** | Kubernetes asks the pod "may I send you requests?" every second or two. While the answer is no, the Service leaves the pod out | A new gateway gets no client until it answers `/healthz`. A fake model server is not ready while it "loads its model" | Nothing in the gateway. See [below](#what-kubernetes-does-not-take-over) for why the heartbeat stays |
| **Liveness probe** | "Are you stuck?" A pod that stops answering is killed and started again | A gateway or model server that hangs is restarted | Nothing: a hung gateway used to stay hung |
| **Startup probe** | "Have you finished starting?" The other two probes wait for it | Gives a model server a minute to load before anyone calls it stuck | Nothing |
| **Requests and limits** | What a pod is promised, and the most it may take. Over the CPU limit it is slowed; over the memory limit it is killed | Every pod has both | Nothing. On a laptop one program could starve the rest |
| **The grace period** | What happens when a pod is told to go: the program is asked to stop (`SIGTERM`), and killed only if it is still there after the grace period. Kubernetes can also wait a moment before it asks (a `preStop` sleep), for programs that close their door the instant they are asked. The gateway does that waiting itself (`shutdown_handover`), so the chart has no `preStop` | The gateway gets 15 minutes to finish its replies. So does a model server | `kill` and hoping |
| **Namespace** | A folder for everything above, with its own names | `gateway` holds ours, `keda` holds KEDA | Nothing |
| **Helm chart** | The descriptions as templates, with one file of settings (`values.yaml`) | `deploy/chart`. One `helm upgrade --install` creates or changes everything | The flags and variables of `scripts/local.sh` |
| **KEDA** | An add-on that changes a Deployment's number of copies from numbers it reads somewhere. It can go down to zero | Changes the number of fake model servers from the gateway's waiting line | Either this or our own autoscaler (`docs/autoscaling.md`), never both. See [Scaling](#scaling-the-model-servers) |

### What Kubernetes does not take over

Kubernetes has its own answer to "which copies are alive" and "which copy gets this request". For a web shop those answers are fine. For this project they are not, and the reasons are the heart of the design.

- **Picking the model server stays with the gateway.** A Service picks any ready pod. The gateway picks the server that has this conversation cached and a free slot (design note 16). So there is deliberately no Service in front of the model servers. Each pod tells the gateway its own address and the gateway calls pods directly.
- **The heartbeat stays.** Kubernetes knows a pod is alive. The gateway needs more than that: how many slots, how much memory, and whether the server is starting, serving or draining (notes 15 and 22). It also needs it faster. The gateway drops a silent server after 3 seconds, and it has to, because requests are being sent there. Kubernetes takes longer to notice, and much longer when a whole machine disappears.
- **The waiting line stays.** Kubernetes has no idea that 14 requests are waiting, or whose turn it is.
- **Carrying on a cut-off reply stays.** When a model server dies in mid-reply, Kubernetes starts a new pod. It does nothing for the client whose reply stopped half-way. The gateway finishes that reply on another server (note 19). Both happen side by side, and one of the checks shows it.
- **The count of slots in Redis stays.** During a rolling update two gateways are alive for a while, and the shared count is what keeps them from overfilling a server (note 25).

A rule of thumb that came out of this: Kubernetes keeps programs running, and the gateway decides what the running programs do.

## Why there is one gateway pod

The usual Kubernetes answer for a program that must not go down is "run three copies behind a Service". That is right when a copy keeps nothing between requests. The gateway is a scheduler: the waiting line, whose turn it is, and what each server has cached are in its memory (note 24). Three copies behind a Service would be three lines, each fair only inside itself. Measured in the second-gateway work: 79% of prompt tokens found cached with one gateway in use, 64% with two.

So the Deployment keeps one gateway, and a rolling update starts the new one before it removes the old one. For the length of one hand-over two gateways are alive, and that is exactly the case the shared count in Redis was built for.

What one pod costs is in [What this does not do](#what-this-does-not-do), and the alternative that was weighed, the standby and front door of note 24 run as pods, is in open question 21.

## What happens when the gateway is replaced

This is the finish line of this phase, so here it is step by step. Run `kubectl -n gateway get pods -w` in one terminal and `kubectl -n gateway rollout restart deployment/gateway` in another to watch it.

1. **A new gateway pod starts**, beside the old one.
2. **The model servers find it.** The headless Service lists the new pod's address at once, before the pod is ready. Each model server looks that list up every second and starts sending the new address its heartbeat. Within a second or two the new gateway knows every server.
3. **The new pod becomes ready.** Kubernetes waits three seconds, asks `/healthz`, and adds the pod to the `gateway` Service. New connections now go to it.
4. **The old pod is marked for removal, taken out of the Service, and told to stop**, all at once. The news that it is leaving takes a moment to reach every part of the cluster, and a request sent in that moment still arrives at the old pod.
5. **The old gateway does not close its door.** It answers `/healthz` with 503, asks clients to open their next connection afresh (which leads them to the new pod), and keeps working: the replies it is writing, and every request in its waiting line. For five seconds, the handover, it also serves any new request that still reaches it. It still takes heartbeats, because without them it would forget its servers after three seconds and its waiting line would have nowhere to go.
6. **After the handover the old gateway takes no new connection.** A chat request on one would be refused with 503, and by now the cluster sends it none. An agent that was in the middle of a long reply is the exception: its connection was open all along, so its next request still arrives here, and is served.
7. **The old gateway leaves** when it has no chat request left. A reply that takes ten minutes holds it for ten minutes. At the limit (`shutdown_timeout`, set a little under the pod's 15 minutes) it gives up.

Steps 2, 5 to 7 and the server side of a removal did not work before this phase. The first measurement of a plain Deployment and Service, with 20 agents and a person sending requests through a restart:

| | Requests | Failed | Replies whole |
| --- | --- | --- | --- |
| Before: plain Deployment and Service | 583 | 456 (78%) | 22% |
| After the three changes below, five runs | 126 to 132 each | 0 | 100% |

(The "before" run counts more requests because a failed request returns at once and the agent asks again.)

What was wrong, and what changed in the programs:

1. **A heartbeat sent through an ordinary Service reaches one gateway.** A model server keeps one connection open, and a Service picks the pod once per connection. So every heartbeat went to the old gateway, the new one became ready knowing no servers, and it refused requests. Now a model server looks the gateway's name up each second and sends a heartbeat to every address behind it (`registry.Announce`).
2. **A gateway told to stop closed its door at once.** Heartbeats could no longer reach it, three seconds later it had dropped every server, and the requests in its line waited for nothing until it was killed. Now it keeps the door open until its requests are done, and stops letting new connections in after a short handover (`gateway.Stoppable`, the `shutdown_timeout` and `shutdown_handover` settings, design note 28).
3. **A fake model server told to stop just exited**, cutting its replies. Now it tells the gateway it is draining, finishes what it is writing, and then exits. A real vLLM server will need the same, as a preStop step that calls its drain.

## Scaling the model servers

KEDA reads two numbers from the gateway's `/debug/admission` every two seconds and sets the number of fake model server pods to

    servers with a reply running  +  requests waiting / slots per server

It may go down to zero. A request that arrives then waits in the gateway's line (`wait_for_server_seconds`, note 18), the line is no longer empty, KEDA starts a server, and the reply comes a few seconds late. On this cluster that took 6 to 8 seconds, 5 of which are the fake server's pretended loading time. A real GPU server takes minutes, which is what the wait of 240 seconds is for.

**Why not the queue length alone**, as the plan says? Because an empty line does not mean no servers are needed. With three agents on two servers nobody waits, so a rule that looks only at the line says "zero servers" and takes them away from under their replies. Measured with three agents and a person for 90 seconds, two slots per server:

| Rule | Servers it asked for | Pods started | Requests done | Agent's wait, average / 95th percentile | Person's wait, average |
| --- | --- | --- | --- | --- | --- |
| Line only: `waiting / 2` | 1, 2, 0, 1, 3, 0, 1, 3 | 8 | 154 | 2.8 s / 9.76 s | 1.08 s |
| Busy plus line: `busy + waiting / 2` | steady at 2 | 2 | 208 | 1.71 s / 1.75 s | 0.62 s |

No request failed under either, because a removed server drains first. The cost of the first rule is servers that are started and stopped over and over, and on GPUs every start is minutes of paid loading.

**KEDA or our own autoscaler?** Only one may decide the count at a time, or they undo each other's work. The chart has one switch, `keda.enabled`. With it on, the Deployment no longer states a number of copies. The two differ in what they know:

| | KEDA | Our autoscaler (`docs/autoscaling.md`) |
| --- | --- | --- |
| Decides from | Two numbers read every two seconds | The agents' conversations, forecast one startup ahead |
| Picks which server goes | No. Kubernetes picks, and it does not know which server is idle or whose cache is warm | Yes: it drains the one the gateway can best spare |
| Spending cap | No | Yes |
| Code to keep | A 60-line description | A program |

The plan compares them properly later. What this phase settles is that both can drive the same Deployment and that neither loses a request.

## What `make k8s-verify` checks

Every check looks from outside: HTTP to the gateway, and `kubectl` for what Kubernetes reports. The model servers write 20 tokens a second in these checks, so that a reply lasts long enough to be running when something is replaced.

| # | Scenario | What is done | What must be seen |
| --- | --- | --- | --- |
| 1 | The pieces find each other | Install the chart | The gateway answers on its Service, and lists both model server pods under their pod names |
| 2 | One request | A streamed request for 20 tokens | 20 tokens, each once, then `[DONE]` |
| 3 | Keys are in the Secret | A request with an unknown key; read the ConfigMap | 401, and no key in the ConfigMap |
| 4 | A config change reaches the gateway | Add a model name in the chart's settings | The gateway's pod is replaced by itself, and `/v1/models` shows the new name |
| 5 | Resource limits | Read each pod | Gateway, model server and Redis each state requests and limits |
| 6 | A model server that is still loading | Go from two to three servers | While loading: listed as `starting`, not ready, given no requests. Then ready and serving |
| 7 | The gateway crashes | `kill -9` its process inside the pod | Kubernetes restarts it (restart count up by one), it lists all three servers again, and a reply is whole. The seconds are printed |
| 8 | A model server is removed politely | `kubectl delete pod` on the server that is writing a reply | It shows as `draining`, the reply is whole, and it was not carried on by another server |
| 9 | A model server is killed in mid-reply | The same with `--grace-period=0 --force` | The client holds one whole reply, `/metrics` counts one reply carried on, and a replacement pod with a new name is serving |
| 10 | Redis is replaced | Write a marker, delete `redis-0` while a reply runs | The running reply and a new request are whole, and the marker is still there afterwards |
| 11 | A new gateway is ready only when it knows its servers | Replace the gateway, and ask the new pod directly at the moment Kubernetes first calls it ready | It lists all three model servers |
| 12 | An idle gateway is replaced | The same replacement, while one client asks 20 times a second for the list of models | None of 300 requests is refused or left without an answer, and the old pod leaves |
| 13 | **The gateway is replaced under load**, clients that keep their connections | 20 agents and a person for 30 seconds, `rollout restart` at second 8 | No request fails or hangs, every reply is whole, the pod is a new one, nothing is held afterwards, and the old pod leaves |
| 14 | The same, clients that connect anew for each request | As above with connection reuse off | The same |
| 15 | A reply longer than the old limit of 30 seconds | One reply of 40 seconds is running during check 14 | It arrives whole: 800 tokens, each once |
| 16 | Nobody is asking | Switch KEDA on and wait | Every model server pod is stopped, and the gateway lists none |
| 17 | A request arrives with no server running | One request | It waits, a server is started, and the reply is whole. The seconds are printed |
| 18 | A steady load with nobody waiting | Three agents and a person for 60 seconds | Once two servers run, there are never fewer than two, and no request fails |
| 19 | A burst | 20 agents for 30 seconds | Three servers, the maximum, never more, and no request fails while they are added |
| 20 | The load stops | Wait | Every model server pod is stopped again, and nothing is held |

The same three changes to the programs are also checked without Kubernetes, in `make verify`: a model server told to stop, a gateway told to stop with two replies running and one request waiting, which must also refuse a new request once its handover is over, and a second signal, which must end it at once.

### Broken on purpose

A check that cannot fail proves nothing. Each line below is one thing taken out of the chart, and the check that failed.

| Taken out of the chart | The check that failed |
| --- | --- |
| Heartbeats go through the ordinary Service (`-register=http://gateway:8080`) | 6: the gateway that check 4 had just started listed no model server |
| Gateways that are not ready are left off the heartbeat list (`publishNotReadyAddresses: false`) | 11: the new gateway was called ready while it listed 2 of the 3 model servers, which could only find it once it was ready. Before check 11 existed, 13: the old gateway lost its servers while it still had requests, and they hung |
| The old gateway takes no new connection from the moment it is told to stop (`handoverSeconds: 0.001`) | 12: a request to the idle gateway was refused |
| The old gateway gives up after one second (`shutdown_timeout: 1s`) | 13: replies were cut in the middle |
| No wait before a new gateway may be called ready (`initialDelaySeconds`) | 11: the new gateway was called ready while it listed 1 of the 3 model servers (2 of 3 in a second run) |
| KEDA looks at the line only | 18: there were never two servers |
| A model server is killed one second after it is told to stop | 8: the reply had to be carried on by another server |
| Redis without its disk | 10: the marker was gone after the pod was replaced |
| No checksum of the config on the gateway's pod | 4: the new model name never showed, because the pod was not replaced |
| No startup and readiness probes on the model server | 6: Kubernetes called it ready while it was still loading |
| The old gateway pod is removed before the new one starts (`maxSurge: 0`) | 12: a request to the idle gateway was refused, in three runs of three. Not caught in the first round. See below |

Two things came out of this that are worth knowing.

*The first round missed a real fault.* With not-ready gateways left off the heartbeat list, every check passed, and only 53 requests were done in a run that normally does 136. The rest hung, and k6 drops requests that are still running when its time is up without counting them as failed. Now a request that takes more than 25 seconds fails by itself, and the old pod must be gone soon after the load ends.

*The order of the swap was not caught in the first round.* The chart then paused for five seconds before it told the old gateway to stop (a `preStop` sleep). With the old pod removed first, nothing failed: Kubernetes keeps sending requests to a pod on its way out for as long as that pod says it is ready and no other is, and for those five seconds the old gateway had not been told anything, so it said ready, which was longer than the new one needs to start. That was luck with numbers. With a gateway made to take nine seconds before it is ready, removing the old pod first lost 4 and 5 of 400 requests, and starting the new one first lost none (two runs each).

Now the gateway does the waiting itself and is told at once. It says "not ready" from that moment, Kubernetes stops falling back on it after three failed checks, and with the old pod removed first there is a gap before the new one is ready: check 12 fails.

## What this does not do

- **A crash of the gateway still hurts.** Kubernetes has the gateway back in about six seconds. Requests sent in those seconds are refused, replies that were running are cut and not carried on (open question 18), and the first requests afterwards wait up to 15 seconds more, until the dead gateway's slots run out in Redis (open question 7). The standby and front door of note 24 would take the new requests in that gap. They are not in the chart, and open question 21 says why and what it would take.
- **Two replacements within seconds make some requests slow.** While an old gateway empties its line, requests at the new one wait for it. One replacement costs nothing visible. With two replacements ten seconds apart, 1 to 10 of about 135 requests waited more than 20 seconds (open question 21).
- **One machine.** kind is a single node, so nothing here shows what happens when a machine is lost. On a real cluster, Kubernetes by default waits five minutes before it moves the pods of a machine that went silent. That is the case a standby gateway on a second machine is for.
- **No real model.** The fake servers stand in for vLLM. A real server needs a GPU node, an image of several gigabytes, minutes to load, and a preStop step that drains it.
- **On a cloud cluster (part B) some things differ.** Images come from a registry and are not copied in. Clients reach the gateway through a load balancer and not a port on the node. Real keys come from the cloud's secret store. And the cluster's name lookups may be cached for up to 30 seconds, which would delay step 2 of the hand-over. kind does not cache them. That needs checking there before this is trusted.
- **KEDA reads one gateway.** With a standby gateway it would have to add up both.

## A question to test yourself

> Kubernetes already knows which pods are alive, through readiness probes, and already spreads requests over them, through Services. Why do the model servers in this project still send the gateway a heartbeat every second, and why is there no Service in front of them?

<details>
<summary>An answer</summary>

Three reasons, in the order an interviewer would hope for.

1. **The choice of server is not arbitrary.** A Service treats pods as interchangeable. These are not: one of them has this conversation in its cache and can start the reply ten times sooner. The program that knows that is the gateway, so the gateway must choose, and to choose it must know each pod by its own address.
2. **"Alive" is not enough.** A readiness probe is a yes or a no. The gateway needs slots, memory, and a state (starting, serving, draining), and it needs a draining server to say so itself before it leaves.
3. **Speed, and who pays for being wrong.** The gateway drops a silent server after three seconds, because every request sent to a dead server costs a client time. Kubernetes is slower by design, because its mistakes are expensive in a different way: moving every pod off a machine that only hiccuped.

The general lesson: use the platform's health checks for "should this program be restarted" and "should it get traffic at all", and keep your own signal for anything your scheduler decides on.

</details>
