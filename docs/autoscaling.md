# Autoscaling

The autoscaler decides how many model servers run: none when nobody is working, up to three when the agents need them. This note covers the decision, the simulator that was used to choose it, and the program that carries it out on the fake model servers.

The measurements here ran on a model of the system, not on a GPU. The last section says what that means for the numbers. The program itself has only ever started fake servers on one machine. Nothing in it creates a real one.

## The decision in one page

One step has three parts, and each is a function with no clock, network or randomness in it (`internal/autoscale`).

1. **A rule says how many servers the load needs.** It sees only what a gateway can count: requests running and waiting, the longest wait, and every active conversation with its size and how fast it grows.
2. **`Decide` holds the rule to the limits.** These are the same for every rule:
   - Never more than `max_servers`, and never more than three whatever the config says. Never fewer than `min_servers`.
   - At the spending cap the answer is zero servers, which beats `min_servers`. The cap is checked first, because the money spent is known even when the gateway's counts are not.
   - Counts that are missing or old change nothing else. A rule fed zeros would ask for no servers, so "I cannot see" must not look like "nothing is happening". After a gap, a full quiet period of good counts has to pass again before anything is removed.
   - Growing is immediate. Shrinking waits until the rule has asked for fewer at every look for a whole quiet period, removes one server at a time, and waits for that server to finish draining before the next. This is the rule Kubernetes uses to stop a deployment being scaled down and up in turns.
3. **`Reconcile` names the steps.** It compares the number wanted with the servers as they are now and never remembers what it did before, so a step that was lost is simply asked for again, and two autoscalers that both act do the same thing. A draining server is resumed before a stopped one is started. A server still starting is stopped before a ready one is drained. The ready server that holds the fewest conversations is the one drained. A drained server is stopped when its last reply ends, or after the drain deadline.

A server is one of `Stopped`, `Starting`, `Ready` or `Draining`, and `State.CanBecome` lists the seven moves between them that exist. Servers are stopped and started, never created or deleted, which is the idea behind EC2 warm pools: a stopped machine costs its disk only.

## The rules that were compared

| Rule | What it does |
| --- | --- |
| always 1, always 3 | Never scale. The cheap end and the fast end of the scale |
| react, 30 s limit | Starts a server when a request has waited 30 seconds. Removes one when what is running would half fill one fewer |
| react, 3 s limit | The same with the shortest wait limit the dial has. This is the reacting rule at its best |
| react, 3 s, short quiet | The same, letting a server go after 5 quiet minutes and not 15. See "a fair comparison" below |
| **forecast** (the default) | Adds up every active agent's conversation at the size it will have reached by the time a new server could be ready, and asks for enough servers to hold them at 90% full. An agent that is quiet because it is running a tool still counts for ten minutes. Starts a server anyway if a request has waited too long |
| forecast with a spare | The forecast plus one. This is "always have one warmed up" in its plain form |
| forecast, never below 1 | The forecast with `min_servers: 1` |
| what-if | Redshift's rule. For one, two and three servers it estimates the time a request would take (reply, wait when overloaded, rereading when the conversations do not fit) and picks the lowest `time × cost^weight`, with the weight from the dial: 2.25 at cheapest, 1.25 in the middle, 0.25 at fastest |
| what-if, fastest | The same with the dial at fastest, where it does best |

The forecast and the what-if rule both look further ahead before they let a server go: by the startup time plus the quiet period. A server that will be needed again that soon costs more to stop and start than to keep.

**A fair comparison.** The forecast keeps a server for 15 minutes after the last request: an agent counts as active for 10 minutes, and then the quiet period of 5 runs. The what-if rule counts agents the same way. A reacting rule sees only requests, so with a quiet period of 5 minutes it lets a server go after 5. That is a difference in patience and not in the rule, so the reacting rules above are given a quiet period of 15 minutes, and one row shows the short one. Each rival is also shown at the dial position where it does best.

## What was measured

`make scale` plays ten loads against every rule and prints one table per load. A load is a set of agents with a fixed amount of work, so a rule that makes agents wait finishes later and pays for the longer run. The whole comparison, thirty hours of load for each rule and seed, runs in a few seconds.

The ten loads: a steady swarm of twenty agents with a person asking questions; a slow ramp; a burst with nothing running; a burst on a busy server; work that stops for five minutes and comes back; every agent quiet for 13 minutes while a long tool runs, twice; four agents that one server holds easily; one question every half hour; an eight-hour day with questions, a swarm and more questions; and a swarm that ends all at once.

All ten together, averaged over five seeds, three minutes to start a server, the dial at balanced unless the row says otherwise:

| Rule | Cost | A swarm request takes | Tokens read again | A person's first token | Starts |
| --- | --- | --- | --- | --- | --- |
| always 1 | $100.80 | 38.0 s | 1,174M | 1.2 s | 0 |
| always 3 | $302.40 | 18.3 s | 0M | 0.9 s | 0 |
| react, 30 s limit | $82.85 | 28.4 s | 560M | 16.1 s | 24 |
| react, 3 s limit | $90.60 | 20.6 s | 69M | 16.1 s | 27 |
| react, 3 s, short quiet | $73.16 | 21.1 s | 81M | 34.7 s | 44 |
| **forecast** | **$92.92** | **19.8 s** | **7M** | **16.1 s** | **28** |
| forecast with a spare | $151.71 | 19.7 s | 1M | 16.1 s | 46 |
| forecast, never below 1 | $133.54 | 19.5 s | 8M | 1.4 s | 19 |
| what-if | $79.87 | 25.4 s | 399M | 16.2 s | 40 |
| what-if, fastest | $87.60 | 20.7 s | 78M | 16.2 s | 35 |

No rule cut a reply, left a request unfinished, or left a server on after the work was over.

The same numbers as a picture, with each rule that has a dial drawn at all five settings. It is the plan's cost-versus-wait chart. The time is the whole time a swarm request takes and not only its wait in line, because a server that is too full makes requests slower by reading conversations again before anyone waits. `go run ./cmd/scalesim -chart docs/autoscaling-cost.svg` draws it again.

![What each scaling rule costs, against how long a swarm request takes](autoscaling-cost.svg)

Read from the bottom left. The what-if rule and the reacting rule trade cost for time along their dials and end close together, near $88 to $91 and 20.6 s. The forecast starts where they end and its dial buys nothing more: from cheapest to fastest it costs $92 to $112 and a request takes 19.8 or 19.9 s at every setting. Keeping a spare, or never going below one server, moves the point to the right and not down. The dashed line is every server always on, 18.3 s: every rule at its fastest is within 2.5 s of the best time there is.

The points are means of five seeds, and the seeds differ by more than the rules do at the bottom of the picture: the forecast at balanced runs from $92.35 to $93.51 and 19.5 to 20.1 s, the reacting rule at fastest from $90.06 to $91.40 and 20.3 to 20.8 s. The order holds seed by seed all the same. In each of the five the forecast is 0.6 to 0.8 s faster than the reacting rule and costs $1.67 to $2.89 more.

What the numbers say:

- **The forecast is the default, by a small margin.** Against the best reacting rule it is 4% faster for 3% more money, and it reads a tenth of the tokens twice. Against Redshift's rule at its fastest it is 4% faster for 6% more. None of the three is better than another on both cost and time, so this is a choice of where to sit, and a reacting rule with a 3-second limit would be a defensible default too. The forecast was taken for the three reasons that follow.
- **It is never slower on any load, and ahead where the load changes slowly.** The table by load is below. On the slow ramp it starts the second server before memory fills (18.6 s against 20.5 s, for 2% more). When every agent pauses for a tool it is 6% faster for 8% more. On five loads the two are level. On the burst on a busy server it starts a third server, which costs 22% more and makes requests 9% faster.
- **It does not need anyone to slow down first.** A server whose memory is full does not make anyone wait. It lets go of the conversation used longest ago, and that agent's next request is read again from the start. So requests get slower before a line forms, and a rule that watches the line acts after the rereading has begun: 69M tokens read twice against 7M.
- **It is right when memory is not what runs out.** With servers that hold twice as much (4 million tokens), one server holds all twenty agents and a second is never needed. The forecast sees that and costs $65.13. The reacting rule still starts a second server whenever someone waits 3 seconds for a slot, and costs $78.60 for the same 19.8 s.
- **A permanent warm spare is not worth it.** It costs 63% more than the forecast and requests are under 1% faster. The forecast already starts the next server before it is needed. What a spare cannot fix is a burst that arrives all at once, because three minutes later the burst is over.
- **Redshift's formula does about as well as reacting, and its dial is the only one that works.** From cheapest to fastest it goes from $74.16 and 35.2 s to $87.60 and 20.7 s, a real trade at every step. The forecast's dial moves the cost from $92.05 to $112.48 and the time not at all. What is kept from Redshift is the shape: forecast the load, look ahead by the time new capacity takes, one dial between cost and speed, and choose between rules by replaying load. If the dial matters to Alan more than the last 4% of speed, the what-if rule is the one to take.
- **Starting from zero is the one cost no rule removes.** The first request after a quiet spell waits a whole startup: 182 seconds. Keeping one server on always costs 44% more over these loads and takes a person's first token from 16.1 s to 1.4 s. That is open question 13.

**Against one server left on.** While a swarm is working, scaling is faster and not cheaper. On the seven loads that are a swarm from start to finish, the forecast costs 13% more than one server left on ($57.10 against $50.40), and a request takes between 21% and 60% less time on each. Over all ten loads it costs 8% less ($92.92 against $100.80), and that saving comes from the three loads with idle time in them (four agents, sparse questions, the mixed day), where a server left on is paid for doing nothing.

The forecast against the two best rivals, load by load (cost, and the time a swarm request takes):

| Load | react, 3 s limit | forecast | what-if, fastest |
| --- | --- | --- | --- |
| 1 steady swarm | $8.19, 20.3 s | $8.25, 20.3 s | $7.87, 20.8 s |
| 2 ramp | $7.05, 20.5 s | $7.16, 18.6 s | $6.55, 19.8 s |
| 3 burst from zero | $5.46, 22.6 s | $5.55, 22.4 s | $5.19, 23.4 s |
| 4 burst on a busy server | $6.74, 21.5 s | $8.24, 19.5 s | $7.13, 19.9 s |
| 5 on and off | $12.20, 19.7 s | $12.25, 19.7 s | $11.84, 20.1 s |
| 6 long tool pauses | $9.02, 22.0 s | $9.72, 20.6 s | $7.93, 25.1 s |
| 7 few agents, growing | $4.18, 20.3 s | $4.17, 20.3 s | $4.17, 20.3 s |
| 8 sparse questions | $8.52, no swarm | $8.03, no swarm | $8.03, no swarm |
| 9 mixed day | $23.38, 19.4 s | $23.61, 18.6 s | $23.34, 18.8 s |
| 10 the swarm ends at once | $5.87, 21.7 s | $5.93, 21.7 s | $5.54, 22.4 s |

The numbers that were swept, each for every rule:

| Number | Tried | Result | Taken |
| --- | --- | --- | --- |
| How long a quiet agent counts as active | 1, 5, 10, 20 min | This is the dial that matters most. Forecast: $77.11, $84.85, $92.92, $108.57, and a person's first token takes 30.9, 19.9, 16.1, 15.3 s, because a server that stays longer is still there for the next question. Requests take 20.3, 20.3, 19.8, 19.8 s. The reacting rule, given the same patience, follows at every step: $75.06, $83.01, $90.60, $105.58 and 21.1, 21.1, 20.6, 20.6 s | 10 min: the shortest that keeps servers through the 13-minute tool pause, with the quiet period on top |
| Quiet period before a server goes | 1, 3, 5, 10, 20 min | Forecast: $85.54, $89.13, $92.92, $100.74, $115.15 and 20.3, 20.0, 19.8, 19.8, 19.8 s. React, 3 s: $84.74 to $111.54 and 21.1, 20.6, 20.6, 20.6, 20.6 s. What-if, fastest: $79.26 to $111.58 and 21.5, 21.0, 20.7, 20.2, 20.1 s | 5 min: the shortest that costs the forecast no time |
| The dial | all five | Forecast: $92.05, $92.56, $92.92, $96.84, $112.48 and 19.9 or 19.8 s at every one. What-if: $74.16, $77.23, $79.87, $82.26, $87.60 and 35.2, 31.6, 25.4, 23.9, 20.7 s | Kept. For the forecast it buys nothing on these loads. See below |
| Startup time | 30 s, 1, 3, 5, 10 min | The forecast stays 3% to 4% faster than reacting at every one (18.5 against 19.3 s at 30 seconds, 24.4 against 25.2 s at 10 minutes), and its extra cost grows from 3% to 8% | 3 min, an estimate |
| Memory of one server | 1, 2, 4, 15 million tokens | At 1 million, one server cannot finish the work and the forecast is $134.32 and 26.1 s against $134.12 and 27.9 s for reacting. At 4 million and more, one server holds everything: one server left on gives 18.6 s and a first token in 0.9 s for $100.80, and the forecast gives 19.8 s for $65.13 with the wait from zero | 2 million, an estimate. See the last section |
| How long the what-if rule assumes an overload lasts | 1, 5, 10, 30 min | At balanced: 37.8, 32.6, 25.4, 24.2 s a request. At fastest it changes nothing | 10 min. It is a made-up constant, and at the middle of the dial the rule leans on it |
| The forecast without growth | growth counted, growth ignored | $92.92 and 19.8 s with it, $91.34 and 20.0 s without. Forecasting how conversations grow adds about 1% on these loads. Nearly all of the forecast's result comes from adding up the conversations as they are | Kept, because it is cheap. No load here shows that it is needed |

The first row is one number for every agent. `docs/autoscaling-ml.md` is an experiment that puts a trained model in its place, to guess which quiet agents are coming back. It was 2% cheaper on real conversations and worse on a load it had not seen, so the ten minutes stay.

To repeat any of it: `go run ./cmd/scalesim -setting fastest`, `-quiet 10m`, `-active 5m`, `-startup 5m`, `-cache 4000000`, `-load 6 -events` for each server's changes on one load, `-seeds 20` for more seeds.

## The program that carries it out

`cmd/autoscaler` looks once every interval (`internal/autoscale/control`). One look is:

1. **Who exists.** The pool (`internal/autoscale/pool`) says which servers have a process. It keeps one small file per server it started, holding the process number and the command line the server was started with, so an autoscaler that is restarted finds its servers again. A file is believed only if the process it names still shows that command line, because the system hands an ended process's number to the next program that starts. The command line is the one written down at the start, not the one today's flags would give: an autoscaler restarted with a server setting changed still finds, counts and stops the servers it started before, and the new setting applies to servers started from then on. If the system cannot be asked what a process is, the look fails and nothing is changed. Here a server is a fake model server process. On AWS it would be a stopped instance.
2. **What they are doing.** Each gateway is asked for `/debug/admission` (who waits, how long, which conversations it has seen and their sizes) and `/debug/servers` (each server's state and how many requests run on it). The answers are added up, never compared, because with two gateways one takes the requests and the other has nothing to count. A process no gateway lists is taken to be starting.
3. **Decide and act.** `Decide` and `Reconcile` are the same functions the simulator ran. A start or a stop goes to the pool. A drain or a resume is `PUT /fake/drain` on the server itself, at the address it gave the gateway, and the gateway learns of it from the server's next heartbeat.

It remembers nothing it could not get back by looking again, with the two exceptions under "What it forgets" below. What it does when it cannot see:

- **A gateway does not answer.** Nothing is started, drained or stopped, and nothing is removed until a whole quiet period of good answers has passed again. One silent gateway is enough, because it may be the one with all the requests. A running server is taken to be doing what it was last seen doing, and nothing is learned about it from such a look. The one exception is the spending cap: once it is reached, every server is stopped outright, because a gateway that stays silent must not keep servers on past a promise about money.
- **A server never comes up, or stops being heard.** A process that no gateway has listed as ready for `-start-timeout`, at every look and with every gateway answering, is stopped. If the load still needs a server, the same look starts one again. With two clouds it starts in the other one, because a cloud whose server never came up is left alone for a while (see "Two clouds" below). With one cloud nothing is left alone, since there is nowhere else to go. A server that was serving and is then listed by no gateway is given a shorter time, `-lost-after`, 30 seconds: it had proved it could be heard. Shorter and never longer: where a start is given less than that, a lost server gets what a start gets. The time is counted only over looks that could see. A gateway that was down, or has just been started again and has not heard the server's next heartbeat, also lists no server, and that says nothing about the server: the count starts again at the first look that can see, so a healthy server is given the whole limit to be heard again.
- **A look runs out of time.** Stopping a server that hangs can take seconds, because it has to be killed, and the steps after it in that look are then not taken. A start that was not taken is asked for again at the next look and says nothing against its cloud. Counted as a refusal, it left a healthy cloud alone for a minute, and an agent whose server hung waited 68 seconds for an answer with a second cloud standing by. It is 12 seconds now (the review found it, `reviews/pr-28-healthy-clouds-hung-server.sh.txt`).
- **How long a start takes.** The forecast looks one startup time ahead, so the time is measured: from the step that started a server to the look that first sees it ready, averaged over the last five starts. Only starts this autoscaler made and watched to the end are counted. A start whose end a silent gateway hid is left out.
- **A draining server looks empty.** One reading of "nothing running" is not proof. A request handed to the server just before the drain is counted only once its try begins. So a draining server is stopped only after it has shown nothing running for `-empty-for` with every gateway answering, or at the drain deadline. Stopping too soon would lose no reply, because another server carries a cut reply on (design note 19), but it would throw away work.
- **The gateway has set a server aside for failing.** It still counts as on, because it is still paid for. Whether it comes back is the gateway's business.
- **The autoscaler is stopped.** It leaves the servers running. Stopping this program is no reason to cut replies, and the next autoscaler finds the servers by looking.

**Two autoscalers.** Each is given the same Redis and its own `-id`. One holds a claim (the key `gateway:autoscaler:leader`) that runs out after `-claim` unless renewed, and only the holder acts. It takes no step after the moment its claim would have run out, in case it was paused. One that is shut down gives the claim up at once. If Redis is down nobody holds the claim and nobody acts: the servers that are on stay on, and requests keep flowing, because the gateways do not need the autoscaler to serve. An autoscaler that gets the claim, for the first time or again, has not been watching, so it removes nothing until it has seen a whole quiet period itself. It also drops what it remembered about each server while it stood by: a draining server it saw empty before is watched for `-empty-for` again, and a server the other one started is given the whole start limit.

**What an operator sees.** `GET /debug/autoscaler` on the autoscaler (`-addr`, port 8090 on this machine only by default, because the page has no key) gives the last look: whether this one is acting, whether the counts were missing, how many servers it wants and why, who waits, how many agents are active, dollars spent, the startup time it plans with, every server with its state, and each step taken with its error if it failed. Each step is also a log line.

**What it forgets.** Two things live only in the autoscaler's memory, and a restart or a takeover loses them. The first is how long fewer servers have been enough. Losing it is safe: a whole quiet period must pass again. The second is what it has watched of each server: since when one has been draining, starting or empty, and which clouds it is leaving alone. Losing it is safe too: each wait starts again, and a cloud with no machine is asked once more. The money spent used to be the third, and losing it was not safe, because the spending cap started again from zero. It is now kept in a file (`-bill`, by default `bill.json` in the pool's folder) that holds the dollars spent and the moment they are counted up to, and is written at every look. An autoscaler that starts, or that takes the claim, reads the file first and charges only the time since. Two autoscalers must be given the same file. If the file is there and cannot be read, no step is taken until someone has looked at it.

**Left for later.** A real vLLM server sends no heartbeats and has no drain switch, so it needs a small program beside it (the same gap as in open question 10). Each server the autoscaler starts is told to register with every gateway it reads. How many tokens each server holds for each conversation is not reported by the gateway, so the server to drain is the least busy one, not the one that holds least. And two things about the counts: agents that open with the same first user message are one conversation to the gateway, and so one agent to the forecast. The longest wait counts from when a request's latest try joined the line, so a request that is retried looks newer than it is.

## Two clouds

The same servers can be started in more than one cloud. Each cloud is one `-cloud` flag: `-cloud name=aws,price=3.36,servers=2,first-port=9001,startup=3m` and `-cloud name=azure,price=6.38,servers=2,first-port=9011,startup=3m`. `register=URL` (repeatable) is where that cloud's servers send their heartbeats, when it is not the gateways' own address, and `port-shift=N` says that the gateways reach those servers N ports higher, which is how `make verify` puts the link stand-in between the gateway and one group. Servers are named `aws-1`, `azure-1` and so on. With no `-cloud` everything is as before, one unnamed group at `-price-per-hour`.

The rules, and why, are design note 30. In short: the next server starts in the cheapest cloud that is not being left alone, a cloud that refuses a start or loses a server is left alone for `-retry-cloud` (a minute, doubling) unless that would leave no server on at all, the dearest server is the first to go, a server in a dear cloud is replaced by one in the cheap cloud once that has machines again, and one bill covers both.

`go run ./cmd/scalesim -clouds` (also the last table of `make scale`). AWS at $3.36 an hour, Azure at $6.38, three minutes to start in either unless said, the forecast rule, all ten loads together, five seeds:

| Clouds | Dollars | Server hours in Azure | Requests unfinished | A person's first token | Swarm wait | Swarm request | Starts refused |
| --- | --- | --- | --- | --- | --- | --- | --- |
| AWS alone | $92.92 | 0 | 0 | 16.1 s | 1.5 s | 19.8 s | 0 |
| AWS alone, no machine for 30 minutes | $88.96 | 0 | 0 | 188.4 s | 19.5 s | 37.8 s | 4,899 |
| AWS and Azure, AWS has no machine for 30 minutes | $130.23 | 11.3 (40%) | 0 | 16.3 s | 1.5 s | 20.0 s | 49 |
| AWS and Azure, both have machines | $92.92 | 0 | 0 | 16.1 s | 1.5 s | 19.8 s | 0 |
| Azure starts in 1 minute, cheapest first | $92.92 | 0 | 0 | 16.1 s | 1.5 s | 19.8 s | 0 |
| Azure starts in 1 minute, fastest first | $172.28 | 27.0 (100%) | 0 | 5.8 s | 0.4 s | 18.7 s | 0 |

What it says. A second cloud costs nothing while the first has machines: the fourth row is the first. When the first runs out, AWS alone asks again at every look and finishes the work once it has machines, and meanwhile a person waits 188 s for a first token and a swarm request takes 37.8 s. With the second cloud those are 16.3 s and 20.0 s, for $41 more. Without the move back the third row was $155.23 with 75% of the hours in Azure. The move back waits until the autoscaler has seen a whole quiet period in which one server more was never asked for, because only then is the dear server taken away as soon as its replacement is ready. Started sooner, both stay on for the rest of the quiet period, and the next look starts another replacement: on the real programs an autoscaler that had just started turned on every server it was allowed for a load that needed one. The wait costs 0.2 Azure hours on this run. The numbers for one cloud, everything above this section, are unchanged by the two-cloud code: the first 143 lines of `make scale` are the same before and after.

The simulator's clouds: `sim.Model.Clouds` gives each a price, a startup time, a number of servers and the times during which it has no machine. A start there in such a time is refused, and the autoscaler's own rule for leaving a cloud alone is what the simulator runs, so the "starts refused" column is how often it asked.

What is tested, each case broken on purpose once:

| Where | Scenario | Expected |
| --- | --- | --- |
| The decision | Servers stopped in two clouds, one needed | The cheapest cloud's. At one price, the cloud that starts sooner. A closed cloud is passed over |
| The decision | No server is on, one or more are wanted, and every stopped server is in a closed cloud | One server is started, in the cloud that failed longest ago, and at the same moment the cheapest |
| The decision | The same while a server is ready, starting, or draining and resumed | No server is started in a closed cloud. A replacement for a dear server is not started in one either |
| The decision | A cloud fails eleven times while it is still closed | It is left alone for the first wait and no longer, and the latest try is noted. A failure after the wait doubles it |
| The decision | Fewer servers needed | The dearest goes first. A starting server goes first only when it is not cheaper than a ready one |
| The decision | A ready server in the dear cloud, the cheap cloud open, load steady, and one server more would be taken away again at the next look | One server is started in the cheap cloud. The dear one is kept until it is ready, then drained |
| The decision | The same, but the autoscaler has not yet watched a whole quiet period, or the rule asked for one more server during it | No replacement is started yet |
| The decision | The decision and the reconciling run together from an autoscaler that has only just started, with three servers allowed and one needed | One server is started in the cheap cloud and no other, and never more than two are on |
| The decision | The same, but a server is draining, or one is being added, or the limit is reached, or the cheap cloud is closed, or the replacement is already starting (eight cases) | No replacement is started |
| The decision | A replacement is on its way and the load drops to nothing | It is stopped with the rest |
| The decision | A cloud fails seven times in a row | Left alone for 1, 2, 4, 8, 16, 32 and 32 times the wait, and the wait is back to one after a server there became ready |
| The loop | The cheaper cloud refuses the start | The next look starts the server in the other cloud |
| The loop | Both clouds are healthy, and stopping a hung server uses up the look, so the start of its replacement in the other cloud is not made | That does not count against the other cloud. The next look starts the replacement there, and only the hung server's cloud is left alone |
| The loop | Both clouds refuse | They are asked in turn at every look, neither is left alone for longer than its first wait, and the server starts as soon as one has a machine |
| The loop | The cheap cloud has no machine, and the one server in the dear cloud is lost | Stopped, the cheap cloud asked again and refusing, and the replacement started in the dear cloud a look or two later |
| The loop | The cheaper cloud has machines again | The server moves back there, and the dear one is stopped after its replacement is ready |
| The loop | A serving server is listed by no gateway for `-lost-after` | Stopped, its cloud left alone, a replacement started in the other |
| The loop | With one cloud, a serving server is lost, or a server never becomes ready | Stopped and started again in the same look, and no cloud is shown as left alone |
| The loop | With one cloud, the start is refused | Asked again at the next look, and the server starts as soon as there is a machine |
| The loop | A start is given less time than `-lost-after` | A lost server is given the time of a start, not longer |
| The simulator | One cloud, with no machine for half an hour | Asked at every look, about 360 times |
| The simulator | Both clouds out, the dear one for five minutes | A server starts in the dear cloud within seconds of the five minutes |
| The simulator | The cheap cloud opens again before a whole quiet period has been watched | No server is started there until the quiet period is over, and never more than the one server and its replacement are on |
| The loop | A serving server is unlisted for a moment, or a starting one for longer than `-lost-after` | Not stopped |
| The loop | A server never becomes ready, or goes away before any gateway listed it | Replaced in the other cloud |
| The loop | A server dies while serving | Started again in the same cloud at once |
| The loop | The autoscaler itself stops a server that was not ready yet | That does not count against the cloud |
| The loop | The next start would go to the cloud that takes longer | The forecast is given that cloud's startup time |
| The bill | One server in each cloud for a while | The two prices are added |
| The bill | The autoscaler is restarted, without and with a spending cap | The bill carries on, and a cap reached before the restart still holds |
| The bill | Two autoscalers take turns, and one stands by for a while | Each second is charged once, and the time standing by is not charged again when the claim comes back |
| The bill | The bill file cannot be read | Nothing is started or stopped |
| The pool | A file `<cloud>.full` in the pool's folder | A start in that cloud is refused, in the other it is not |
| The simulator | Both clouds have machines | Only the cheap one is used |
| The simulator | The cheap cloud has no machine for a while | The other serves the load, and all work finishes |
| The simulator | The cheap cloud has machines again | Servers move back with two ready all the while, and the dear cloud's servers are off 15 minutes later |
| The simulator | Clouds with different startup times | A server takes its own cloud's time |

`make verify` runs five of these on the real programs, with two groups of fake servers and the link stand-in between the gateway and one of them: AWS full so the server starts in Azure; the move back, with three servers allowed and a quiet period many times longer than a start, where a second server in AWS fails the check; the bill after a restart; the link cut, so that the lost server is stopped and replaced; and a server behind the cut that turns itself off. `go test ./test/failure -run TestLinkBetweenTwoCloudsBreaksUnderLoad -v` cuts the link under load.

Not tested: a stop that fails, a bill file that cannot be written, and anything on a real cloud.

## What is tested

Every case is a test in `internal/autoscale` or `internal/autoscale/sim`, and each was broken on purpose once to see the test fail. The groups are the test plan's.

| Group | Scenario | Expected |
| --- | --- | --- |
| Scaling up | Twenty agents arrive with no server on | Servers start at once, the first request waits one startup and no longer, all work finishes |
| Scaling up | Conversations grow slowly past one server | The second server is started before anyone waits, and under a fifth of the tokens are read again that one server would reread |
| Scaling up | The rule asks for more | Asked for at the first look, with no waiting period |
| Scaling up | A request waits longer than the limit | One more server. Not a second while one is starting. The limit follows the dial |
| Scaling up | Forecast with a spare | One more than the forecast, and none when no agent is active |
| Scaling up | The forecast is wrong and someone waits | A server is started whatever the forecast said |
| Scaling down | Any rule removes a server | No reply is cut, on all ten loads |
| Scaling down | The load drops | No server goes until a whole quiet period has passed |
| Scaling down | Three servers and nothing to do | One goes at a time, and the next waits for the drain to end |
| Scaling down | Every agent is quiet, running a tool | Their servers stay. If a quiet agent stops counting after a minute, the servers go in each pause, more are started and requests take longer |
| Scaling down | Load returns during a drain | The draining server is resumed before a stopped one is started |
| Scaling down | Which server is drained | The one that holds the fewest conversations, then the least busy |
| Scaling down | A reply that never ends on a draining server | Stopped at the drain deadline, not before |
| Zero servers | The work ends | Every server is stopped and nothing more is paid |
| Zero servers | One server kept on | A question every half hour never waits |
| Stability | A steady load | Two starts, and none after |
| Stability | One busy moment inside the quiet period | The quiet period starts again |
| Stability | A fresh autoscaler with no memory | Removes nothing for a whole quiet period |
| Stability | The same inputs twice | The same decision, for every rule |
| Limits | Limits | Never above the most or below the fewest. A config above three is refused |
| Limits | The spending cap is reached | Zero servers wanted, even with `min_servers: 1`. Running replies finish first |
| Limits | The dial is turned toward fast | No rule ever asks for fewer servers |
| Lost counts | Counts are missing for an hour, then return | Nothing is removed, and then nothing for one more quiet period |
| Forecast | Growth of a conversation | Measured over its last eight prompts. A new one grows like the others. One that starts again loses its history |
| Types | Types | An unknown state is refused. Only seven of the sixteen moves are allowed. A count of servers cannot be outside the limits |
| Scaling down | A server will be worth having again within the quiet period (what-if) | It is kept. It is not started for a need that far away |
| Limits | The spending cap is reached while counts are missing | Zero servers wanted all the same |
| Comparison | The comparison | Every rule finishes every load, and the same seed gives the same run |
| The model | More conversations than one server holds | On one server over 100 million tokens are read again and a request takes at least 30% longer than on two. Four conversations that fit are never read twice |
| The model | A server is stopped while its agents are away, and started again | The agents' conversations are read again from the start. A server that stayed on rereads nothing |
| The model | Twelve large requests at once on a server with sixteen slots | Twelve of 100,000 tokens all run. Of twelve of 150,000, one waits for memory though slots are free |
| The model | A person asks while the swarm fills a server | One slot is kept for them and they go ahead of the swarm |
| Always true | Every run | Never more than three servers billed. Every move is one a server's life allows. Asking for the steps twice gives the same steps |

The program is tested against a real gateway and real fake-server processes (`internal/autoscale/control`, `internal/autoscale/pool`, `internal/autoscale/leader`), with short times so that a quiet period passes in a second. Each was broken on purpose once.

| Group | Scenario | Expected |
| --- | --- | --- |
| Zero servers | Nobody asks for a second, then one request arrives with no server on | Nothing is started while nobody asks. Then exactly one server is started, and the request, which waited in line, is answered whole |
| Scaling down | The agent goes quiet | Nothing goes before the time an agent counts for and the quiet period are both over. The server is drained first and stopped last, nothing is started, and it stays stopped |
| Scaling down | A drained server shows nothing running | It is not stopped at the first such look, only after it has been seen empty for the set time |
| Scaling down | A request arrives while the only server is draining | The request waits in line, the server is resumed and serves it. Nothing is started or stopped |
| Lost counts | One of two gateways does not answer, long past the quiet period | No step is taken and the server stays on. The operator's view says the counts are missing and why |
| Lost counts | The gateway is silent for longer than the start limit, then answers before it has heard the server again | The healthy server is left on: no step while the gateway is silent, none at the first look that reaches it, and the server is shown as ready throughout |
| Lost counts | A gateway is started again five times, is silent for two seconds, or is silent while a server starts; a draining server is resumed | The startup time the forecast plans with does not move. Only a start that was watched to its end is timed |
| Lost counts | One gateway says a draining server is empty and the other is silent | The server is not stopped, however long that lasts |
| Lost counts | The drain deadline passes while the gateway is silent | No step until the gateway answers. The first look that sees it stops the server |
| Lost counts | The spending cap is reached while the gateway is silent | The server is stopped all the same, for that reason, within a look's worth of money |
| Failures | A server that was serving is listed by no gateway any more, with the gateway answering | It is stopped after the start limit, not before, and a server is started again |
| Failures | The gateway has set a server aside, past the start limit | No step: it counts as on |
| Scaling down | A draining server's reply never ends | It is stopped at the drain deadline, not before, and nothing else is |
| Failures | A server process runs and never registers | It is given the whole start limit, then stopped, and a server is started again in the same look |
| Limits | The spending cap is reached while an agent is active | Every server is drained and stopped for that reason, and nothing more is started |
| Two autoscalers | Both look at the same waiting request | Only the one with the claim acts: one server is started, not two |
| Two autoscalers | The first gives the claim up, and later gets it back | The second takes over at its next look and leaves the server on. The first, back in charge, removes nothing until it has watched a whole quiet period again |
| Two autoscalers | The first saw a drained server empty, stood by for longer than the wait, and gets the claim back while the server is draining again | It watches the server for the whole wait again before it stops it |
| Two autoscalers | A slow gateway takes a look past the end of the claim | The start the look decided on is not made |
| Two gateways | A request has waited ten minutes at the first gateway, or at the last | One more server is asked for either way |
| Two gateways | One gateway says the server is draining with one request, the other says serving with two; each has its own waiting requests and agents | Three running, three waiting, two agents, and the server counts as draining. It is resumed by a call to the server's own address |
| The claim | Eight cases in `internal/autoscale/leader` | One holder at a time, renewed only by its holder, taken over when it runs out or is given up, and nobody holds it while Redis is down |
| The pool | Twelve cases in `internal/autoscale/pool` | A server is started once, found again by a new pool, stopped politely and then by force, and a dead process is not counted as running. A record whose process number now belongs to another program is not taken for the server, and that program is not stopped. A pool whose server command has changed still finds and stops the servers started before. A look in which `ps` cannot be run fails and forgets no server |

`make verify` runs the real `autoscaler` program: with no server on, a request starts one server and is answered whole, and once the agent has gone quiet the server is drained, stopped, and no server process is left.

`make soak` kills the real autoscaler, the gateway and single servers at random while agents come and go, and counts the server processes from outside. It is described under "A long run with everything killed" below.

Not tested yet: a run of days, an autoscaler killed in the instant between starting a server and writing it down (see the same section), and anything on AWS.

## What the model is and is not

The simulator keeps what decides the answer: a server runs sixteen requests at once and holds two million tokens of conversation; it skips the part of a prompt it still holds and lets go of the conversation used longest ago when full; a request goes to the server with room that holds the most of its conversation; a request is admitted only when its prompt and reply fit in the memory not already reserved; a stopped server forgets what it held; a person goes ahead of the swarm; a server takes three minutes to start and is billed from the moment it is asked for.

The comparison hangs on the second of those. If a full server never let go of a conversation, one server would be as fast as three and no rule would beat leaving one on. That part of the model has its own tests, listed above under "The model".

Two parts of the gateway's routing were modelled at first and taken out: a request waiting a while for its own server, and the instructions every agent shares being read once per server. Taking both out moved the forecast's cost by under 1% and its time by 2%. A part that moves the result that little and has no test of its own is better left out.

It also leaves out fair turns between sources, a server pausing a request when replies outgrow its memory, retries, and requests slowing each other down on one GPU.

None of its numbers has been measured on a GPU: the reading speed (7,000 tokens a second), the writing speed (50), the startup time, the size of the memory. The agents are made up too. So the tables above rank the rules. They do not predict a bill. These would change the ranking and should be checked when there is a GPU:

- **How many conversations a server holds decides whether scaling up is needed at all.** Everything above about a second server comes from twenty conversations of up to 150,000 tokens not fitting in two million. With four million tokens of memory (measured above), one server holds them all, and by the same arithmetic so it does with half as many agents or conversations half the size. Then the only question left is whether to scale to zero, and one server left on is the fastest choice.
- The dial did nothing for the forecast's speed because these loads do not sit near a threshold: two servers already hold twenty agents with nothing read twice, so the third server the fast end starts buys nothing. Loads recorded from real use will sit nearer one.
- Growth forecasting has not earned its place yet. See the swept table.
- The simulator has been checked against the real gateway, autoscaler and fake servers on two small loads. See the next section. That checks its picture of the gateway and the autoscaler. It does not check any number about a GPU.

## The simulator against the real programs

The rule was chosen on the simulator, so the choice is only as good as the simulator's picture of the gateway, the model servers and the autoscaler. `make scale-real` (`test/scale`) plays one load against both. The agents' requests are the same in both runs, size for size and pause for pause: `sim.Script` gives what an agent sends, a test holds it to what the simulator itself draws, and a driver sends exactly that to a real gateway whose fake servers are started and stopped by the real `autoscaler` program. Each prompt is padded so that the gateway counts it as the simulator's size, and each reply is capped at the simulator's length.

The model server is small and fast so that a run takes minutes: 4 slots, 40,000 tokens of memory, 5,000 tokens a second read and 20 written, 10 seconds to start, a quiet period of 15 seconds, an agent counts for 30 seconds, and the autoscaler looks every second. The rule is the forecast at the balanced setting, from zero to three servers.

| | Eight agents arrive one by one and their conversations grow | | Six agents arrive at once, go quiet until every server is off, and come back | |
| --- | --- | --- | --- | --- |
| | simulator | real | simulator | real |
| Requests answered whole | 48 | 48 | 30 | 30 |
| Servers started, at seconds | 0, 20, 72 | 1, 21, 72 | 0, 0, 150, 150, 209 | 1, 1, 151, 151, 210 |
| Servers stopped, at seconds | 209, 213, 223 | 209, 217, 227 | 83, 105, 236, 261, 271 | 87, 109, 243, 264, 272 |
| Most servers on at once | 3 | 3 | 3 | 3 |
| Server-seconds paid for | 553 | 559 | 447 | 461 |
| Seconds until the last reply ended | 192.4 | 193.7 | 240.6 | 239.6 |
| Seconds to the first token, mean | 2.00 | 2.16 | 5.56 | 5.60 |
| Seconds to the first token, 95th percentile | 7.20 | 8.11 | 12.34 | 13.27 |
| Seconds from request to end of reply, mean | 17.55 | 17.80 | 21.44 | 21.58 |
| Prompt tokens read again | 159,190 | 139,511 | 83,594 | 71,542 |

The two agree on what the comparison of rules rests on. The same servers are started within a second of each other, the cost is within 3%, and the time requests take is within 2%. The first load was run three times and the second twice; the real cost and times moved by under 1% between runs. Tokens read again moved more on the first load, from 126,915 to 139,511 over the reviewer's runs and these.

Where they differ, and why:

- **A stop comes three or four seconds later in the real programs.** They watch a drained server for `-empty-for` (2 seconds here) before stopping it, and the simulator stops it at the next look. That is the 1 to 3% more that is paid. At real sizes, with a quiet period of minutes, it is nothing.
- **A start comes one second later.** The real autoscaler sees a request at its next look, and the simulator looks in the same second the request arrives.
- **The real servers read 12 to 20% fewer tokens again.** Up to about 60% of that gap is how the two count: the simulator counts a reply as held by the server that wrote it, and the fake server holds only prompts. The rest is real and not explained. One guess was checked and is wrong: with `routing.move_margin` at 0 in place of 3 the real servers read no more again (126,580 and 71,542). The comparison holds the number to a band, 70% to 105% of the simulator's, because it is the one row that shows whether the gateway still routes by what each server holds: a gateway changed to route by the hash alone reads 133% and 113%, and passes every other check.
- **Which server is drained can differ.** In the second load, at 236 seconds, the simulator drains the server that holds the least and the real autoscaler drains the least busy one, because the gateway does not report what each server holds. The count of servers is the same.

The comparison fails when the simulator is given a wrong picture. Each of these, alone, fails it on at least one of the two loads: a server that takes 13 or 20 seconds to start in place of 10, a quiet period of 30 seconds, an agent that counts for 60, a server with twice the memory, with 8 slots or with 2, replies written half again as fast, prompts read at a fifth of the speed, the rule that reacts to the wait, the forecast with a spare, and an autoscaler that looks every 5 seconds. The pull request's reviewer tried 39 wrong pictures against real runs, and 31 were noticed. Not noticed on either load: a quiet period of 18 or 20 seconds in place of 15, replies written at 21 a second in place of 20, prompts read at 4,000 or 6,500 a second in place of 5,000, headroom of 5%, a reply reserve of 512 tokens, and a drain deadline of 5 seconds. So the comparison sees an error of a third in a time the rule waits and not one of a fifth, and it barely checks the reading speed. The limit on stops is 10 seconds because a real stop comes 3 to 4 seconds late; teaching the simulator `-empty-for` would let it drop to 5.

What this does not show. The servers are fakes, so nothing here says the reading speed, the startup time or the memory of a GPU is right. Only the default rule and setting were played, on two loads of six and eight agents and four to five minutes. There is one gateway and no person among the agents. The parts of the gateway's line that the simulator leaves out (a small request's head start, promoting a request that has waited long) are switched off in the gateway's config for the run. The run takes six minutes, so it is not part of `make check` or of the build on GitHub.

## A long run with everything killed

The plan's exit test for autoscaling is a week with no orphaned server: no server that is running, and paid for, with nobody to stop it. A week was not run. What was run is the same question made short, with `make soak` (`test/scale/soak_test.go`).

Agents arrive in waves of one to ten, with silences of up to twelve seconds between waves, some long enough for every server to be stopped and some not. Every time is short, so that minutes hold what weeks would: a server starts in one second, an agent counts for four, the quiet period is three seconds and the autoscaler looks four times a second. Every one to five seconds something is killed with `kill -9`, which gives a program no chance to tidy up: the autoscaler (half of the time; it is started again within a second and a half), one server, as a machine that is lost (three times in ten), or the gateway (two in ten, started again the same way). Half of the servers that are lost are frozen and not killed: a frozen server answers nothing, sends no heartbeat, and is still running, as a machine that hangs and is still paid for. Nothing but the autoscaler will ever stop it.

The servers are counted five times a second from outside, with `ps`, the way a bill counts machines and not the way the autoscaler reports itself. Four promises are held:

| Promise | How it is checked |
| --- | --- |
| Never more than three servers | The count of server processes at every look |
| No server the autoscaler has no record of | Every server process has its number in the autoscaler's directory within three seconds of being seen |
| The autoscaler still does its job | After the last wave nothing more is killed, and within 45 seconds one more request is answered whole. If the last disturbance froze every server that was on, each must be given up on and stopped first: 10 seconds with one frozen and 14 to 18 with two |
| Nothing is left on when the work is over | Within 34 seconds of that request no server process is running and no record is left |

What it found:

| Run | The autoscaler killed | A server killed | The gateway killed | Servers started | Most at once | Left behind |
| --- | --- | --- | --- | --- | --- | --- |
| 7.5 minutes | 57 times | 39 | 26 | 62 | 3 | none |
| 25 minutes | 201 times | 121 | 90 | 185 | 3 | none |

Those two runs only killed. With servers also frozen, and the last request asked for, a run of 7.5 minutes killed the autoscaler 64 times, a server 22 times and the gateway 24 times, froze a server 20 times, saw 37 servers started and never more than 3 at once, answered the last request, and left none behind.

Broken on purpose, the run fails each time. With the record of a server written one second after its start, an autoscaler killed in that second leaves a server nobody knows, and the run reports it at 63 seconds. With a drained server never stopped, two servers are still on after the work ended. With one server more than the limit allowed, four are counted at once in the first second.

The pull request's reviewer built five more broken autoscalers. Two were caught as the run was: one that forgets every server while a gateway cannot be reached (47 seconds), and one that starts with an empty directory (14 seconds). Three passed, and they are why servers are now frozen and a last request is asked for. A kill makes no server that still needs stopping, so the two paths that stop a machine that will not go by itself never ran. An autoscaler that asks a server to stop and never kills it now leaves three frozen servers at the end. One that forgets a server that did not start, and leaves it running, is reported at 61 seconds; for that the run gives up on a start after 2 seconds, since the autoscaler is killed about every 6 and each new one begins its watch again. One that never starts a server again after its first restart leaves nothing behind and answers nothing, and fails on the last request.

What this does not show:

- **Not a week.** Anything that goes wrong only with time (a disk that fills, a number that wraps, a record that goes stale over days) is not covered. The 247 server starts of the two runs are about what a real swarm would make in weeks, and that is all the two have in common.
- **The one known way to leave a server behind was not hit.** An autoscaler killed in the instant between starting a server's process and writing its number down leaves an orphan (open question 20). Here that instant is well under a millisecond, and no kill landed in it. With the instant made a second long, the run found the orphan in about a minute. On a cloud the instant is the length of the call that starts a machine, so the fix there is to tag the machine in that same call and list by tag.
- **One autoscaler, one gateway, fake servers.** Two autoscalers handing over under kills, and a second gateway, were not in this run.

