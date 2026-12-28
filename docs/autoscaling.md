# Autoscaling

The autoscaler decides how many model servers run: none when nobody is working, up to three when the agents need them. This note covers the part that is built: the decision, and the simulator that was used to choose it. Starting and stopping real servers, reading live counts from the gateway and leader election are the next part.

Everything here ran on a model of the system, not on a GPU. The last section says what that means for the numbers.

## The decision in one page

One step has three parts, and each is a function with no clock, network or randomness in it (`internal/autoscale`).

1. **A rule says how many servers the load needs.** It sees only what a gateway can count: requests running and waiting, the longest wait, and every active conversation with its size and how fast it grows.
2. **`Decide` holds the rule to the limits.** These are the same for every rule:
   - Never more than `max_servers`, and never more than three whatever the config says. Never fewer than `min_servers`.
   - Counts that are missing or old change nothing. A rule fed zeros would ask for no servers, so "I cannot see" must not look like "nothing is happening". After a gap, a full quiet period of good counts has to pass again before anything is removed.
   - Growing is immediate. Shrinking waits until the rule has asked for fewer at every look for a whole quiet period, removes one server at a time, and waits for that server to finish draining before the next. This is the rule Kubernetes uses to stop a deployment being scaled down and up in turns.
   - At the spending cap the answer is zero servers, which beats `min_servers`.
3. **`Reconcile` names the steps.** It compares the number wanted with the servers as they are now and never remembers what it did before, so a step that was lost is simply asked for again, and two autoscalers that both act do the same thing. A draining server is resumed before a stopped one is started. A server still starting is stopped before a ready one is drained. The ready server that holds the fewest conversations is the one drained. A drained server is stopped when its last reply ends, or after the drain deadline.

A server is one of `Stopped`, `Starting`, `Ready` or `Draining`, and `State.CanBecome` lists the seven moves between them that exist. Servers are stopped and started, never created or deleted, which is the idea behind EC2 warm pools: a stopped machine costs its disk only.

## The rules that were compared

| Rule | What it does |
| --- | --- |
| always 1, always 3 | Never scale. The cheap end and the fast end of the scale |
| react to waiting | Starts a server when a request has waited 30 seconds. Removes one when what is running would half fill one fewer |
| react, with the setting | The same, with the wait limit set by the dial: 120, 60, 30, 10 or 3 seconds |
| **forecast** (the default) | Adds up every active agent's conversation at the size it will have reached by the time a new server could be ready, and asks for enough servers to hold them at 90% full. An agent that is quiet because it is running a tool still counts for ten minutes. Starts a server anyway if a request has waited too long |
| forecast with a spare | The forecast plus one. This is "always have one warmed up" in its plain form |
| forecast, never below 1 | The forecast with `min_servers: 1` |
| what-if | Redshift's rule. For one, two and three servers it estimates the time a request would take (reply, wait when overloaded, rereading when the conversations do not fit) and picks the lowest `time × cost^weight`, with the weight from the dial: 2.25 at cheapest, 1.25 in the middle, 0.25 at fastest |

The forecast and the what-if rule both look further ahead before they let a server go: by the startup time plus the quiet period. A server that will be needed again that soon costs more to stop and start than to keep.

## What was measured

`make scale` plays ten loads against every rule and prints one table per load. A load is a set of agents with a fixed amount of work, so a rule that makes agents wait finishes later and pays for the longer run. The whole comparison, thirty hours of load for each rule and seed, runs in a few seconds.

The ten loads: a steady swarm of twenty agents with a person asking questions; a slow ramp; a burst with nothing running; a burst on a busy server; work that stops for five minutes and comes back; every agent quiet for 13 minutes while a long tool runs, twice; four agents that one server holds easily; one question every half hour; an eight-hour day with questions, a swarm and more questions; and a swarm that ends all at once.

All ten together, averaged over five seeds, at the balanced setting, three minutes to start a server:

| Rule | Cost | A swarm request takes | Tokens read again | A person's first token | Starts |
| --- | --- | --- | --- | --- | --- |
| always 1 | $100.80 | 36.3 s | 1,087M | 0.3 s | 0 |
| always 3 | $302.40 | 18.9 s | 54M | 0.2 s | 0 |
| react to waiting | $69.28 | 28.3 s | 525M | 34.2 s | 41 |
| **forecast** | **$93.51** | **20.3 s** | **50M** | **15.6 s** | **28** |
| forecast with a spare | $152.32 | 20.1 s | 35M | 15.6 s | 46 |
| forecast, never below 1 | $133.91 | 20.0 s | 54M | 0.8 s | 19 |
| what-if | $79.51 | 25.7 s | 423M | 15.6 s | 39 |

No rule cut a reply, left a request unfinished, or left a server on after the work was over.

What the numbers say:

- **The forecast is the default.** It costs 7% less than one server left on all day and its requests take 44% less time. It is within 7% of three servers' speed for 31% of their cost. It reads the fewest tokens twice of any rule that scales.
- **Counting conversations beats watching the line.** A server whose memory is full does not make anyone wait. It lets go of the conversation used longest ago, and that agent's next request is read again from the start. So requests get slower long before a line forms. On the slow ramp, reacting never started a second server (26.4 s a request against 19.2 s), and when all agents paused for a tool it stopped servers that were needed again minutes later (5 starts against 2, 29.4 s against 21.1 s).
- **A permanent warm spare is not worth it.** It costs 63% more than the forecast and requests are 1% faster. The forecast already starts the next server before it is needed. What a spare cannot fix is a burst that arrives all at once, because three minutes later the burst is over.
- **Redshift's formula, taken literally, measured worse here.** At every setting it is cheaper than the forecast and slower, and it depends heavily on the quiet period (35.0 s a request at one minute, 21.5 s at twenty). At its fastest setting it nearly matches the forecast: $88.48 and 20.9 s. What is kept from Redshift is the shape: forecast the load, look ahead by the time new capacity takes, one dial between cost and speed, and choose between rules by replaying load.
- **Reacting with a 3-second limit is close on average**, at $74.79 and 21.4 s, and worse where it matters to a person: a first token takes 34.2 s on average against 15.6 s. It stays in the code as the baseline.
- **Starting from zero is the one cost no rule removes.** The first request after a quiet spell waits a whole startup: 182 seconds. Keeping one server on always costs 43% more over these loads and takes a person's first token from 15.6 s to 0.8 s. That is open question 13.

The numbers that were swept:

| Number | Tried | Result | Taken |
| --- | --- | --- | --- |
| Quiet period before a server goes (forecast) | 1, 3, 5, 10, 20 min | $86, $90, $94, $101, $116. Requests take 20.8, 20.6, 20.3, 20.3, 20.3 s | 5 min: the shortest that costs no time |
| How full the forecast lets memory get | 70% to 120% | No change in time from 85% to 110%. Below 80% the cost rises and nothing gets faster | 90% at balanced, the same room the gateway keeps when it admits a request |
| The dial, for the forecast | all five | $92.66 to $113.67, and 20.3 s at every position | Kept, but on these loads it buys nothing. See below |
| Startup time | 30 s, 1, 3, 5, 10 min | The forecast stays ahead of reacting at every one: 19.0 against 30.9 s at 30 seconds, 24.8 against 29.6 s at 10 minutes | 3 min, an estimate |

To repeat any of it: `go run ./cmd/scalesim -setting fastest`, `-quiet 10m`, `-startup 5m`, `-load 6 -events` for each server's changes on one load, `-seeds 20` for more seeds.

## What is tested

Every case is a test in `internal/autoscale` or `internal/autoscale/sim`, and each was broken on purpose once to see the test fail. The groups are the test plan's.

| Group | Scenario | Expected |
| --- | --- | --- |
| Scaling up | Twenty agents arrive with no server on | Servers start at once, the first request waits one startup and no longer, all work finishes |
| Scaling up | Conversations grow slowly past one server | The second server is started before anyone waits |
| Scaling up | The rule asks for more | Asked for at the first look, with no waiting period |
| Scaling up | A request waits longer than the limit | One more server. Not a second while one is starting. The limit follows the dial |
| Scaling up | Forecast with a spare | One more than the forecast, and none when no agent is active |
| Scaling up | The forecast is wrong and someone waits | A server is started whatever the forecast said |
| Scaling down | Any rule removes a server | No reply is cut, on all ten loads |
| Scaling down | The load drops | No server goes until a whole quiet period has passed |
| Scaling down | Three servers and nothing to do | One goes at a time, and the next waits for the drain to end |
| Scaling down | Every agent is quiet, running a tool | Their servers stay |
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
| Comparison | The comparison | Every rule finishes every load, and the same seed gives the same run |
| Always true | Every run | Never more than three servers billed. Every move is one a server's life allows. Asking for the steps twice gives the same steps |

Not in this part, because they need the real programs: servers that fail to start or die, two autoscalers and the lease, orphaned servers, requests during a change, the operator's view, and AWS.

## What the model is and is not

The simulator keeps what decides the answer: a server runs sixteen requests at once and holds two million tokens of conversation; it skips the part of a prompt it still holds and lets go of the conversation used longest ago when full; a request goes where its reply would start soonest and waits a while for its own server first; a person goes ahead of the swarm; a server takes three minutes to start and is billed from the moment it is asked for.

It leaves out fair turns between sources, a server pausing a request when replies outgrow its memory, retries, and requests slowing each other down on one GPU.

None of its numbers has been measured on a GPU: the reading speed (7,000 tokens a second), the writing speed (50), the startup time, the size of the memory. The agents are made up too. So the table above ranks the rules. It does not predict a bill. Three things would change the ranking and should be checked when there is a GPU:

- If a server holds far more or far fewer conversations than assumed, the point where a second server pays for itself moves, and with it the gap between the forecast and one server left on.
- The dial did nothing for the forecast because these loads do not sit near a threshold: twenty agents need two servers at any level from 75% to 150%. Loads recorded from real use will.
- The next part runs the same rule against the real gateway and fake servers. If the real programs and the simulator disagree about a load, the simulator is wrong and gets fixed first.
