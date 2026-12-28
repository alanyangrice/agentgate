------------------------------- MODULE Slots -------------------------------
(***************************************************************************)
(* Two gateways share one model server's slots through the ledger in      *)
(* Redis. This is a small model of that design, checked by TLC in every   *)
(* order the steps can happen in. Run it with "make model"; the skill     *)
(* .claude/skills/check-slot-model says how to read the result and when   *)
(* the model must change.                                                 *)
(*                                                                         *)
(* The promise: no model server runs more requests than it has slots.     *)
(* The harm when it breaks: the server slows every reply it is running,   *)
(* or pauses some and computes them again.                                *)
(*                                                                         *)
(* What each step stands for in the code:                                 *)
(*                                                                         *)
(*   Ask, Publish  the part of Line.dispatch before the ledger is called  *)
(*                 (internal/admission/line.go). It runs with the line    *)
(*                 locked, so it is one step.                             *)
(*   Script        syncScript, the Lua script in                          *)
(*                 internal/admission/redisstore/slots.go. Redis runs a   *)
(*                 script from start to end with nothing in between, so   *)
(*                 it is one step.                                        *)
(*   CallFails     the same call when it returns an error.                *)
(*   Reply         the part of Line.dispatch after the ledger answered.   *)
(*   Release       lease.Release, called from a request's own goroutine,  *)
(*                 so it can happen between any two other steps.          *)
(*   Probe...      Line.probe, which asks a ledger that was unreachable   *)
(*                 whether it is back, on a goroutine of its own.         *)
(*   Crash         kill -9 of a gateway. Its connections to the model     *)
(*                 server close, so its requests stop running.            *)
(*   Restart       a new gateway process, with a new name in the ledger.  *)
(*   Expire        a gateway's list in the ledger passes its use-by time  *)
(*                 (until_ms in the script).                              *)
(*                                                                         *)
(* What is left out: there is one model server, because the script counts *)
(* each server by itself. Tokens are left out. The script compares them   *)
(* in the same step as slots, but a running reply may grow past the limit *)
(* on purpose (Lease.Grow), so "never over" is not promised for tokens.   *)
(* The order of the waiting line is left out: the model lets any gateway  *)
(* ask at any time, which covers every order. A call from a gateway that  *)
(* then crashes is taken to reach Redis before the crash or not at all.   *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Gateways,        \* the gateways, such as {a, b}
    Limit,           \* the model server's slots
    MaxLeases,       \* how many slots one gateway process asks for in its life
    MaxLives,        \* how many times one gateway may be started
    RedisMayFail,    \* TRUE: Redis may go down, and a call may fail
    RedisMayForget,  \* TRUE: Redis may restart with nothing in it
    MayPause,        \* TRUE: a gateway may stall for longer than its lease
    Bug              \* "none", or the name of a mistake put in on purpose

VARIABLES
    up,       \* up[g]: the gateway process is running
    life,     \* life[g]: which start of g this is. With g it names the process
    next,     \* next[g]: how many leases this process has made (Line.leases)
    held,     \* held[g]: the leases this gateway counts as its own (Line.held)
    others,   \* others[g]: slots g believes other gateways hold (Line.others)
    alone,    \* alone[g]: g cannot reach the ledger and serves from held only
    unpub,    \* unpub[g]: held has changed since the ledger was told
    synced,   \* synced[g]: this process has had one answer from the ledger,
              \*   or one failure. Line.run asks once before it grants anything
    call,     \* call[g]: the ledger call Line.run has in flight
    probe,    \* probe[g]: the call Line.probe has in flight
    ledger,   \* ledger[<<g, life>>]: that process's list in Redis
    redisUp   \* Redis can be reached

vars == <<up, life, next, held, others, alone, unpub, synced, call, probe, ledger, redisUp>>

Ids   == 1..MaxLeases
Lives == 1..MaxLives
Keys  == Gateways \X Lives

NoCall  == [on |-> FALSE, list |-> {}, take |-> 0, done |-> FALSE, ok |-> FALSE, granted |-> FALSE, seen |-> 0]
NoProbe == [on |-> FALSE, list |-> {}, done |-> FALSE, seen |-> 0]
Gone    == [there |-> FALSE, fresh |-> FALSE, held |-> {}]

RECURSIVE Sum(_, _)
Sum(S, f) == IF S = {} THEN 0
             ELSE LET x == CHOOSE x \in S : TRUE IN f[x] + Sum(S \ {x}, f)

Me(g)      == <<g, life[g]>>
Counted(k) == ledger[k].there /\ ledger[k].fresh
Dead(k)    == ~up[k[1]] \/ life[k[1]] # k[2]

TypeOK ==
    /\ up \in [Gateways -> BOOLEAN]
    /\ life \in [Gateways -> Lives]
    /\ next \in [Gateways -> 0..MaxLeases]
    /\ held \in [Gateways -> SUBSET Ids]
    /\ others \in [Gateways -> Nat]
    /\ alone \in [Gateways -> BOOLEAN]
    /\ unpub \in [Gateways -> BOOLEAN]
    /\ synced \in [Gateways -> BOOLEAN]
    /\ \A g \in Gateways : call[g].take \in 0..MaxLeases /\ call[g].list \subseteq Ids
    /\ \A g \in Gateways : probe[g].list \subseteq Ids
    /\ \A k \in Keys : ledger[k].held \subseteq Ids
    /\ redisUp \in BOOLEAN

Init ==
    /\ up = [g \in Gateways |-> TRUE]
    /\ life = [g \in Gateways |-> 1]
    /\ next = [g \in Gateways |-> 0]
    /\ held = [g \in Gateways |-> {}]
    /\ others = [g \in Gateways |-> 0]
    /\ alone = [g \in Gateways |-> FALSE]
    /\ unpub = [g \in Gateways |-> FALSE]
    /\ synced = [g \in Gateways |-> FALSE]
    /\ call = [g \in Gateways |-> NoCall]
    /\ probe = [g \in Gateways |-> NoProbe]
    /\ ledger = [k \in Keys |-> Gone]
    /\ redisUp = TRUE

(***************************************************************************)
(* The script. Lists that are past their use-by time are deleted and do   *)
(* not count. The slot asked for is added only if the server has room,    *)
(* counting every gateway. The caller's own list is replaced.             *)
(***************************************************************************)
OthersHold(me) ==
    Sum({k \in Keys : k # me /\ Counted(k)}, [k \in Keys |-> Cardinality(ledger[k].held)])

Grants(me, list, take) ==
    /\ take # 0
    /\ (IF Bug = "script_ignores_others" THEN 0 ELSE OthersHold(me)) + Cardinality(list) < Limit

AfterScript(me, list, take) ==
    [k \in Keys |->
        IF k = me
            THEN [there |-> TRUE, fresh |-> TRUE,
                  held |-> list \cup (IF Grants(me, list, take) THEN {take} ELSE {})]
        ELSE IF ledger[k].there /\ ~ledger[k].fresh THEN Gone
        ELSE ledger[k]]

(***************************************************************************)
(* A gateway's steps.                                                     *)
(***************************************************************************)

\* A request is next in line and the gateway believes the server has room.
\* The slot is counted as taken at once. With a ledger it is given to the
\* request only after the ledger agrees.
Ask(g) ==
    /\ up[g] /\ synced[g] /\ ~call[g].on /\ next[g] < MaxLeases
    /\ Cardinality(held[g]) + (IF alone[g] THEN 0 ELSE others[g]) < Limit
    /\ LET id == next[g] + 1 IN
        /\ next' = [next EXCEPT ![g] = id]
        /\ held' = [held EXCEPT ![g] = @ \cup {id}]
        /\ call' = IF alone[g] THEN call
                   ELSE [call EXCEPT ![g] = [NoCall EXCEPT !.on = TRUE, !.list = held[g], !.take = id]]
    /\ unpub' = [unpub EXCEPT ![g] = FALSE]
    /\ UNCHANGED <<up, life, others, alone, synced, probe, ledger, redisUp>>

\* The gateway tells the ledger what it holds: when something changed, and
\* on a timer to renew its claim.
Publish(g) ==
    /\ up[g] /\ ~alone[g] /\ ~call[g].on
    /\ call' = [call EXCEPT ![g] = [NoCall EXCEPT !.on = TRUE, !.list = held[g]]]
    /\ unpub' = [unpub EXCEPT ![g] = FALSE]
    /\ UNCHANGED <<up, life, next, held, others, alone, synced, probe, ledger, redisUp>>

Script(g) ==
    /\ redisUp /\ call[g].on /\ ~call[g].done
    /\ LET c == call[g] IN
        /\ ledger' = AfterScript(Me(g), c.list, c.take)
        /\ call' = [call EXCEPT ![g] = [c EXCEPT !.done = TRUE, !.ok = TRUE,
                        !.granted = Grants(Me(g), c.list, c.take), !.seen = OthersHold(Me(g))]]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, probe, redisUp>>

\* The call returns an error. Redis may have run the script all the same.
CallFails(g) ==
    /\ call[g].on /\ ~call[g].done
    /\ ~redisUp \/ RedisMayFail
    /\ \/ UNCHANGED ledger
       \/ redisUp /\ ledger' = AfterScript(Me(g), call[g].list, call[g].take)
    /\ call' = [call EXCEPT ![g].done = TRUE, ![g].ok = FALSE]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, probe, redisUp>>

\* The gateway acts on the answer. A refused slot is given up. After an
\* error it serves from its own counts and the slot is kept.
Reply(g) ==
    /\ up[g] /\ call[g].on /\ call[g].done
    /\ LET c == call[g] IN
        IF c.ok
            THEN /\ others' = [others EXCEPT ![g] = c.seen]
                 /\ held' = [held EXCEPT ![g] =
                        IF c.take # 0 /\ ~c.granted /\ Bug # "refusal_ignored" THEN @ \ {c.take} ELSE @]
                 /\ UNCHANGED alone
            ELSE /\ alone' = [alone EXCEPT ![g] = TRUE]
                 /\ others' = [others EXCEPT ![g] = 0]
                 /\ UNCHANGED held
    /\ call' = [call EXCEPT ![g] = NoCall]
    /\ synced' = [synced EXCEPT ![g] = TRUE]
    /\ UNCHANGED <<up, life, next, unpub, probe, ledger, redisUp>>

\* The slot the ledger is being asked for is not with a request yet.
Pending(g) == IF call[g].on /\ call[g].take # 0 /\ Bug # "grant_before_answer" THEN {call[g].take} ELSE {}

\* A reply ends, for any reason, and its slot is given back.
Release(g) ==
    /\ up[g]
    /\ \E id \in held[g] \ Pending(g) :
        held' = [held EXCEPT ![g] = @ \ {id}]
    /\ unpub' = [unpub EXCEPT ![g] = (Bug # "release_not_published")]
    /\ UNCHANGED <<up, life, next, others, alone, synced, call, probe, ledger, redisUp>>

\* While alone, the gateway asks now and then whether the ledger is back.
\* It goes on granting slots from its own counts while it waits for the
\* answer, so the list the probe carries can be out of date when it lands.
ProbeSend(g) ==
    /\ up[g] /\ alone[g] /\ ~probe[g].on
    /\ probe' = [probe EXCEPT ![g] = [NoProbe EXCEPT !.on = TRUE, !.list = held[g]]]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, ledger, redisUp>>

ProbeScript(g) ==
    /\ redisUp /\ probe[g].on /\ ~probe[g].done
    /\ ledger' = AfterScript(Me(g), probe[g].list, 0)
    /\ probe' = [probe EXCEPT ![g].done = TRUE, ![g].seen = OthersHold(Me(g))]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, redisUp>>

ProbeFails(g) ==
    /\ probe[g].on /\ ~probe[g].done
    /\ ~redisUp \/ RedisMayFail
    /\ \/ UNCHANGED ledger
       \/ redisUp /\ ledger' = AfterScript(Me(g), probe[g].list, 0)
    /\ probe' = [probe EXCEPT ![g] = NoProbe]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, redisUp>>

\* The ledger is back. What the probe told it may be out of date, so the
\* gateway marks its list as not yet published.
ProbeReturn(g) ==
    /\ up[g] /\ probe[g].on /\ probe[g].done
    /\ alone' = [alone EXCEPT ![g] = FALSE]
    /\ others' = [others EXCEPT ![g] = probe[g].seen]
    /\ unpub' = [unpub EXCEPT ![g] = (Bug # "probe_trusts_its_list")]
    /\ probe' = [probe EXCEPT ![g] = NoProbe]
    /\ UNCHANGED <<up, life, next, held, synced, call, ledger, redisUp>>

Crash(g) ==
    /\ up[g]
    /\ up' = [up EXCEPT ![g] = FALSE]
    /\ held' = [held EXCEPT ![g] = {}]
    /\ others' = [others EXCEPT ![g] = 0]
    /\ alone' = [alone EXCEPT ![g] = FALSE]
    /\ unpub' = [unpub EXCEPT ![g] = FALSE]
    /\ synced' = [synced EXCEPT ![g] = FALSE]
    /\ call' = [call EXCEPT ![g] = NoCall]
    /\ probe' = [probe EXCEPT ![g] = NoProbe]
    /\ UNCHANGED <<life, next, ledger, redisUp>>

Restart(g) ==
    /\ ~up[g] /\ life[g] < MaxLives
    /\ up' = [up EXCEPT ![g] = TRUE]
    /\ life' = [life EXCEPT ![g] = @ + 1]
    /\ next' = [next EXCEPT ![g] = 0]
    /\ UNCHANGED <<held, others, alone, unpub, synced, call, probe, ledger, redisUp>>

(***************************************************************************)
(* Time and Redis.                                                        *)
(***************************************************************************)

\* A list passes its use-by time. A gateway that is running and can reach
\* Redis renews five times per lease, so its list does not run out unless
\* the gateway stalls (MayPause). A dead gateway's list always runs out,
\* and so does the list of one that cannot reach Redis.
Expire(k) ==
    /\ Counted(k) /\ Bug # "lists_never_expire"
    /\ Dead(k) \/ MayPause \/ alone[k[1]]
    /\ ledger' = [ledger EXCEPT ![k].fresh = FALSE]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, probe, redisUp>>

RedisDown ==
    /\ RedisMayFail /\ redisUp
    /\ redisUp' = FALSE
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, probe, ledger>>

RedisBack ==
    /\ ~redisUp
    /\ redisUp' = TRUE
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, probe, ledger>>

\* Redis restarts with nothing in it, as one without persistence does. It
\* can be back before any gateway has made a call, so no gateway notices.
RedisForgets ==
    /\ RedisMayForget
    /\ ledger' = [k \in Keys |-> Gone]
    /\ UNCHANGED <<up, life, next, held, others, alone, unpub, synced, call, probe, redisUp>>

Next ==
    \/ \E g \in Gateways :
        \/ Ask(g) \/ Publish(g) \/ Script(g) \/ CallFails(g) \/ Reply(g) \/ Release(g)
        \/ ProbeSend(g) \/ ProbeScript(g) \/ ProbeFails(g) \/ ProbeReturn(g)
        \/ Crash(g) \/ Restart(g)
    \/ \E k \in Keys : Expire(k)
    \/ RedisDown \/ RedisBack \/ RedisForgets

\* Time does pass: a list that may run out does run out in the end.
Spec == Init /\ [][Next]_vars /\ \A k \in Keys : WF_vars(Expire(k))

(***************************************************************************)
(* What is promised.                                                      *)
(***************************************************************************)

\* The requests of one gateway that are running on the model server.
Running(g) == IF up[g] THEN held[g] \ Pending(g) ELSE {}
Total == Sum(Gateways, [g \in Gateways |-> Cardinality(Running(g))])

\* The model server never runs more requests than it has slots. Promised
\* while Redis is reachable, keeps what it is told, and no gateway stalls.
NoOverfill == Total <= Limit

\* One gateway alone never gives out more than the server's slots, whatever
\* happens to Redis.
OwnLimit == \A g \in Gateways : Cardinality(Running(g)) <= Limit

\* So the worst case, with Redis gone, is every gateway filling the server
\* once over.
Bounded == Total <= Limit * Cardinality(Gateways)

\* When a gateway has nothing to tell the ledger and nothing in flight, the
\* ledger holds exactly that gateway's slots. This is what lets the other
\* gateway trust the count it reads there.
InStep ==
    \A g \in Gateways :
        (up[g] /\ synced[g] /\ ~alone[g] /\ ~call[g].on /\ ~unpub[g])
            => (Counted(Me(g)) /\ ledger[Me(g)].held = held[g])

\* A dead gateway's slots do not stay taken for ever.
DeadSlotsComeFree == \A k \in Keys : (Dead(k) /\ Counted(k)) ~> ~Counted(k)
=============================================================================
