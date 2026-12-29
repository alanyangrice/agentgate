# Dashboards and alerts

The gateway, the autoscaler and every model server each have a `/metrics` page: a list of numbers, read by a program. This piece adds the two programs that make those numbers useful, and the dashboards and alerts built on them.

- **Prometheus** asks every program for its `/metrics` page every five seconds and keeps the answers. A page shows a number as it is now. Prometheus is what turns that into "how did it change over the last hour". It also asks the alert questions.
- **Grafana** draws what Prometheus kept. It holds no numbers of its own.

A car makes the same split: the sensors report a value, the trip computer keeps the history, and the dashboard draws it. Take the trip computer away and the needle still moves, but "average over this trip" is gone.

Everything here runs on the fake model servers and costs nothing. The dollars on the dashboards are what real servers would have cost at the prices the autoscaler is given.

![The overview dashboard](monitoring-overview.png)

## Run it

It needs Docker.

| Command | What it does |
| --- | --- |
| `make dashboards-demo` | Starts two gateways, the front door, the autoscaler with fake servers in two pretend clouds, and load from a swarm, a person and a phone. Then Prometheus and Grafana. Leaves it all running until Ctrl-C, so every panel moves. Open http://localhost:3000 |
| `make dashboards` | Starts only Prometheus and Grafana, beside programs that are already running (`make run`). `make run` has no autoscaler, so the cost and autoscaler rows stay empty |
| `make dashboards-down` | Stops Prometheus and Grafana. What Prometheus collected is kept for next time |
| `make dashboards-test` | Checks the Prometheus config and holds each alert to its limit. Starts nothing but one short-lived container |
| `make dashboards-verify` | Runs everything on ports of its own for about three minutes and checks from outside that every panel draws something and that the alerts that can be staged in that time fire or go pending. Listed below |

Grafana asks for no sign-in and lets anyone who can open it change the dashboards. Both pages are published on `127.0.0.1` only, so that is this machine and nobody else. Do not publish those ports as they are.

The demo spends pretend money against a pretend cap of 2 dollars, which it reaches after about twenty minutes. Then it shows what the cap does: the autoscaler stops every server, requests wait and are refused, and the alerts say so. Start it again for a new bill, or set `DEMO_CAP=0` for no cap.

On a Mac or Windows the containers reach the programs through Docker Desktop's name for the machine, `host.docker.internal`. On Linux that does not reach a program that listens on `127.0.0.1`, as the autoscaler and the fake servers do, so there the containers share the machine's network (`deploy/monitoring/compose.linux.yaml`). `scripts/monitoring.sh` picks. Only the Linux way has been run: this was built in a Linux container.

## The overview dashboard

Five rows, each a question. Hover over a panel's title for what it shows in a sentence or two.

| Row | Panels |
| --- | --- |
| **1. Is it healthy?** | Requests a minute, by how they ended. The share that failed. Failed tries by model server, and the replies that were rescued by another server. Model servers by cloud and state. Which gateway carries the requests, how many gateways answer, whether Redis answers. The alerts that are firing or pending |
| **2. Is it fast?** | Time to the first word for half of the requests, for 19 in 20 and for 99 in 100 (p50, p95, p99), by source: laptop, phone, swarm. The wait in line by priority. The whole request. How many requests are in line and how long the longest has waited. Reply tokens a second |
| **3. Is it efficient?** | The share of prompt tokens found cached. Tokens read and written. Requests running on each server, and how full its slots and its memory are. Conversations moved to another server |
| **4. What does it cost?** | Dollars an hour now, spent today and this month. Spent against the cap, and how many hours are left at this rate. Each cloud by itself. What goes to idle servers. The cost of a million tokens |
| **5. What is the autoscaler doing?** | Servers wanted against servers on. One line per server showing when it was starting, ready, draining and stopped. The reasons for its decisions. How long a server takes to start. What the autoscaler sees, which clouds it is leaving alone, and whether it is still looking |

Why p50, p95 and p99 and not an average: an average of nine fast requests and one very slow one looks fine. The person who sent the slow one does not think so. p99 is the wait of the unluckiest 1 in 100, which with an agent that sends hundreds of requests is a wait it meets every few minutes.

## The model server dashboard

One row for each model server that is on. A server that is stopped leaves the list.

![The model server dashboard](monitoring-gpu.png)

| Panels | From | On fake servers |
| --- | --- | --- |
| GPU in use, GPU memory in use, power, temperature | NVIDIA's DCGM exporter beside the model server | Empty, and they say "needs a real GPU" |
| Requests running and waiting, cache memory held, tokens a second, requests pushed aside | The model server's own `/metrics`, under vLLM's names | Drawn. The fake server reports under the same names |

One panel is easy to misread. "Cache memory held by running requests" is vLLM's `vllm:kv_cache_usage_perc`. It counts the memory that requests running right now hold. A conversation that the server still remembers for its next turn is not counted, so the panel falls to 0 on an idle server although its memory is full of conversations. How full the memory is as the gateway sees it, which is what decides whether a request is let in, is "Memory reserved, by model server" on the overview.

## The alerts

They are Prometheus rules in `deploy/monitoring/rules/alerts.yml`. Each is a question asked every five seconds. One whose answer stays "yes" for as long as its "for" says is firing. Before that it is pending.

| Alert | Fires when | After | Why this limit |
| --- | --- | --- | --- |
| `WaitInLineHigh` | The slowest 1 in 100 requests of a person waited more than 5 s in line over five minutes. For the swarm, more than 60 s | 5 minutes, 10 for the swarm | A placeholder: how fast a person's question must start is open question 8 |
| `NoServerForWaitingRequests` | There is work and no model server is serving. Work is a request waiting in line, or requests refused because no server is on | 5 minutes | Longer than a server takes to start (about 3 minutes), so a normal start from zero does not fire it |
| `RequestStuckInLine` | Somebody has been in line for more than 2 minutes although a model server is serving | 2 minutes | Not asked for, and added: it is how a slot that is never given back looks from outside, and `WaitInLineHigh` cannot see it. A placeholder, well under the 5 minutes after which a coding agent gives up |
| `SpendPast50PercentOfCap`, `…75…`, `…90…` | The bill has passed that share of the spending cap | At once | The bill only grows, so there is nothing to wait out. One of the three shows at a time |
| `GPUIdle` | A model server has had nothing running or waiting and has written no token | 30 minutes | Twice the fifteen quiet minutes after which the autoscaler removes a server |
| `TargetDown` | A gateway or the autoscaler does not answer Prometheus | 1 minute | Not asked for, and added: every other alert reads their numbers, so a dead gateway would otherwise look like a quiet one |

Nothing sends an alert anywhere yet. They show on the overview dashboard and on Prometheus's `/alerts` page. Where they should go is open question 26.

**Work with no server shows in two ways.** With `admission.wait_for_server_seconds` set, a request that finds no server waits in line. Without it, which is the default in `config.example.yaml`, the request is refused at once with a 503 and nobody ever waits. An alert that only looked at the line would stay silent through a whole outage with the default settings. So the requests refused for want of a server (`outcome="no_servers"`) count as work too. The line is taken as the most seen within a minute, so that one reading of an empty line between two requests does not start the five minutes again.

**One failed reading does not restart an alert.** `GPUIdle` and the spending alerts take the last value seen within a minute or two, not only the value of this moment. A model server whose page could not be read once is still the same idle server.

`deploy/monitoring/rules/alerts_test.yml` holds each alert to its limit: a case just under it that must stay quiet, a case just over it that must fire, and for an alert that waits, the minute before it fires and the minute it does. `alerts_fine_test.yml` has the cases that need Prometheus's real pace of five seconds, such as a line read empty once between two requests. `make dashboards-test` runs both.

A limit on a wait is only as fine as the buckets the wait is counted in. The gateway counts waits in buckets that double (… 2.56 s, 5.12 s …), and Prometheus places the 1-in-100 wait inside a bucket by assuming the waits in it are spread evenly. So "more than 5 s" can be off by a second or so either way. To make it finer, add buckets near the limit once the limit is decided.

## The numbers the programs report

Added with this piece. The request counts, the three timings and the token counts were there before (`internal/metrics/metrics.go`).

| Program | Number | What it is |
| --- | --- | --- |
| Gateway | `gateway_waiting_requests`, `gateway_longest_wait_seconds` | The line now |
| | `gateway_servers{cloud,state}` | Model servers by cloud and state. A state with no server is reported as 0, so that an alert can read "none" |
| | `gateway_server_slots`, `gateway_server_slots_in_use`, `gateway_server_cache_tokens`, `gateway_server_tokens_reserved` | Each server's size and how much of it is taken |
| | `gateway_conversation_moves_total` | Requests given another server than their conversation's last one |
| | `gateway_ledger_reachable` | 1 while Redis answers, 0 while it does not, absent without Redis |
| Autoscaler | `gateway_autoscaler_spent_dollars_total`, `gateway_autoscaler_cloud_spent_dollars_total{cloud}` | The bill, in total and by cloud. Both outlast a restart |
| | `gateway_autoscaler_spending_cap_dollars`, `gateway_autoscaler_cloud_price_dollars_per_hour{cloud}` | The settings the cost panels need |
| | `gateway_autoscaler_server_state{server,cloud,state}` | 1 for the state each server is in |
| | `gateway_autoscaler_servers_wanted`, `…_servers_needed` | The last decision |
| | `gateway_autoscaler_looks_total{reason}` | Looks made, by the reason each decision gave. Counted, because a reason such as "grow" holds for one second and Prometheus looks every five |
| | `gateway_autoscaler_waiting_requests`, `…_active_agents`, `…_startup_seconds`, `…_cloud_closed{cloud}`, `…_failed_steps` | What it saw and how it is doing |
| | `gateway_autoscaler_acting`, `…_look_ok`, `…_last_look_timestamp_seconds` | Whether it is the one that acts, whether its last look could see, and when that was |
| Fake model server | `vllm:num_requests_running`, `vllm:num_requests_waiting`, `vllm:kv_cache_usage_perc`, `vllm:num_preemptions_total`, `vllm:prompt_tokens_total`, `vllm:prompt_tokens_cached_total`, `vllm:generation_tokens_total` | Its work, under the names vLLM v0.36.0 uses, so the same panels work on a real one |

But for the moves and the looks, the gateway's and the autoscaler's numbers in this table are not counted as things happen. They are read from the waiting line, the server list and the autoscaler's last look at the moment the page is asked for. So a dashboard and the debug pages (`/debug/admission`, `/debug/servers`, `/debug/autoscaler`) cannot disagree, and a server that is gone leaves the page.

## How Prometheus finds the model servers

Model servers come and go, so their addresses cannot be written into Prometheus's config. The gateway already knows every one of them from its heartbeats, and `GET /debug/targets` serves that list in the form Prometheus reads (its "HTTP service discovery"), with each server's name and cloud as labels. It needs a gateway key, like the other debug pages. Prometheus asks both gateways every five seconds, so the list survives one of them, and a server both name is collected once.

The key is `dev-laptop-key` from `config.example.yaml` unless `GATEWAY_KEY` is set when the containers are started. A real key goes in that variable and never in a file in git.

## The first real GPU

Three things, none of them needed before then.

1. **Run NVIDIA's DCGM exporter beside vLLM** on each GPU server, on its usual port 9400.
2. **Copy `deploy/monitoring/real-gpu/dcgm.yml` into `deploy/monitoring/scrape/`** and start Prometheus again. It finds the exporters through the same list of servers, on port 9400, so the hardware numbers get the same `server` and `cloud` labels and land in the same dashboard row.
3. **Check the names.** The panels read `DCGM_FI_DEV_GPU_UTIL_RATIO`, `DCGM_FI_DEV_FB_USED_BYTES`, `DCGM_FI_DEV_FB_CAPACITY_BYTES`, `DCGM_FI_DEV_BOARD_POWER_WATTS` and `DCGM_FI_DEV_GPU_TEMP_CELSIUS`, which are the names in dcgm-exporter 4.10.0. NVIDIA renamed its numbers on the way there (the older `DCGM_FI_DEV_GPU_UTIL` is a percentage and is gone), so an older exporter leaves the panels empty. Nothing here could check them against a real GPU.

vLLM itself reports more than the fake does: its own time to first token, time between tokens and time in its queue. The panels do not use them yet.

## Changing a dashboard

The dashboards are the JSON files in `deploy/monitoring/grafana/dashboards`, loaded when Grafana starts. Change one in the browser to try something. To keep the change, export it (Share, Export, as JSON) over the file and commit it. The files win when Grafana starts again.

A new panel needs a description, and a query that draws something on the fake servers: `make test` fails on the first, `make dashboards-verify` on the second.

## What `make dashboards-verify` checks

It starts the real programs on ports of their own, with a spending cap of 25 cents so that the whole life of a bill passes in two minutes, and checks from outside.

| Check | How |
| --- | --- |
| The Prometheus config is valid, and each alert is held to its limit | `promtool`, as in `make dashboards-test` |
| Prometheus reads both gateways and the autoscaler | Its own `up` number |
| Prometheus finds a model server the autoscaler started, and labels it with its name and cloud | One request to an empty house starts a server. Nothing names it in the config |
| A server with nothing to do makes `GPUIdle` pending | That server, before the load starts |
| A model server that breaks under load shows as failed tries and as replies rescued | One server is made to cut every reply after five tokens, then killed |
| `SpendPast50PercentOfCap`, 75 and 90 each fire as the bill passes them, one at a time | The bill of the fake servers against the 25 cents |
| At the cap every server is stopped, and `NoServerForWaitingRequests` goes pending | The swarm keeps asking |
| A killed gateway makes `TargetDown` pending | `kill -9` |
| Every panel of both dashboards draws something | Each query is asked through Grafana, as a browser asks it, over the time of the run. A panel with nothing to draw fails, but for the four GPU hardware panels, which must be empty, and the Redis panel when no `REDIS_URL` is set |
| Every number a panel or an alert reads is one a program reported | The names in the queries against the names Prometheus collected. A misspelt name draws an empty panel and never an error, so nothing else would notice |

The alerts that wait before they fire are seen pending here and not firing: nobody wants a check that takes half an hour. That they fire when their time is up, and not a minute sooner, is what the two rule test files hold.

Three alerts are not staged on the real programs at all: the two `WaitInLineHigh` and `RequestStuckInLine`. Each needs minutes of a line that is slow or stuck. They are held by made-up numbers in the rule tests only.

**What this check does not catch.** A wrong label value in a query that ends in `or vector(0)`, such as a misspelt `outcome`: the check of names holds metric names and not label values, and such a query always draws its 0. Every label value in the dashboards and the rules was read against the code once, by a reviewer, on 2026-12-29.

## Not built

- **Sending alerts anywhere.** Open question 26.
- **The Kubernetes chart.** `deploy/chart` does not start Prometheus or Grafana. On a cluster the usual way is an operator that is installed once for everything, and the chart would add the list of things to collect. Open question 25.
- **The front door has no `/metrics`.** Which gateway is in use is read from which one carries the requests.
- **Long history.** Prometheus keeps 90 days on this machine's disk. "Spent this month" is read from that history, so it is wrong after the disk is wiped. The autoscaler's bill file is the record the spending cap goes by, and it is not affected.
- **A Mac.** See "Run it".
