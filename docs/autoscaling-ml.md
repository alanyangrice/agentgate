# An autoscaler that learns: the experiment

The autoscaler decides how many servers to run from the conversations it takes to be active, and today a conversation is active for ten minutes after its last request, whoever it is. `docs/autoscaling.md` found that this one number moves the cost more than the choice of rule does. This note is about replacing the clock with a trained model that guesses, for each quiet conversation, whether it is coming back soon.

It is an experiment. Nothing in the `autoscaler` program uses it, the clock is still the default, and everything here ran in the simulator: no GPU, no cloud, no money. `make scale-learn` repeats all of it in about three minutes.

## The short answer

| Tested on | Against today's clock, the model was |
| --- | --- |
| Real conversations it had not seen (30 later days of a public trace) | **2% cheaper** for the same wait. Knowing for certain who comes back would be 9% cheaper |
| Made-up loads of shapes it was trained on (new seeds only) | **10% cheaper**, and a person's first token came in 10.9 s and not 16.1 s |
| Made-up loads of a shape it was not trained on (each of the ten held out in turn) | **Worse.** 6% cheaper, but people waited twice as long (30.9 s against 16.1 s). At the same wait it cost about 10% more |

So the pipeline works, and on real data the model is ahead by a small and steady margin. The large win is the model learning the patterns written into our own made-up loads, and it turns into a loss as soon as the pattern changes. **The clock stays.** The last section says what would have to be true for that to change, and what looks more promising than a better model.

## What the model guesses

The clock answers two different questions with one number, and the model answers them apart (`internal/autoscale/learn`):

1. **Is this quiet conversation coming back within eight minutes?** Asked for every conversation that has been quiet for over a minute. The model sees what a gateway can count: how long it has been quiet, how many requests it has sent, how big its last prompt was and how much that added, its last, longest and average pause, the quiet time measured against those pauses, how busy everyone else is, and, on real data only, the hour and the weekday.
2. **Is a conversation nobody has seen yet about to begin within eight minutes?** Asked once per look. The model sees how lately requests and new conversations have arrived, how far apart the last two were, and the hour and weekday.

Eight minutes is the startup time plus the quiet period: how far ahead a server let go now would be missed. Three and twenty minutes were tried and changed little (see "What was tried").

Each answer is a chance between 0 and 1, and one dial, **the bar**, turns chances into a decision:

- A conversation counts as active when its chance of coming back is at or over the bar. The rule that sizes the servers (`autoscale.Forecast`) is unchanged. It is only told a different set of active agents.
- When nobody counts, the chances are put together: the chance that at least one of the quiet conversations returns, or that a new one begins. At or over the bar, one stand-in conversation is counted, which keeps one server on, or starts one before anyone has asked.

**The bar is the answer to "what should the model minimise?"** Dropping an agent that comes back slows someone down, by a reread of its conversation or by a whole startup. Keeping one that does not costs money. Those are not equal, so the model is not asked for a yes or no. It is trained to give an honest chance, and the bar says how many wrongly kept servers one wrongly dropped agent is worth. A bar of 0.2 keeps a server for a one-in-five chance.

Three fixed rules sit around the model, so that a wrong model has a limit on what it can cost:

- Every conversation counts for one minute after a request, whatever the model says.
- No conversation counts after thirty minutes.
- With no model, or one with a part missing, everything is counted as it is today.

The limits that were there before are untouched and apply to every rule: at most three servers, the spending cap, the quiet period before a server goes, and a server started anyway when someone has waited too long.

The model itself is forty small decision trees, each correcting the ones before it (gradient boosting, the method of XGBoost and LightGBM), written out in about 250 lines of Go with no library. Trees were taken over a weighted formula because the inputs are on very different scales and matter in combination.

## What it was compared with

A comparison with the clock at one setting would only measure how well ten minutes was chosen. So every way has a dial with nine to eleven positions, and each is set the same way.

| Way | What it does | Dial |
| --- | --- | --- |
| The clock | A conversation counts for a fixed time. Today's is ten minutes | 1 to 30 minutes |
| Own pause | A conversation counts for a multiple of its own longest pause so far, between one and thirty minutes. Hand-written, learns nothing. It is here because the model's one advantage over a clock is treating agents differently, and a rule can do that without training | 0.5 to 12 times |
| The model | As above | A bar from 0.8 down to 0.03 |
| The truth | A conversation counts when its next request really is coming within the time set. Only a simulator knows this. It is the most that any guess at who comes back could gain | 1 to 30 minutes ahead |
| The truth, new work too | The same, and conversations that have not begun are seen coming. Nothing real can do this. It is the far end of the scale | 1 to 30 minutes ahead |

**How each dial is set.** On tuning runs that are neither the training runs nor the test runs, each way takes its cheapest position at which neither a person's first token nor a swarm request is slower than with today's clock, within 2%. Seeds of one load differ by more than that. If every position is slower, it takes the least slow. The result is then read off the test runs. The tables below also give every position on the test runs, so that nothing rests on which one was picked.

## The data

**Made-up loads.** The ten loads of `docs/autoscaling.md`, thirty hours of swarms and people with scripted pauses. The model is trained on seeds 101 to 103, dials are set on seeds 201 and 202, and the test is seeds 1 to 5, the ones behind the tables in `docs/autoscaling.md`. Two versions: every shape seen in training, and each load held out in turn so that the model is tested on a shape it never saw.

**Real conversations.** BurstGPT is a public trace of ChatGPT and GPT-4 use at a university over 110 days (Wang et al., KDD '25, CC BY 4.0). Its third release has session IDs for the 231,761 requests made in conversation mode, which is what makes a pause visible: 55,295 conversations. Half of the gaps between one conversation's requests are under 130 seconds, and one in ten is over 39 minutes. One session in five is stored in the repository (`internal/autoscale/learn/data`, 386 KB, with the source and what was changed), and the experiment replays one in ten, which is about what a small team sends: 150 requests a day at the start and 340 at the end. The split is by time, as a model in use would be: trained on days 1 to 60, dials set on days 61 to 80, tested on days 81 to 110. The servers are still simulated. Only the people are real.

Each conversation keeps its prompt and reply sizes and the time each person took between a reply and their next request. The reply itself takes as long as the simulated server makes it.

**What these do not show: coding agents.** BurstGPT is people typing. Its prompts are small (half under 530 tokens), so one server always has room and the only question is whether to keep one on. Whether to add a second or third server is tested on the made-up loads alone.

**Looked at and not used: Mooncake.** Moonshot AI published an hour of requests to Kimi (FAST '25, Apache 2.0), one file of them called "tool and agent". It has no conversation IDs, but it has a hash of every 512 tokens of each prompt, and requests that share a prompt's start share hashes, so conversations can be put back together (`learn.ReadMooncake`). Its 23,608 requests make 19,514 conversations, and 17,314 of the requests are the only one of their conversation: one-shot calls on a shared system prompt. The 2,200 conversations that do go on look like people chatting, with half of the pauses under two minutes. An hour is too short to try an autoscaler whose shortest wait is eight minutes, so it is not one of the loads. `go run ./cmd/scalelearn -mooncake toolagent_trace.jsonl` prints those numbers from a copy of the file. No public trace was found that shows coding agents pausing on tools.

## What was measured

### Real conversations

Thirty days, 2,458 conversations, 10,255 requests, none of them seen in training or tuning.

| Way | Dial, set on days 61 to 80 | Cost | A person's first token | Cost at today's 8.1 s |
| --- | --- | --- | --- | --- |
| **Today's clock** | 10 min | **$1,550.84** | **8.1 s** | $1,550.84 |
| The clock, dial set again | 10 min | $1,550.84 | 8.1 s | $1,550.84 |
| Own pause | 1.5 times | $1,566.74 | 7.7 s | $1,556.65 (+0.4%) |
| **The model** | bar 0.5 | **$1,499.81** | **8.7 s** | **$1,518.08 (−2.1%)** |
| The truth | 15 min ahead | $1,405.36 | 8.4 s | $1,417.65 (−8.6%) |
| The truth, new work too | 2 min ahead | $1,269.80 | 6.6 s | $1,265.26 (−18.4%) |

The last column is read off each way's own dial on the test days, by a straight line between the two positions on either side of 8.1 seconds. It is there because the dial positions picked on the tuning days do not land on the same wait.

![Cost against a person's wait for the clock, the model and the truth](autoscaling-ml.svg)

What it says:

- **The model's line sits just under the clock's, all the way along.** At the same wait it is 2% to 4% cheaper, and at the fast end it reaches waits the clock cannot (2.1 s for $1,770, where a clock of thirty minutes gives 2.7 s for $1,801).
- **Tuning chose the clock's ten minutes again.** Nothing was gained by setting the clock's dial on data. Today's value is a good one for this trace.
- **The hand-written rival is level with the clock.** Counting each conversation for a multiple of its own pause is no better than counting them all the same.
- **The model's 2.1% is not a share of the truth's 8.6%.** The 8.6% is what knowing exactly who comes back is worth. The model's gain does not come from guessing that (see "Where the 2% comes from" below).
- **What nobody can know is worth more than what the model is guessing.** Seeing a new conversation three minutes before it begins would cut the wait to 0.2 s for $1,296: 16% cheaper than today and forty times faster. A server takes three minutes to start, and a person who has not started typing gives no warning.

How good the guesses are, on the tuning days:

| Guess | How often the answer is yes | A yes ranked over a no | Surprise (log loss), against always answering the plain share |
| --- | --- | --- | --- |
| Coming back within 8 minutes | 42% | 0.73 | 0.588 against 0.680 |
| A new conversation within 8 minutes | 29% | 0.80 | 0.478 against 0.601 |

A ranking of 0.5 is guessing and 1.0 is perfect. The first guess leans on how long the conversation has been quiet (63% of what its trees use) and how many requests it has sent (18%): mostly a clock that has learned its own curve. The second leans on the hour of the day (76%), then on how many conversations began in the last hour and the weekday. The hour turned out to be one way of knowing how busy it is, and not the only one.

**Where the 2% comes from.** The review of this work took the model apart on the same thirty days, and the runs were repeated here with the same results:

| The model | Where tuning put it | Cost at today's 8.1 s |
| --- | --- | --- |
| Whole, as above | bar 0.5, $1,499.81, 8.7 s | −2.1% |
| Trained without the hour and the weekday | bar 0.5, $1,546.12, 7.2 s | −2.0% |
| Only the first guess: who comes back, and no stand-in for new work | bar 0.15, $1,592.98, 7.2 s | +0.9% |
| Only the second guess: the ten-minute clock says who counts, and the model adds the stand-in | bar 0.8, the same as the clock | 0.0% |

Two things follow. The time of day is not needed: without it the second guess leans on how many conversations began (48%) and how many requests came (27%) in the last hour, and does as well, so recent traffic is enough. And neither guess gains anything alone. Guessing who comes back from timing is slightly worse than the clock, and the stand-in beside an unchanged clock is level with it at today's wait. The gain needs the two together. The likely reading, which was not measured further: the first guess lets quiet conversations go sooner than ten minutes, and the second keeps a server when someone, known or new, is likely.

**It holds at other traffic levels, until there is too little to learn from.**

| Sessions replayed | Requests a day in the test | Today's clock | The model, at the same wait | The truth, at the same wait |
| --- | --- | --- | --- | --- |
| One in 5 | 700 | $1,794.92, 2.9 s | −1.7% | −4.2% |
| One in 10 (above) | 340 | $1,550.84, 8.1 s | −2.1% | −8.6% |
| One in 30 | 120 | $1,029.95, 30.4 s | −5.8% | −30.8% |
| One in 100 | 30 | $384.00, 62.5 s | +1.6% | −40.8% |

The quieter the system, the more a perfect guess is worth, because a server kept for nobody is a larger share of the bill. But the model has less to learn from, and at 18 requests a day of training it is worse than the clock. One person's use, which is what this gateway is for, is nearer the bottom of this table than the top.

**It holds on other sessions and other days.** The review ran the same code on the half of the stored sessions that the table above does not use, and on two other ways of cutting the 110 days into training, tuning and test. At the same wait the model was 2.7% to 3.8% cheaper than the clock in those four, and in none was its tuned position both cheaper and faster.

**The gain shrank between tuning and test.** On days 61 to 80 the bar of 0.5 cost 5.7% less than the clock for the same wait. On days 81 to 110, which are busier (340 requests a day against 200), it cost 3.3% less and waited 0.6 s longer. A model in use would be trained again as the load changes, and this one was not.

### Made-up loads, every shape seen in training

All ten loads together, seeds the model was not trained on.

| Way | Dial | Cost | A person's first token | A swarm request | Tokens read again | Starts |
| --- | --- | --- | --- | --- | --- | --- |
| **Today's clock** | 10 min | **$92.92** | **16.1 s** | **19.8 s** | 7M | 28.0 |
| Own pause | 6 times | $103.47 | 14.4 s | 19.8 s | 7M | 26.8 |
| **The model** | bar 0.8 | **$83.31** | **10.9 s** | **20.0 s** | 17M | 34.2 |
| The truth | 1 min ahead | $75.70 | 34.6 s | 20.2 s | 12M | 44.8 |
| The truth, new work too | 2 min ahead | $75.88 | 12.4 s | 19.8 s | 13M | 44.8 |

The model is 10% cheaper, people get their first token a third sooner, and a swarm request is 1% slower, which is inside what the tuning allows. This is the result that looks like a win, and it is the model learning the scripts. The made-up people ask a question every five, ten, fifteen or thirty minutes exactly. The model learns the intervals and has a server ready for the next question, which is how it beats today's 16.1 seconds. Its guesses score 0.99 on ranking here, against 0.73 on real people. Real agents are not this regular.

The row for the truth shows why "who comes back" is only half of what the clock does. Knowing exactly who returns is 19% cheaper, and people wait twice as long (34.6 s), because a person's next question is a new conversation and the truth about old ones says nothing of it. The clock keeps a server on for ten minutes after anyone's last request, and so the next question often finds one. That is why the model was given the second guess.

### Made-up loads, a shape never seen

Each load is held out in turn. The model is trained on the other nine, every dial is set on the other nine, and the held-out load is the test.

| Way | Dial | Cost | A person's first token | A swarm request | Tokens read again | Starts |
| --- | --- | --- | --- | --- | --- | --- |
| **Today's clock** | 10 min | **$92.92** | **16.1 s** | **19.8 s** | 7M | 28.0 |
| The clock, dial set again | 10 min in all ten | $92.92 | 16.1 s | 19.8 s | 7M | 28.0 |
| Own pause | 6 times in 8 of 10 | $101.06 | 20.2 s | 19.8 s | 7M | 30.8 |
| **The model** | bar 0.8 in all ten | **$86.91** | **30.9 s** | **20.0 s** | 17M | 41.4 |
| The truth | 1 min ahead in 9 of 10 | $75.70 | 34.6 s | 20.2 s | 12M | 44.8 |
| The truth, new work too | 2 min ahead in 7 of 10 | $75.99 | 1.4 s | 19.6 s | 13M | 44.8 |

The model is 6% cheaper and people wait nearly twice as long. No position of its dial is both as cheap and as fast as the clock: the first at which people wait no longer (bar 0.2, 15.5 s) costs $102.01, 10% more than today. The tuning could not see this coming, because the nine loads it tunes on are shapes the model was trained on, where a bar of 0.8 looked safe.

Load by load, today and then the model (cost, a person's first token, a swarm request):

| Held-out load | Today's clock | The model | |
| --- | --- | --- | --- |
| 1 steady swarm | $8.25, 2.2 s, 20.3 s | $7.39, 2.2 s, 20.3 s | 10% cheaper |
| 2 ramp | $7.16, none, 18.6 s | $7.41, none, 18.7 s | 3% dearer |
| 3 burst from zero | $5.55, 3.4 s, 22.4 s | $6.10, 3.4 s, 22.4 s | 10% dearer |
| 4 burst on a busy server | $8.24, none, 19.5 s | $7.94, none, 19.5 s | 4% cheaper |
| 5 on and off | $12.25, 1.7 s, 19.7 s | $11.42, 1.7 s, 19.8 s | 7% cheaper |
| 6 long tool pauses | $9.72, none, 20.6 s | $10.34, none, 21.9 s | 6% dearer and 6% slower |
| 7 few agents, growing | $4.17, none, 20.3 s | $3.67, none, 20.3 s | 12% cheaper |
| 8 sparse questions | $8.03, 89.8 s, none | $5.50, 89.8 s, none | 32% cheaper |
| 9 mixed day | $23.61, 12.2 s, 18.6 s | $20.72, 69.6 s, 18.6 s | 12% cheaper, people wait nearly six times as long |
| 10 the swarm ends at once | $5.93, none, 21.7 s | $6.43, none, 21.7 s | 8% dearer |

Two loads show what goes wrong. In load 9 a person asks every ten minutes in the morning. The model had seen questions five and thirty minutes apart and never ten, expects nobody, and lets the server go between questions. In load 6 every agent stops for thirteen minutes while a tool runs. The model had never seen agents pause together for that long, drops them, and they come back to servers that have to start. Today's ten minutes was itself picked with load 6 in view (`docs/autoscaling.md`: "the shortest that keeps servers through the 13-minute tool pause"), so the clock has seen every test load and the model, here, has not. That is the fair way round for this question: a clock set by a person who knows the workload against a model that meets something new.

## What this does and does not show

- **It shows the pipeline.** A log of prompts goes in, a model comes out, the simulator runs the real decision code with the model in place of the clock, and the result is compared with a tuned clock, a hand-written rival and the truth, on data held apart.
- **It shows a small real gain on real conversations,** 2% at the same wait, steady along the dial, and it shows the ceiling for this kind of model: 9% on this trace, more on a quieter one.
- **It shows that learning our own simulator is easy and worth nothing.** The 10% is the scripts. A result on made-up loads says how well the model fits what we wrote, and the held-out version says that what it fits does not carry over.
- **It does not show anything about coding agents.** No public data has them. The real trace is people chatting, with small prompts and one server.
- **The model is given one thing the clock is not, besides its guesses.** With a model in place, a conversation's history is kept for thirty minutes and not ten, so the growth the sizing rule expects differs a little for the same set of agents. The effect is small and was not measured apart.
- **It does not predict a bill.** The servers are simulated, with the unmeasured GPU numbers of `docs/autoscaling.md`.
- **The model was changed twice after test results had been seen,** so the test days are not as untouched as they should be. The first version had no measure of quiet time against a conversation's own pauses and no interval between new conversations. Those were added, and then the model was made smaller (see "What was tried"). On real conversations the three versions were about 2%, about 1% and 2.1% cheaper than the clock at the same wait, and on a made-up shape never seen they cost $88.71, $90.61 and $86.91 with the same 30.9 s wait. No conclusion moved. The spread between versions, about a point, is a fair measure of how far to trust the 2%.

## What would change the answer, and what looks better

**Keep the clock for now.** A 2% saving does not pay for a model that must be trained, stored, watched and trained again, and the failure on an unseen shape is the kind an unattended swarm would hit with nobody looking.

Three things would change that:

1. **Our own logs.** The model can only be as good as its data is like the real thing. The gateway already sees every prompt, and `learn.Log` is the three fields a model needs (conversation, size, time). Writing that log costs nothing and settles the question on Alan's own agents, where the made-up loads and a university's chat users cannot. Not built: it adds a file the gateway writes, which is a decision about the request path.
2. **A signal better than timing.** Every number the model sees is about when requests arrived. The reply itself says more: a reply that ends in a tool call means the agent will be back when the tool finishes, and one that ends in plain text means it is waiting for a person. The gateway streams that reply and could tell the autoscaler. This is not machine learning and may be worth more than the model: knowing who comes back is worth 9% on the real trace, and the model's guess at it from timing was worth nothing by itself. Not measured, because the made-up agents have no such thing as a finished task.
3. **Starting faster.** The far end of the scale, 16% cheaper and no waiting, needs three minutes of warning that nobody can give. If a server started in thirty seconds, a wrong guess would cost a sixth as much and every way here would move toward that end. That is an engineering question about model loading, not about scaling rules.

Amazon's published account of Redshift's scaling reads the same way: its models predict how long a query will take from the query itself, which is a signal with far more in it than arrival times.

## What was tried

| Tried | Result | Taken |
| --- | --- | --- |
| How far ahead the guesses look: 3, 8, 20 minutes | On the tuning days the model was about 4%, 5.5% and 6% cheaper than the clock at the same wait. On the test days 1.7%, 2.1% and 2.2% | 8 minutes. Twenty was ahead by a fraction of a point both times, which is less than the model moved between its own versions, and eight has a reason: it is the startup time plus the quiet period |
| Model size: 60 trees of depth 4 with answers resting on 50 rows, against smaller ones | The first answered 50% for an event that happens 30% of the time whatever the inputs say: it was fitting noise. Four sizes were then compared by their score on the tuning days | 40 trees of depth 3, each answer resting on 300 rows, which passes that test |
| Giving the model the time of day | On real data it is most of what the second guess uses. On made-up loads every run starts at midnight, and a model given the hour learns when the script ends | Given on recorded data only |
| A model for "who comes back" only, with nothing for new conversations | This is the row for the truth without new work, at its best: cheaper, and people wait twice as long | Two guesses |
| Counting the expected memory (each conversation's size times its chance) in place of a bar | Not tried. A bar keeps the sizing rule unchanged, which keeps the comparison about one thing | |
| Letting the model control the servers directly (reinforcement learning) | Not tried. It needs far more data than there is, and its mistakes are not bounded by the three fixed rules | |

## What is tested

Each case is a test in `internal/autoscale/learn`, `internal/autoscale/sim` or `cmd/scalelearn`, and each was broken on purpose once to see a test fail (31 breaks, all caught, after four that were missed at first got a test). The review then made 72 breaks of its own and 28 passed every test, 13 of them in which runs train, tune and measure: the part the fairness of the comparison hangs on. Six tests were added for those, and 63 of the 72 are caught now. The nine that are not are listed under the table.

| Where | Scenario | Expected |
| --- | --- | --- |
| The trees | The answer depends on two numbers together and a third says nothing | Right on 95% of rows it was not grown from, and the third number gets under 5% of the credit |
| The trees | The numbers say nothing and the answer is yes 30% of the time | Every chance is within 0.1 of 0.3 |
| The trees | The same examples twice. No examples at all | The same trees. A chance of 0.5 |
| Scoring | A blind guess, and a guess that knows half | A ranking of 0.5, and no better than 0.6 |
| Training | One conversation sends at 0 and 100 s in a log of 1,000 s, and the question is "back within 60 s?" | No at 5 s, yes at 54 s. No example asks about the first quiet once the second request has come. No example answers for a moment the log ends too soon to know |
| Training | A second conversation begins at 300 s | "A new one within a minute" is yes at 240 and 270 s and no elsewhere. A known conversation's next request is not a new conversation |
| Training | Agents that pause four minutes every time, and callers that send once | Three minutes after a request the trained model keeps the first and drops the second, which no clock can, and ranks 0.95 on a log it was not trained on |
| Counting | No model. A model with a part missing | Counted exactly as today, ten minutes |
| Counting | A model sure nobody returns. A model sure everybody does | Counted for the floor of one minute, and for the limit of thirty, and no longer |
| Counting | A chance of 0.3 with the bar at 0.25 and at 0.35 | Counted, and not counted |
| Counting | Ten conversations with one chance in ten each, and two | One stand-in that asks for one server and no memory, and none |
| Counting | A new conversation is nine in ten likely, and one in five, with nobody active | One stand-in, and none |
| Counting | A model trained without the time of day | Is not given it |
| Counting | Own pause at three times: pauses of two minutes, five seconds, twenty minutes, and one request | Six minutes, the floor, the limit, and ten minutes as today |
| Counting | Own pause at three times, pauses of two minutes and then thirty seconds | Counted for six minutes: the longest pause, not the last |
| Training | A conversation that paused 100, 300 and 140 s, in a log that began two days and five hours earlier | The model is told a last pause of 140 s, a longest of 300, an average of 180, hour 5 and weekday 2 |
| Training | A thousand examples cut down to a hundred | Taken from all along the log, the last from its end |
| The traces | BurstGPT rows | Grouped by session, API rows dropped, times from midnight of the first day. A file with no session column is refused. One session in five keeps sessions whole |
| The traces | The stored file | 11,139 conversations and 47,883 requests over 110 days: the ones the results were measured on |
| The traces | A conversation replayed in a window | Its pauses are the recorded gap less the time the reply took, never under a second. Turns after the window are left out, and conversations that start outside it |
| The traces | Mooncake requests that share a system prompt, a whole earlier prompt, or half of one | Only the second are one conversation |
| The simulator | A recorded conversation, with a prompt that gets shorter | Sent turn for turn |
| The simulator | Two requests eight minutes apart, with the clock and with a counter that counts nobody | One start, and two |
| The simulator | Two requests twenty minutes apart, with the truth 25 and 2 minutes ahead | One start, and two |
| The simulator | One question an hour into an empty day, with and without new work seen coming | No wait and a server started a few minutes ahead, and a whole startup |
| The simulator | An agent due in a stretch in which it sends nothing | The truth does not count it |
| The simulator | Two agents due in the same second | They send in the order of the load. `make scale` prints the same 152 lines as before this change |
| The comparison | A dial with a cheaper position that is 1.5% slower, and one 2.1% slower | The first is taken and the second is not |
| The comparison | Every position slower than today. One that slows only the swarm, one only the people | The least slow. Neither |
| The comparison | The cost at a given wait | Read off the line between the two positions on either side, and not given outside them |
| The comparison | The three kinds of split as the command builds them | No run is in two of training, tuning and test. A held-out load is in neither of the first two and is all of the third. No recorded conversation is in two windows, and each window knows which day of the trace it begins on |
| The comparison | One small split run end to end: trained on agents that always return, tuned on five callers that never do, measured on one person's two requests | The model expects a return. It is scored on examples where nobody returned. Every way is tuned on five requests and measured on two. The truth is cheaper than a clock as long. The model's rows differ from the clock's. A second split with another model, measured on the same run, gets its own results |
| The comparison | A table printed from results whose tuning runs cost near $100 and test runs near $200 | Every row is the test runs' cost at the position the tuning runs chose |
| The chart | Today's clock at $1,550 and 8 s | Drawn where the axes put those numbers. One line for each way, no mark outside the axes |

Not tested: a model written to a file and read back (there is no file yet), training on a log from the real gateway, and anything outside the simulator.

Breaks that still pass every test, from the review's list. Four change nothing that can be seen: a chance exactly at the bar, own pause's upper limit (the list of conversations ends at thirty minutes anyway), the size of the stand-in, and API rows that carry a session, of which the published file has none. Five do: an agent held back by a stretch in which it sends nothing could send a minute late (`make scale` prints other numbers, and no test fails); the truth could leave out an agent whose request is waiting or running, or count it at the size of its first prompt; a recorded prompt that got shorter could be charged as wholly cached; and with both the truth and a counter set, either could be asked first, which no caller does.

## To repeat it

```
make scale-learn                                   # everything above, about three minutes
go run ./cmd/scalelearn -sweep                     # and every position of every dial, tuning and test
go run ./cmd/scalelearn -only recorded -thin 6     # one session in 30 of the real trace
go run ./cmd/scalelearn -only recorded -soon 20m   # guess twenty minutes ahead
go run ./cmd/scalelearn -chart docs/autoscaling-ml.svg
```
