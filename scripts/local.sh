#!/usr/bin/env bash
# Runs the real programs on this machine: two gateways, the front door
# before them, and two fake model servers. In "run" and "verify" the model
# servers register themselves with both gateways. In "load" there is one
# gateway unless LOAD_GATEWAYS says otherwise, and the model servers are
# listed in its config file, so both ways onto the list are run for real.
#
# "load" can be given another shape, to compare routing settings by the
# numbers it prints at the end (docs/design.md, "Routing"):
#   LOAD_SERVERS, LOAD_SLOTS, LOAD_CACHE_TOKENS   how many model servers,
#       and the slots and memory of each (default 2, 8 and 8000)
#   LOAD_AGENTS   how many agents run at once (default 20)
#   LOAD_REPLY_SPEED, LOAD_READ_SPEED   tokens a second at which a model
#       server writes its reply and reads prompt it has not cached
#       (default 200 and 20000)
#   DURATION      how long the load runs (default 20s)
#   THINK         seconds each agent pauses between turns, as a real agent
#       does while it runs a tool (default none: every agent always asks)
#   MOVE_MARGIN   routing.move_margin in the gateway's config
#   LOAD_BROKEN=1 the first model server answers 500 to every request for
#       the whole run, to see what a broken server costs
#   SET_ASIDE_AFTER   upstream.set_aside_after in the gateway's config
#   LOAD_GATEWAYS=2   run a second gateway and put the front door before
#       both, as two gateways are meant to be run (docs/design.md, "Two
#       gateways"). With LOAD_SPREAD=both the load skips the front door and
#       alternates between the two gateways, to measure that alternative.
#       With REDIS_URL the gateways record their slots in that Redis. An
#       address nothing listens on, such as redis://127.0.0.1:1/0, shows
#       what they do while Redis is down
#   LOAD_FAR=2    the last two model servers are in another cloud: they are
#       reached over a link that holds everything for LOAD_DELAY_MS
#       (default 15) in each direction, and they put themselves on the
#       gateway's list with heartbeats that cross it, so the gateway learns
#       how far away they are (docs/design.md, note 16)
#
#   scripts/local.sh run      start them and leave them running until Ctrl-C
#   scripts/local.sh verify   start them, check the request path from outside
#                             with curl, and stop them
#   scripts/local.sh load     start them, run the k6 load test against them,
#                             check that nothing is left held, and stop them
#
# "verify" is the proof that the programs work as built, not only that
# their tests pass. Run it before saying a change to the request path works.
set -euo pipefail
cd "$(dirname "$0")/.."

mode="${1:-}"
case "$mode" in
  run)    gw=8080;  f1=9001;  f2=9002;  as=8090 ;;
  verify) gw=18080; f1=19001; f2=19002; as=18090 ;;
  load)   gw=28080; f1=29001; f2=29002; as=28090 ;;
  *) echo "usage: $0 run|verify|load" >&2; exit 2 ;;
esac

work="$(mktemp -d)"
pids=()
ports=("$f1" "$f2") # of the model servers
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  # The autoscaler leaves the servers it started running when it is
  # stopped, on purpose. They are this run's own, so they are stopped here.
  pkill -f "^$work/fakeserver " 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

go build -o "$work/" ./cmd/...
url="http://127.0.0.1:$gw"
sed -e "s/:8080/:$gw/" config.example.yaml > "$work/config.yaml"
if [ "$mode" = load ] && [ -n "${REDIS_URL:-}" ]; then
  printf 'redis:\n  url: "%s"\n' "$REDIS_URL" >> "$work/config.yaml"
fi
if [ "$mode" = verify ] && [ -n "${REDIS_URL:-}" ]; then
  # Given a Redis, verify runs every check through the Redis-backed waiting
  # line. The short lease keeps "wait for a crashed gateway's slots" quick.
  printf 'redis:\n  url: "%s"\n  lease_ttl_seconds: 2\n' "$REDIS_URL" >> "$work/config.yaml"
fi

# Each model server tells the gateway its own address and size: 2 requests
# at once and 200,000 tokens of memory. It reads prompt at the speed the
# gateway's routing rule is told to expect.
# In run and verify there are two gateways, and each server registers with
# both.
register="$url"
if [ "$mode" != load ]; then register="$url,http://127.0.0.1:$((gw + 1))"; fi
fake=(-reply-tokens 20 -tokens-per-second 100 -prompt-tokens-per-second 5000 -cache-tokens 200000 -slots 2 -register "$register" -server-key dev-server-key)
if [ "$mode" = verify ]; then
  # Quick heartbeats and a short limit, so that waiting for a killed server
  # to be dropped does not slow the checks down.
  sed -i -e "s/drop_after: 3s/drop_after: 2s/" -e "s/set_aside_for: 5s/set_aside_for: 2s/" "$work/config.yaml"
  # Let a request wait for a server when none is listed, for the last check.
  sed -i "s/# wait_for_server_seconds: 240/wait_for_server_seconds: 30/" "$work/config.yaml"
  grep -q "^  wait_for_server_seconds: 30" "$work/config.yaml" || { echo "config.example.yaml has no wait_for_server_seconds line to switch on" >&2; exit 1; }
  # A gateway told to stop takes new requests for two more seconds, not
  # five, so that the checks which stop one do not wait long.
  echo "shutdown_handover: 2s" >> "$work/config.yaml"
  fake+=(-heartbeat 200ms)
fi
if [ "$mode" = load ]; then
  # Many slots and little memory, so that tokens and not slots decide how
  # many requests run at once. The gateway is told each server holds 8,000
  # tokens, and by default the fake servers really do. Set
  # FAKE_CACHE_TOKENS lower to see what an overfilled server does. That is
  # why these servers are listed in the config and do not register: a
  # server that registers reports its true size.
  memory="${LOAD_CACHE_TOKENS:-8000}"
  # The far servers register themselves, so the first one that does is
  # numbered after the last one in the config file.
  near=$((${LOAD_SERVERS:-2} - ${LOAD_FAR:-0}))
  echo "servers:" >> "$work/config.yaml"
  for i in $(seq "${LOAD_SERVERS:-2}"); do
    ports[i-1]=$((f1 + i - 1))
    [ "$i" -le "$near" ] || continue
    echo "  - {id: fake-$i, url: \"http://127.0.0.1:${ports[i-1]}\", slots: ${LOAD_SLOTS:-8}, cache_tokens: $memory}" >> "$work/config.yaml"
  done
  # These servers read faster than the ones "make run" starts, and the
  # routing rule is told so.
  read_speed="${LOAD_READ_SPEED:-20000}"
  sed -i -e "s/prompt_tokens_per_second: 5000/prompt_tokens_per_second: $read_speed/" \
    ${MOVE_MARGIN:+-e "s/move_margin: .*/move_margin: $MOVE_MARGIN/"} \
    ${SET_ASIDE_AFTER:+-e "s/set_aside_after: .*/set_aside_after: $SET_ASIDE_AFTER/"} "$work/config.yaml"
  fake=(-reply-tokens 64 -tokens-per-second "${LOAD_REPLY_SPEED:-200}" -prompt-tokens-per-second "$read_speed" -cache-tokens "${FAKE_CACHE_TOKENS:-$memory}")
fi
start_fake() { # start_fake <number> <port>: runs one model server and sets $fake_pid
  # The first server says it is in one cloud and the rest say another, so
  # that the gateway's list shows both.
  local cloud=azure; [ "$1" = 1 ] && cloud=aws
  local where=(-url "http://127.0.0.1:$2")
  if [ "$mode" = load ] && [ "$1" -gt "$near" ]; then
    # A server in the far cloud. The gateway reaches it through the link,
    # on the port 100 above its own, and its heartbeats cross the link too.
    where=(-url "http://127.0.0.1:$(($2 + 100))" -register "http://127.0.0.1:$((gw + 20))" -server-key dev-server-key -slots "${LOAD_SLOTS:-8}")
  fi
  "$work/fakeserver" -addr "127.0.0.1:$2" -id "fake-$1" -cloud "$cloud" "${fake[@]}" "${where[@]}" 2>> "$work/fake-$1.log" &
  fake_pid=$!; pids+=("$fake_pid")
}
start_fake 1 "$f1"; fake1=$fake_pid
start_fake 2 "$f2"; fake2=$fake_pid
for i in $(seq 3 "${#ports[@]}"); do start_fake "$i" "${ports[i-1]}"; done
"$work/gateway" -config "$work/config.yaml" 2> "$work/gateway.log" & pids+=($!)
if [ "$mode" = load ] && [ "${LOAD_FAR:-0}" -gt 0 ]; then
  # The link between the two clouds: one way in for the far servers'
  # heartbeats, and one way out to each far server.
  forwards=(-forward "127.0.0.1:$((gw + 20))=127.0.0.1:$gw")
  for i in $(seq $((near + 1)) "${LOAD_SERVERS:-2}"); do
    forwards+=(-forward "127.0.0.1:$((ports[i-1] + 100))=127.0.0.1:${ports[i-1]}")
  done
  "$work/link" -delay "${LOAD_DELAY_MS:-15}ms" -control "127.0.0.1:$((gw + 21))" "${forwards[@]}" 2> "$work/link.log" & pids+=($!)
fi
gateways=("$url") # every gateway's address
start_second_gateway() { # the same config on the next port; sets $second and $url2
  url2="http://127.0.0.1:$((gw + 1))"
  sed "s/^listen: .*/listen: \":$((gw + 1))\"/" "$work/config.yaml" > "$work/config-2.yaml"
  "$work/gateway" -config "$work/config-2.yaml" 2> "$work/gateway-2.log" & second=$!; pids+=("$second")
  gateways+=("$url2")
}
start_front_door() { # one address for both gateways, the first one preferred; sets $door
  door="http://127.0.0.1:$((gw + 2))"
  "$work/frontdoor" -listen "127.0.0.1:$((gw + 2))" -gateways "$url,$url2" "$@" 2> "$work/frontdoor.log" & pids+=($!)
}
clients="$url" # where the load is sent
if [ "$mode" = load ] && [ "${LOAD_GATEWAYS:-1}" = 2 ]; then
  start_second_gateway
  start_front_door
  if [ "${LOAD_SPREAD:-}" = both ]; then clients="$url,$url2"; else clients="$door"; fi
fi
if [ "$mode" = verify ]; then
  # A second gateway stands by through every check. The front door is
  # started for the checks at the end, which are about the two together.
  start_second_gateway
fi
if [ "$mode" = run ]; then
  start_second_gateway
  start_front_door
fi

key="dev-laptop-key"
snapshot() { curl -s "${1:-$url}/debug/admission" -H "Authorization: Bearer $key"; }
listed() { local snap; snap="$(snapshot)"; grep -q "\"id\":\"$1\"" <<<"$snap"; }
for _ in $(seq 100); do
  up=yes
  for port in "${ports[@]}"; do curl -sf "http://127.0.0.1:$port/health" || up=no; done
  for g in "${gateways[@]}" ${door:-}; do curl -sf "$g/healthz" >/dev/null || up=no; done
  for i in $(seq "${#ports[@]}"); do listed "fake-$i" || up=no; done
  [ "$up" = yes ] && break
  sleep 0.1
done

if [ "$mode" = run ]; then
  cat <<EOF
Two gateways on $url and $url2, the front door for both on $door, and
fake model servers on ports $f1 and $f2. Clients use the front door. Try:

  curl -N $door/v1/chat/completions \\
    -H "Authorization: Bearer $key" \\
    -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}'

  curl -s $url/debug/admission -H "Authorization: Bearer $key"
  curl -s $url/metrics | grep ^gateway_

The model servers registered themselves with both gateways. Stop one (its
process is "fakeserver -addr 127.0.0.1:$f1") and it leaves the list above
within 3 s.

The front door sends every request to the first gateway while it is
healthy. Which one is in use, and what happens when you kill it:

  curl -s $door/frontdoor/status
  pkill -f "gateway -config $work/config.yaml"

Ctrl-C stops everything.
EOF
  tail -f "$work/gateway.log"
  exit 0
fi

fail() {
  echo "FAIL: $1" >&2
  echo "--- gateway log ---" >&2; tail -n 20 "$work/gateway.log" >&2
  exit 1
}
pass() { echo "ok   $1"; }
chat() { # chat <curl options...> -- sends a streamed chat request
  curl -sN "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}' "$@"
}
ask() { # ask <question> -- a streamed chat request that opens a conversation of its own
  curl -sN "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d "{\"model\":\"fake-model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"$1\"}]}"
}
whole() { # whole <reply> <tokens> -- the reply has that many tokens, each once, then [DONE], and no error
  local tokens; tokens="$(grep -o '"content":"tok[0-9]* "' <<<"$1")"
  [ "$(wc -l <<<"$tokens")" = "$2" ] && [ "$(sort -u <<<"$tokens" | wc -l)" = "$2" ] \
    && [ "$(tail -n 1 <<<"$1")" = "data: [DONE]" ] && ! grep -q '"error"' <<<"$1"
}
wait_until() { # wait_until <description> <command...>
  local what="$1"; shift
  for _ in $(seq 50); do "$@" && return 0; sleep 0.1; done
  fail "timed out waiting until $what"
}
# The helpers below read a whole answer before searching it. Piping curl
# straight into "grep -q" can fail under pipefail when grep exits early.
idle() { # no gateway counts a slot as held
  local g snap
  for g in "${gateways[@]}"; do
    snap="$(snapshot "$g")"
    if grep -q '"slots_in_use":[1-9]' <<<"$snap"; then return 1; fi
  done
}
stats() { curl -s "http://127.0.0.1:$1/fake/stats"; }
slow() { # make a fake server's replies long enough to interrupt
  curl -sf -X PUT "http://127.0.0.1:$1/fake/behavior" -d '{"reply_tokens":100000,"tokens_per_second":50}'
}
fast() { # and short again
  curl -sf -X PUT "http://127.0.0.1:$1/fake/behavior" -d '{"reply_tokens":20,"tokens_per_second":100,"prompt_tokens_per_second":5000}'
}
two_seconds() { # a reply of 100 tokens that takes two seconds
  curl -sf -X PUT "http://127.0.0.1:$1/fake/behavior" -d '{"reply_tokens":100,"tokens_per_second":50,"prompt_tokens_per_second":5000}'
}
busy() { local st; st="$(stats "$1")"; grep -q '"in_flight":1' <<<"$st"; }
started() { stats "$1" | grep -o '"started":[0-9]*' | cut -d: -f2; }
# shows <id> <state> [running]: GET /debug/servers lists the server in that
# state, and with that many tries running on it if a number is given.
shows() {
  local page; page="$(curl -s "$url/debug/servers" -H "Authorization: Bearer $key")"
  grep -q "\"id\":\"$1\"[^}]*\"state\":\"$2\",\"running\":${3:-[0-9]*}" <<<"$page"
}
failed_on() { # failed_on <id>: how many tries /metrics counts as failed on that server
  local n; n="$(curl -s "$url/metrics" | sed -n "s/^gateway_server_failures_total{server=\"$1\"} //p")"; echo "${n:-0}"
}

# ---- load ----

if [ "$mode" = load ]; then
  if [ -n "${LOAD_BROKEN:-}" ]; then
    curl -sf -X PUT "http://127.0.0.1:$f1/fake/behavior" -d '{"fail_status":500}'
    echo "note the model server fake-1 answers 500 to every request"
  fi
  # k6 is built from source the first time, which takes a minute or two.
  # Set K6 to use an installed one, for example K6=k6.
  ${K6:-go run go.k6.io/k6@v1.8.3} run --quiet --no-usage-report -e "GATEWAY_URL=$clients" -e "AGENTS=${LOAD_AGENTS:-20}" ${THINK:+-e "THINK=$THINK"} test/load/chat.js \
    || fail "the k6 load test did not pass"
  pass "k6: no request failed and every reply arrived whole"

  wait_until "no slot or token is held after the load" idle
  pass "no slot or token is held after the load"

  metrics="$(for g in "${gateways[@]}"; do curl -s "$g/metrics"; done)"
  sum() { awk -v name="$1" '$1 ~ "^" name "(\\{|$)" { total += $NF } END { print total + 0 }' <<<"$metrics"; }
  finished="$(sum gateway_requests_total)"
  completed="$(awk '/^gateway_requests_total\{outcome="completed"/ { total += $NF } END { print total + 0 }' <<<"$metrics")"
  [ "$finished" -gt 0 ] && [ "$finished" = "$completed" ] \
    || fail "the gateway finished $finished requests and only $completed completed: $(grep ^gateway_requests_total <<<"$metrics")"
  pass "the gateway counts all $finished requests as completed"

  started=0; whole=0; waited=0; preempted=0
  count() { grep -o "\"$1\":[0-9]*" <<<"$st" | cut -d: -f2; }
  for port in "${ports[@]}"; do
    st="$(stats "$port")"
    grep -q '"in_flight":0' <<<"$st" && grep -q '"tokens_held":0' <<<"$st" \
      || fail "the model server on port $port is still working on something: $st"
    # No client leaves during the load, so a server must never have had
    # more requests at once than the slots the gateway was told it has.
    peak="$(count peak_in_flight)"
    [ -n "$peak" ] || fail "the model server on port $port does not report its peak: $st"
    most=$((peak > ${most:-0} ? peak : ${most:-0}))
    started=$((started + $(count started))); whole=$((whole + $(count completed)))
    waited=$((waited + $(count waited))); preempted=$((preempted + $(count preemptions)))
  done
  # The totals are checked after the loop, so that a run that overfills on
  # purpose (two gateways on their own counts, Redis unreachable) ends with
  # all its numbers in one line.
  [ "$waited" = 0 ] && [ "$preempted" = 0 ] && [ "$most" -le "${LOAD_SLOTS:-8}" ] \
    || fail "the model servers were given more than they can hold, which admission should prevent: $waited requests waited inside one and $preempted were preempted, of $started started, and one worked on $most at once with ${LOAD_SLOTS:-8} slots"
  [ "$started" = "$finished" ] && [ "$whole" = "$finished" ] \
    || fail "the gateway finished $finished requests, and the model servers started $started and completed $whole"
  pass "the model servers started and completed the same $finished requests, and are idle"
  pass "no model server ran out of memory (no request waited inside one, none preempted)"
  pass "no model server worked on more requests at once than its ${LOAD_SLOTS:-8} slots (the most was $most)"

  # Not checks: the numbers the routing rule is there to move. The share of
  # prompt tokens the model servers already held, and how long the first
  # token of a reply took on average.
  cached="$(sum gateway_cached_prompt_tokens_total)"; prompt="$(sum gateway_prompt_tokens_total)"
  echo "note cached prompt tokens: $cached of $prompt ($((100 * ${cached%.*} / ${prompt%.*}))%)"
  for source in swarm laptop; do
    awk -v s="$source" '$1 == "gateway_time_to_first_token_seconds_sum{source=\"" s "\"}" { sum += $NF }
      $1 == "gateway_time_to_first_token_seconds_count{source=\"" s "\"}" { n += $NF }
      END { if (n > 0) printf "note time to first token, %s: %.0f ms on average over %d replies\n", s, 1000 * sum / n, n }' <<<"$metrics"
  done
  # What failing model servers cost: tries that failed and had to be made
  # again elsewhere. The circuit breaker is there to keep this number small.
  awk '/^gateway_server_failures_total/ { gsub(/.*server="|"}/, "", $1); printf "note failed tries on %s: %d\n", $1, $NF }' <<<"$metrics"
  echo "load: all checks passed"
  exit 0
fi

# ---- verify ----

[ "$(curl -s "$url/healthz")" = ok ] || fail "the gateway is not healthy"
pass "gateway is up"

! grep -q '^servers:' "$work/config.yaml" && listed fake-1 && listed fake-2 \
  || fail "the two model servers are not on the gateway's list by their own heartbeats: $(snapshot)"
pass "both model servers registered themselves; the gateway's config file names none"

# Each server's heartbeats say which cloud it is in, and how long they take
# to reach the gateway and come back. On one machine that is well under a
# millisecond, and it is above zero once a heartbeat has been timed.
where() { # where <id> <cloud>: /debug/servers shows the server in that cloud, with a delay above zero
  local page; page="$(curl -s "$url/debug/servers" -H "Authorization: Bearer $key")"
  grep -q "\"id\":\"$1\"[^}]*\"cloud\":\"$2\",\"delay_ms\":[0-9.e-]*[1-9]" <<<"$page"
}
both_placed() { where fake-1 aws && where fake-2 azure; }
wait_until "/debug/servers shows fake-1 in aws and fake-2 in azure, each with a measured delay" both_placed
pass "each model server tells the gateway its cloud and its measured delay: $(curl -s "$url/debug/servers" -H "Authorization: Bearer $key" | grep -o '"cloud":"[a-z]*","delay_ms":[0-9.e-]*' | tr '\n' ' ')"

code="$(curl -s -o /dev/null -w '%{http_code}' "$url/v1/chat/completions" -d '{}')"
[ "$code" = 401 ] || fail "a request with no key got $code, want 401"
pass "a request with no key is refused (401)"

out="$(chat)"
grep -q '"content":"tok0 "' <<<"$out" && grep -q '"content":"tok19 "' <<<"$out" && [ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] \
  || fail "the streamed reply is not complete; it ends: $(tail -c 300 <<<"$out")"
pass "a streamed reply arrives whole, 20 tokens then [DONE]"
wait_until "the slot is free after a finished reply" idle
pass "the slot is free after the reply"

slow "$f1"; slow "$f2"
chat --max-time 1 >/dev/null || true # the client gives up after one second
canceled() { local all; all="$(stats "$f1")$(stats "$f2")"; grep -q '"canceled":1' <<<"$all"; }
wait_until "the model server stops generating for a client that left" canceled
wait_until "the slot is free after a client left" idle
pass "a client that disconnects stops generation and frees its slot"

# Routing. An agent's first turn lands on one of the two servers, which is
# then its home. One of the home's two slots is kept busy, so the other
# server is the emptier one. The agent's second turn must go home all the
# same, because only the home has read the first turn.
fast "$f1"; fast "$f2"
turn() { # turn <messages> <curl options...> -- one streamed turn of a conversation
  local messages="$1"; shift
  curl -sN "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d "{\"model\":\"fake-model\",\"stream\":true,\"stream_options\":{\"include_usage\":true},\"messages\":$messages}" "$@"
}
first='[{"role":"system","content":"You are a coding agent. Follow the rules of this repository."},{"role":"user","content":"Fix the failing test in the parser."}'
was="$(started "$f1")"
turn "$first]" >/dev/null
if [ "$(started "$f1")" -gt "$was" ]; then home=$f1; other=$f2; else home=$f2; other=$f1; fi
slow "$home"
turn "$first]" --max-time 2 >/dev/null & long=$! # this client hangs up after two seconds
wait_until "a long reply is running on the agent's home server" busy "$home"
fast "$home"
home_was="$(started "$home")"; other_was="$(started "$other")"
out="$(turn "$first,{\"role\":\"assistant\",\"content\":\"I will run the tests.\"},{\"role\":\"user\",\"content\":\"Tool result: 2 passed, 1 failed.\"}]")"
[ "$(started "$home")" = $((home_was + 1)) ] && [ "$(started "$other")" = "$other_was" ] \
  || fail "an agent's second turn did not go to the server that read its first: home $home_was -> $(started "$home"), other $other_was -> $(started "$other")"
cached="$(grep -o '"cached_tokens":[0-9]*' <<<"$out" | cut -d: -f2)"
[ "${cached:-0}" -gt 0 ] || fail "the model server found none of the second turn in its cache: $(tail -c 300 <<<"$out")"
pass "an agent's next turn goes to the server that read the last one, though the other is emptier ($cached tokens found in its cache)"
snap="$(snapshot)"
grep -q '"longest_wait_seconds":' <<<"$snap" && grep -q '"conversations":\[{"id":"[0-9]*","prompt_tokens":[1-9][0-9]*,"seconds_since_seen":' <<<"$snap" \
  || fail "/debug/admission does not report the conversations seen and the longest wait: $snap"
pass "/debug/admission reports each conversation seen and its size, and the longest wait, for an autoscaler to read"
wait "$long" || true
wait_until "the slot of the long reply is free" idle
slow "$f1"; slow "$f2"

if [ -n "${REDIS_URL:-}" ]; then
  # The second gateway, on the same Redis, takes a request and is then
  # killed. The first gateway must count that slot as held, and must see it
  # come free by itself when the dead gateway's lease runs out.
  (url="$url2"; chat >/dev/null) &
  held() { local snap; snap="$(snapshot)"; grep -q '"slots_in_use":1' <<<"$snap"; }
  wait_until "the first gateway counts the slot the second one holds" held
  pass "with Redis, a slot held by a second gateway counts at the first one"
  kill -9 "$second"; wait "$second" 2>/dev/null || true
  held || fail "the slot of a gateway killed a moment ago is free already; its lease should still hold it"
  wait_until "the killed gateway's slot is free once its lease runs out" idle
  pass "with Redis, a gateway killed with kill -9 frees its slot when its 2 s lease runs out"
  generating() { local all; all="$(stats "$f1")$(stats "$f2")"; grep -q '"in_flight":[1-9]' <<<"$all"; }
  wait_until "the model servers have stopped working for the killed gateway" eval "! generating"
  gateways=("$url"); start_second_gateway
  wait_until "the second gateway is up again" curl -sf -o /dev/null "$url2/healthz"
fi

# A model server is killed in the middle of a reply, after part of it has
# reached the client. The other server is asked to write on from that part,
# and the client must hold one whole reply: 100 tokens, each once, then
# [DONE], and no error.
two_seconds "$f1"; two_seconds "$f2"
chat > "$work/cut.txt" & client=$!
wait_until "a model server is generating" eval "busy $f1 || busy $f2"
wait_until "reply text has reached the client" grep -q '"content":"tok' "$work/cut.txt"
if busy "$f1"; then victim=$fake1; else victim=$fake2; fi
kill -9 "$victim"; wait "$victim" 2>/dev/null || true
# Two more requests arrive at once, while the dead server is still on the
# list. It was the last to read this conversation, so both are sent there
# first, are refused, and have to be retried on the other server.
chat > "$work/retry-1.txt" & first=$!
chat > "$work/retry-2.txt" & second=$!
wait "$client" "$first" "$second" || true # returning at all shows no request hung
if [ "$victim" = "$fake1" ]; then dead=fake-1; dead_n=1; dead_port=$f1; alive=$f2; else dead=fake-2; dead_n=2; dead_port=$f2; alive=$f1; fi
whole "$(cat "$work/cut.txt")" 100 \
  || fail "after its model server was killed mid-reply, the client does not hold one whole reply; it ends: $(tail -c 300 "$work/cut.txt")"
grep -q '"continued":1' <<<"$(stats "$alive")" || fail "the model server that lived was not asked to write the reply on: $(stats "$alive")"
grep -q '^gateway_reply_resumes_total{source="laptop"} 1$' <<<"$(curl -s "$url/metrics")" \
  || fail "/metrics does not count one reply carried on: $(curl -s "$url/metrics" | grep ^gateway_reply_resumes_total)"
wait_until "the slot is free after the model server died" idle
pass "a model server killed mid-reply is hidden from the client: the other one writes on, and the reply arrives whole, each token once"

failures() { failed_on "$dead"; }
for file in "$work/retry-1.txt" "$work/retry-2.txt"; do
  whole "$(cat "$file")" 100 || fail "with one model server dead, a reply is not whole; it ends: $(tail -c 300 "$file")"
done
before="$(failures)"
[ "${before:-0}" -ge 2 ] || fail "/metrics counts ${before:-0} failed tries on $dead, want the killed reply and at least one refused try"
pass "with one model server dead and still listed, new requests are retried on the other and arrive whole"

# The dead server sends no more heartbeats, so the gateway takes it off its
# list. From then on no request is tried on it, so none pays for a retry.
gone() { ! listed "$dead"; }
wait_until "the killed model server is off the gateway's list" gone
pass "a killed model server is dropped from the list once its heartbeats stop"
fast "$alive"
out="$(chat)"
[ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] || fail "with the dead server dropped, a reply is not whole; it ends: $(tail -c 300 <<<"$out")"
[ "$(failures)" = "$before" ] || fail "a request was tried on $dead after it was dropped: $(failures) failed tries, was $before"
pass "once it is dropped, no request is tried on it"

start_fake "$dead_n" "$dead_port"
wait_until "the model server that was started again is on the list" listed "$dead"
pass "a model server that is started again registers itself and is listed again"

metrics="$(curl -s "$url/metrics")"
for line in 'outcome="completed",source="laptop"} 7' 'outcome="canceled",source="laptop"} 2'; do
  grep -q "^gateway_requests_total{$line$" <<<"$metrics" \
    || fail "/metrics has no gateway_requests_total{$line: $(grep ^gateway_requests_total <<<"$metrics")"
done
! grep -q '^gateway_requests_total{outcome="server_failed"' <<<"$metrics" \
  || fail "/metrics counts a failed request, and no client saw one: $(grep ^gateway_requests_total <<<"$metrics")"
pass "/metrics counts seven completed and two canceled requests, and none failed"

# The numbers a dashboard draws. The gateway's page shows the line and the
# servers as they are now, and GET /debug/targets is the list Prometheus
# reads to find the model servers, which each report vLLM's own numbers.
for line in 'gateway_waiting_requests 0' 'gateway_servers{cloud="aws",state="serving"} 1' 'gateway_servers{cloud="azure",state="serving"} 1' \
    'gateway_servers{cloud="azure",state="draining"} 0' 'gateway_server_slots{cloud="aws",server="fake-1"} 2' 'gateway_server_slots_in_use{server="fake-2"} 0'; do
  grep -qxF "$line" <<<"$metrics" || fail "/metrics has no line \"$line\": $(grep -E '^gateway_(waiting|servers|server_slots)' <<<"$metrics")"
done
if [ -n "${REDIS_URL:-}" ]; then
  grep -qx 'gateway_ledger_reachable 1' <<<"$metrics" || fail "/metrics does not say that Redis answers: $(grep ^gateway_ledger <<<"$metrics")"
else
  ! grep -q '^gateway_ledger_reachable' <<<"$metrics" || fail "/metrics reports on a ledger, and this gateway has none"
fi
targets="$(curl -s "$url/debug/targets" -H "Authorization: Bearer $key")"
[ "$(curl -s -o /dev/null -w '%{http_code}' "$url/debug/targets")" = 401 ] || fail "/debug/targets answers without a gateway key"
# written adds up the reply tokens the model servers say they have written.
written() {
  local port page total=0
  for port in "$f1" "$f2"; do
    page="$(curl -s "http://127.0.0.1:$port/metrics")"
    total=$((total + $(sed -n 's/^vllm:generation_tokens_total{.*} //p' <<<"$page")))
  done
  echo "$total"
}
for port in "$f1" "$f2"; do
  grep -q "\"targets\":\[\"127.0.0.1:$port\"\]" <<<"$targets" || fail "/debug/targets does not list the model server on port $port: $targets"
  page="$(curl -s "http://127.0.0.1:$port/metrics")"
  grep -q '^vllm:num_requests_running{engine="0",model_name="fake-model"} 0$' <<<"$page" \
    || fail "the model server on port $port does not report vllm:num_requests_running: $(grep ^vllm <<<"$page")"
done
before="$(written)"
out="$(chat)"
[ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] || fail "a reply is not whole; it ends: $(tail -c 300 <<<"$out")"
[ "$(($(written) - before))" = 20 ] || fail "after one reply of 20 tokens the model servers report $(($(written) - before)) more tokens written, want 20"
pass "/metrics shows the line and the servers by cloud and state, /debug/targets lists the servers for Prometheus, and each reports its work under vLLM's names"

# Distance. A third model server joins as if from another cloud: it and the
# gateway reach each other only through a link that holds everything for
# 20 ms in each direction. Twelve short questions follow, each one a
# conversation of its own. Reading one takes a few milliseconds on any
# server and the far server adds 40 ms, so all twelve must be answered by
# the two servers beside the gateway. With the delay left out, the hash that
# spreads new conversations would send about four of them to the far server.
f3=$((f2 + 1))
"$work/link" -delay 20ms -control "127.0.0.1:$((gw + 21))" -forward "127.0.0.1:$((gw + 20))=127.0.0.1:$gw" \
  -forward "127.0.0.1:$((f3 + 100))=127.0.0.1:$f3" 2> "$work/link.log" & link_pid=$!; pids+=("$link_pid")
"$work/fakeserver" -addr "127.0.0.1:$f3" -id fake-far -cloud azure "${fake[@]}" -heartbeat 250ms \
  -url "http://127.0.0.1:$((f3 + 100))" -register "http://127.0.0.1:$((gw + 20))" 2>> "$work/fake-far.log" & far_pid=$!; pids+=("$far_pid")
far_away() { # the gateway shows the far server at least 40 ms away
  local page; page="$(curl -s "$url/debug/servers" -H "Authorization: Bearer $key")"
  grep -q '"id":"fake-far"[^}]*"cloud":"azure","delay_ms":[4-9][0-9][.,]' <<<"$page"
}
wait_until "the gateway shows fake-far in azure, 40 ms or more away" far_away
wait_until "no slot is held before the short questions" idle
fast "$f1"; fast "$f2"; fast "$f3"
near_was=$(($(started "$f1") + $(started "$f2")))
for i in $(seq 12); do
  out="$(ask "Short question $i: what is $i plus $i?")"
  [ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] || fail "short question $i was not answered whole: $(tail -c 200 <<<"$out")"
done
near_got=$(($(started "$f1") + $(started "$f2") - near_was)); far_got="$(started "$f3")"
[ "$near_got" = 12 ] && [ "$far_got" = 0 ] \
  || fail "of 12 short questions the servers beside the gateway answered $near_got and the far one $far_got, want 12 and 0"
pass "a short question is answered by a server beside the gateway, not by the one $(curl -s "$url/debug/servers" -H "Authorization: Bearer $key" | grep -o '"id":"fake-far"[^}]*' | grep -o '"delay_ms":[0-9.]*' | cut -d: -f2) ms away: 12 of 12"
kill "$far_pid" "$link_pid"
far_gone() { ! listed fake-far; }
wait_until "fake-far is dropped from the gateway's list once it is stopped" far_gone

# Draining. A model server that is told to drain gets no new requests and
# finishes the reply it is writing. Then it is idle, which is when whoever
# asked for the drain may stop it. GET /debug/servers shows each step.
two_seconds "$f1"; two_seconds "$f2"
chat > "$work/drain.txt" & client=$!
wait_until "a model server is generating" eval "busy $f1 || busy $f2"
if busy "$f1"; then drained=fake-1; drained_port=$f1; other_port=$f2; else drained=fake-2; drained_port=$f2; other_port=$f1; fi
curl -sf -X PUT "http://127.0.0.1:$drained_port/fake/drain" -d '{"draining":true}'
wait_until "the gateway shows $drained as draining with its reply still running" shows "$drained" draining 1
! listed "$drained" || fail "/debug/admission still lists the draining server among those that take requests"
fast "$other_port"
was="$(started "$drained_port")"
for i in 1 2 3; do
  whole "$(ask "during the drain $i")" 20 || fail "a request sent during the drain did not get a whole reply"
done
[ "$(started "$drained_port")" = "$was" ] || fail "the draining server was sent a new request: started $was -> $(started "$drained_port")"
pass "a draining model server gets no new requests; they are served by the other one"
wait "$client" || true
whole "$(cat "$work/drain.txt")" 100 || fail "the reply the draining server was writing did not arrive whole; it ends: $(tail -c 300 "$work/drain.txt")"
wait_until "the gateway shows $drained as draining and idle" shows "$drained" draining 0
pass "the reply it was writing arrives whole, and /debug/servers then shows it draining with nothing running"
curl -sf -X PUT "http://127.0.0.1:$drained_port/fake/drain" -d '{"draining":false}'
wait_until "the gateway shows $drained as serving again" shows "$drained" serving
listed "$drained" || fail "a server whose drain was called off is not back among those that take requests"
pass "a drain that is called off puts the server back in service"

# The circuit breaker. One model server sends heartbeats and fails every
# request. Each request is retried on the other server, so no client
# notices, and after three failed tries in a row the gateway stops sending
# requests there.
fast "$f1"; fast "$f2"
curl -sf -X PUT "http://127.0.0.1:$f1/fake/behavior" -d '{"fail_status":500}'
base="$(failed_on fake-1)"
for i in $(seq 60); do
  whole "$(ask "question $i")" 20 || fail "with one model server failing every request, a reply is not whole"
  [ "$(failed_on fake-1)" -ge $((base + 3)) ] && break
done
shows fake-1 set_aside || fail "after $(($(failed_on fake-1) - base)) failed tries /debug/servers does not show fake-1 as set aside"
for i in 1 2 3 4 5; do
  whole "$(ask "another question $i")" 20 || fail "with one model server set aside, a reply is not whole"
done
[ "$(failed_on fake-1)" = $((base + 3)) ] || fail "$(($(failed_on fake-1) - base)) tries failed on the broken server, want it left alone after 3"
pass "a model server that fails three tries in a row is set aside: no client noticed, and it is sent nothing more"
fast "$f1"
back() { whole "$(ask "is it back $RANDOM")" 20 && shows fake-1 serving; }
wait_until "the mended model server is back in service" back
pass "once it is well again, one request tries it and it is back in service"

# ---- two gateways and the front door ----

listed_at() { local snap; snap="$(snapshot "$1")"; grep -q '"id":"fake-1"' <<<"$snap" && grep -q '"id":"fake-2"' <<<"$snap"; }
wait_until "the second gateway lists both model servers" listed_at "$url2"
listed_at "$url" || fail "the first gateway does not list both model servers: $(snapshot)"
pass "both gateways list both model servers, each from the servers' own heartbeats"

start_front_door -check-every 200ms
in_use() { curl -s "$door/frontdoor/status" | grep -o '"in_use":"[^"]*"' | cut -d'"' -f4; }
wait_until "the front door answers" eval '[ "$(in_use)" = "$url" ]'
through() { # through <file> <curl options...> -- one streamed chat request through the front door
  local file="$1"; shift
  curl -sN -D "$file.headers" "$door/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}' "$@" > "$file"
}
answered_by() { tr -d '\r' < "$1.headers" | sed -n 's/^X-Gateway: //p'; }
fast "$f1"; fast "$f2"
through "$work/door-1.txt"
whole "$(cat "$work/door-1.txt")" 20 && [ "$(answered_by "$work/door-1.txt")" = "$url" ] \
  || fail "a request through the front door: answered by '$(answered_by "$work/door-1.txt")', ending $(tail -c 200 "$work/door-1.txt")"
pass "through the front door, a request is answered whole by the first gateway while it is healthy"

# Four long replies fill every slot and a fifth request waits in the first
# gateway's line. Then the first gateway is killed. The four are lost with
# it. The fifth has been sent nothing yet, so the front door gives it to
# the second gateway, and its client must not be able to tell.
slow "$f1"; slow "$f2"
lost=()
for i in 1 2 3 4; do through "$work/lost-$i.txt" --max-time 30 & lost+=($!); done
full() { local snap; snap="$(snapshot)"; [ "$(grep -o '"slots_in_use":2' <<<"$snap" | wc -l)" = 2 ]; }
wait_until "four replies fill every slot of the first gateway" full
through "$work/moved.txt" & moved=$!
waiting() { local snap; snap="$(snapshot)"; grep -q '"waiting":1' <<<"$snap"; }
wait_until "a fifth request waits in the first gateway's line" waiting
# A reply that has been given its slot and has sent no text yet would move
# to the second gateway too, so wait until all four have begun.
begun() { local i; for i in 1 2 3 4; do grep -q '"content":"tok0 "' "$work/lost-$i.txt" || return 1; done; }
wait_until "the four replies have begun to stream" begun
fast "$f1"; fast "$f2"
first_gateway="$(pgrep -f "$work/gateway -config $work/config.yaml")"
kill -9 "$first_gateway"; wait "$first_gateway" 2>/dev/null || true
wait "$moved" || true
whole "$(cat "$work/moved.txt")" 20 && [ "$(answered_by "$work/moved.txt")" = "$url2" ] \
  || fail "the request that was waiting when its gateway was killed: answered by '$(answered_by "$work/moved.txt")', ending $(tail -c 200 "$work/moved.txt")"
pass "killing the gateway in use moves a waiting request to the other one: its reply arrives whole and its client sees no error"
wait "${lost[@]}" || true
for i in 1 2 3 4; do
  grep -q '"type":"upstream_error"' "$work/lost-$i.txt" && ! grep -q '\[DONE\]' "$work/lost-$i.txt" \
    || fail "a reply that was streaming when its gateway was killed did not end with an error event: $(tail -c 200 "$work/lost-$i.txt")"
done
pass "the four replies that were streaming through the killed gateway each end with an error event, none hangs"
[ "$(in_use)" = "$url2" ] || fail "the front door says $(in_use) is in use after the first gateway was killed"
gateways=("$url2")
wait_until "nothing is held at the second gateway" idle
pass "the front door now uses the second gateway, and nothing is left held there"

"$work/gateway" -config "$work/config.yaml" 2>> "$work/gateway.log" & pids+=($!)
gateways=("$url" "$url2")
wait_until "the front door uses the first gateway again" eval '[ "$(in_use)" = "$url" ]'
wait_until "the first gateway lists both model servers again" listed_at "$url"
through "$work/door-2.txt"
whole "$(cat "$work/door-2.txt")" 20 && [ "$(answered_by "$work/door-2.txt")" = "$url" ] \
  || fail "a request after the first gateway came back: answered by '$(answered_by "$work/door-2.txt")', ending $(tail -c 200 "$work/door-2.txt")"
pass "the first gateway, started again, is used again once it has passed its health checks"

# A planned restart. The gateway in use is told to stop while a 3-second
# reply runs through it. It finishes that reply and takes nothing new, and
# the front door sends new requests to the second gateway meanwhile. No
# client sees an error.
for port in "$f1" "$f2"; do
  curl -sf -X PUT "http://127.0.0.1:$port/fake/behavior" -d '{"reply_tokens":300,"tokens_per_second":100}'
done
through "$work/planned.txt" --max-time 30 & planned=$!
streaming() { grep -q '"content":"tok0 "' "$work/planned.txt"; }
wait_until "a reply is streaming through the first gateway" streaming
first_gateway="$(pgrep -f "$work/gateway -config $work/config.yaml")"
kill -TERM "$first_gateway"
wait_until "the front door uses the second gateway" eval '[ "$(in_use)" = "$url2" ]'
fast "$f1"; fast "$f2"
through "$work/meanwhile.txt"
whole "$(cat "$work/meanwhile.txt")" 20 && [ "$(answered_by "$work/meanwhile.txt")" = "$url2" ] \
  || fail "a request sent while the first gateway was stopping: answered by '$(answered_by "$work/meanwhile.txt")', ending $(tail -c 200 "$work/meanwhile.txt")"
wait "$planned" || true
whole "$(cat "$work/planned.txt")" 300 && [ "$(answered_by "$work/planned.txt")" = "$url" ] \
  || fail "the reply that was running through the gateway told to stop is not whole: answered by '$(answered_by "$work/planned.txt")', ending $(tail -c 200 "$work/planned.txt")"
pass "telling the gateway in use to stop (SIGTERM) costs no client an error: its running reply finishes whole and new requests go to the other"
gone_now() { ! kill -0 "$first_gateway" 2>/dev/null; }
wait_until "the stopped gateway has ended by itself" gone_now
"$work/gateway" -config "$work/config.yaml" 2>> "$work/gateway.log" & pids+=($!)
wait_until "the front door uses the first gateway again" eval '[ "$(in_use)" = "$url" ]'
wait_until "the first gateway lists both model servers again" listed_at "$url"

# Scaling to zero: every model server is stopped. A request that arrives
# now waits in line, and the first server to start serves it.
if [ "$victim" = "$fake1" ]; then last=$fake2; else last=$fake1; fi
kill -9 "$last" "$fake_pid"; wait "$last" "$fake_pid" 2>/dev/null || true
none_listed() { ! listed fake-1 && ! listed fake-2; }
wait_until "no model server is on the gateway's list" none_listed
chat > "$work/first.txt" & client=$!
in_line() { local snap; snap="$(snapshot)"; grep -q '"waiting":1' <<<"$snap"; }
wait_until "the request is counted as waiting" in_line
sleep 1 # long enough to tell waiting from a slow refusal
[ ! -s "$work/first.txt" ] || fail "with no model server listed the request was answered at once: $(tail -c 300 "$work/first.txt")"
start_fake 1 "$f1"
wait "$client" || true
out="$(cat "$work/first.txt")"
grep -q '"content":"tok19 "' <<<"$out" && [ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] \
  || fail "a request that waited for the first model server did not get a whole reply; it ends: $(tail -c 300 <<<"$out")"
wait_until "the slot is free after the reply" idle
pass "with every model server stopped, a request waits in line and is served whole by the first one to start"

# Autoscaling: the autoscaler runs the model servers itself. With nobody
# asking, none runs. A request starts one. When the agent has gone quiet the
# server is drained, then stopped, and no process is left behind.
kill "$fake_pid"; wait "$fake_pid" 2>/dev/null || true
wait_until "no model server is on the gateway's list" none_listed
# start_autoscaler <tokens of memory it gives each server it starts>
start_autoscaler() {
  "$work/autoscaler" -addr "127.0.0.1:$as" -gateways "$url" -key "$key" -server-key dev-server-key \
    -fakeserver "$work/fakeserver" -dir "$work/pool" -first-port "$f1" -max 2 -slots 2 -cache-tokens "$1" \
    -interval 200ms -quiet 1s -active-for 1s -empty-for 500ms -startup 1s -start-timeout 30s -server-startup-delay 1s \
    -server-args "-reply-tokens 20 -tokens-per-second 100 -prompt-tokens-per-second 5000 -heartbeat 200ms" 2>> "$work/autoscaler.log" &
  as_pid=$!
  pids+=("$as_pid")
}
start_autoscaler 200000
view() { curl -s "http://127.0.0.1:$as/debug/autoscaler"; }
looking() { local v; v="$(view)"; grep -q '"acting":true' <<<"$v"; }
servers_on() { pgrep -fc "^$work/fakeserver " || true; }
wait_until "the autoscaler is looking" looking
sleep 1 # several looks with nobody asking
[ "$(servers_on)" = 0 ] || fail "the autoscaler started a model server with nobody asking: $(view)"
whole "$(ask "wake the servers $RANDOM")" 20 || fail "a request that arrived with every server off was not answered whole; the autoscaler says: $(view)"
[ "$(servers_on)" = 1 ] || fail "$(servers_on) model servers run for one small request, want 1: $(view)"
pass "with the autoscaler running and no server on, a request starts one server and is answered whole"
# The autoscaler is stopped and started again with a server setting changed,
# as an operator does to change it. The server it started before runs on
# with the old setting, and is still its server to count and to stop.
kill "$as_pid"; wait "$as_pid" 2>/dev/null || true
[ "$(servers_on)" = 1 ] || fail "stopping the autoscaler left $(servers_on) model servers running, want the 1 it started left on"
start_autoscaler 100000
wait_until "the autoscaler that was started again is looking" looking
found() { local v; v="$(view)"; grep -Eq '"id":"fake-1","state":"(ready|draining)"' <<<"$v"; }
found || fail "an autoscaler started again with a server setting changed does not count the server that still runs: $(view)"
pass "an autoscaler started again with a server setting changed still counts the server it started before"
# The step is logged once it is done, so the log is waited for as well.
all_off() { local v; v="$(view)"; [ "$(servers_on)" = 0 ] && grep -q '"want":0' <<<"$v" && grep -q '"step":"stop"' "$work/autoscaler.log"; }
wait_until "the autoscaler has stopped every server" all_off
grep -q '"step":"drain"' "$work/autoscaler.log" \
  || fail "the server was stopped without being drained first; the autoscaler's log ends: $(tail -n 15 "$work/autoscaler.log")"
! grep -q 'address already in use' "$work/autoscaler.log" \
  || fail "a second model server was started on the port of one that runs; the autoscaler's log has: $(grep -m 3 'address already in use' "$work/autoscaler.log")"
pass "once the agent has gone quiet the autoscaler drains the server, stops it, and leaves no server process behind"

# Two clouds. The autoscaler has two servers it can start in "aws" and two
# in "azure", which costs nearly twice as much. The azure servers and the
# gateway reach each other only through a link that holds everything for
# 20 ms each way and can be cut, as the private network between two clouds
# would. A file named aws.full in the autoscaler's directory stands for a
# cloud with no GPU machine to give.
kill "$as_pid"; wait "$as_pid" 2>/dev/null || true
a1=$((f1 + 10)) # the first azure server's own port; the gateway reaches it on the port 100 above
"$work/link" -delay 20ms -control "127.0.0.1:$((gw + 21))" -forward "127.0.0.1:$((gw + 20))=127.0.0.1:$gw" \
  -forward "127.0.0.1:$((a1 + 100))=127.0.0.1:$a1" -forward "127.0.0.1:$((a1 + 101))=127.0.0.1:$((a1 + 1))" \
  -forward "127.0.0.1:$((a1 + 109))=127.0.0.1:$((a1 + 9))" 2> "$work/link.log" & pids+=($!)
link() { curl -s -o /dev/null -X PUT "127.0.0.1:$((gw + 21))/link" -d "{\"cut\": $1}"; } # link true: cut it
mkdir -p "$work/clouds"
start_clouds() { # start_clouds <the most servers it may run> [the quiet period, 1s if not given]
  "$work/autoscaler" -addr "127.0.0.1:$as" -gateways "$url" -key "$key" -server-key dev-server-key \
    -fakeserver "$work/fakeserver" -dir "$work/clouds" -max "$1" -slots 2 -cache-tokens 200000 -spending-cap 5 \
    -cloud "name=aws,price=3.36,servers=2,first-port=$f1" \
    -cloud "name=azure,price=6.38,servers=2,first-port=$a1,port-shift=100,register=http://127.0.0.1:$((gw + 20))" \
    -interval 200ms -quiet "${2:-1s}" -active-for 1m -empty-for 500ms -startup 1s -start-timeout 30s -server-startup-delay 1s \
    -lost-after 3s -retry-cloud 2s \
    -server-args "-reply-tokens 20 -tokens-per-second 100 -prompt-tokens-per-second 5000 -heartbeat 200ms -stop-after-silence 20s" 2>> "$work/clouds.log" &
  as_pid=$!
  pids+=("$as_pid")
}
wait_long() { # wait_until, for up to 45 s: a start, a drain, a quiet period or a cut link takes many seconds
  local what="$1"; shift
  for _ in $(seq 450); do "$@" && return 0; sleep 0.1; done
  fail "timed out waiting until $what; the autoscaler says: $(view)"
}
# in_state <id> <cloud> <state>: the autoscaler's page shows that server so
in_state() { local v; v="$(view)"; grep -q "\"id\":\"$1\",\"cloud\":\"$2\",\"state\":\"$3\"" <<<"$v"; }
spent() { view | grep -o '"spent_dollars":[0-9.e+-]*' | cut -d: -f2; }

# This autoscaler may run three servers and its quiet period is 15 s, many
# times longer than a start takes here. The move back below must not use
# that room: one server is enough for the one agent throughout.
touch "$work/clouds/aws.full"
start_clouds 3 15s
wait_until "the autoscaler with two clouds is looking" looking
whole "$(ask "start in the other cloud $RANDOM")" 20 || fail "with aws out of machines a request was not answered whole; the autoscaler says: $(view)"
in_state azure-1 azure ready || fail "with aws out of machines the server that answered is not azure-1: $(view)"
grep -q '"closed_clouds":\[{"cloud":"aws"' <<<"$(view)" || fail "the autoscaler's page does not show aws as left alone after it refused: $(view)"
grep -q '"step":"start","server":"aws-1","error":"[^"]*no machine to give' "$work/clouds.log" \
  || fail "the autoscaler's log has no refused start in aws: $(tail -n 5 "$work/clouds.log")"
far="$(curl -s "$url/debug/servers" -H "Authorization: Bearer $key" | grep -o '"id":"azure-1"[^}]*')"
grep -q '"cloud":"azure","delay_ms":[4-9][0-9][.,]' <<<"$far" || fail "the gateway does not show azure-1 in azure, 40 ms or more away: $far"
pass "with aws out of machines the autoscaler starts the server in azure, the request is answered whole, and aws is shown as left alone"

# aws has machines again. A server is started there, and only once it is
# ready is the one in azure drained and stopped. The autoscaler has only
# just started, so it waits until it has watched a whole quiet period: only
# then will it take the azure server away as soon as the aws one is ready.
# One that did not wait kept both, and started a second server in aws.
rm "$work/clouds/aws.full"
moved() {
  ! grep -q '"step":"start","server":"aws-2"' "$work/clouds.log" \
    || fail "a second server was started in aws while one was enough: $(grep '"step"' "$work/clouds.log" | tail -n 8)"
  in_state aws-1 aws ready && in_state azure-1 azure stopped && [ "$(servers_on)" = 1 ]
}
wait_long "the server has moved back to aws" moved
for step in '"step":"start","server":"aws-1"}' '"step":"drain","server":"azure-1"' '"step":"stop","server":"azure-1"'; do
  grep -q "$step" "$work/clouds.log" || fail "the autoscaler's log has no $step: $(grep '"step"' "$work/clouds.log" | tail -n 8)"
done
whole "$(ask "after the move $RANDOM")" 20 || fail "a request after the move back to aws was not answered whole: $(view)"
pass "once aws has machines again the autoscaler starts one server there and no second, then drains and stops the one in azure, and requests are still answered whole"

# The autoscaler is stopped and started again. What was spent so far is in a
# file, so the spending cap does not start from nothing. This time it may
# run one server only, for the check after this one.
before="$(spent)"
awk "BEGIN { exit !($before > 0) }" || fail "the autoscaler's page shows \$$before spent after two servers ran, want more than 0"
kill "$as_pid"; wait "$as_pid" 2>/dev/null || true
start_clouds 1
wait_until "the autoscaler that was started again is looking" looking
after="$(spent)"
awk "BEGIN { exit !($after >= $before) }" || fail "after a restart the autoscaler's page shows \$$after spent, less than the \$$before spent before it"
pass "an autoscaler started again still counts what was spent before: $(printf '$%.4f then, $%.4f now' "$before" "$after")"

# The autoscaler's own /metrics page, which a dashboard draws the cost
# from, agrees with the bill: both clouds have cost something, and the two
# add up to the total the spending cap is held against.
as_metric() { sed -n "s/^gateway_autoscaler_$1 //p" <<<"$page"; }
page="$(curl -s "http://127.0.0.1:$as/metrics")"
total="$(as_metric spent_dollars_total)"; aws="$(as_metric 'cloud_spent_dollars_total{cloud="aws"}')"; azure="$(as_metric 'cloud_spent_dollars_total{cloud="azure"}')"
awk "BEGIN { exit !(${aws:-0} > 0 && ${azure:-0} > 0 && ${total:-0} >= $after && ${total:-0} - ${aws:-0} - ${azure:-0} < 0.0001 && ${aws:-0} + ${azure:-0} - ${total:-0} < 0.0001) }" \
  || fail "the autoscaler's /metrics shows \$${total:-nothing} spent, \$${aws:-nothing} in aws and \$${azure:-nothing} in azure; want both above 0, adding up to the total, which is at least the \$$after on its page"
for line in 'spending_cap_dollars 5' 'cloud_price_dollars_per_hour{cloud="azure"} 6.38' 'server_state{cloud="aws",server="aws-1",state="ready"} 1' \
    'server_state{cloud="azure",server="azure-1",state="stopped"} 1' 'acting 1' 'look_ok 1'; do
  grep -qxF "gateway_autoscaler_$line" <<<"$page" || fail "the autoscaler's /metrics has no line \"gateway_autoscaler_$line\": $(grep ^gateway_autoscaler <<<"$page")"
done
pass "the autoscaler's /metrics shows each server's state and the bill by cloud: $(printf '$%.4f in aws and $%.4f in azure' "$aws" "$azure")"

# The link breaks while the only server is in azure. To get there, aws is out
# of machines again and its server dies.
touch "$work/clouds/aws.full"
pkill -f "^$work/fakeserver .* -id aws-1 " || fail "no aws-1 process to stop"
azure_serving() { in_state azure-1 azure ready && shows azure-1 serving; }
wait_long "the server is in azure again" azure_serving
# Nothing is closed by the cut and nothing arrives. The request below is
# sent while the gateway still lists the azure server, so it goes into the
# cut link. The gateway gives up on that try once the azure server's
# heartbeats have stopped. The autoscaler may run one server, so it cannot
# start another beside the one that is cut off: it has to see that no
# gateway hears that one, stop it, and start one in aws, which has machines
# again. That server answers the request.
link true
ask "into the cut link $RANDOM" > "$work/cut.txt" & client=$!
rm "$work/clouds/aws.full"
began="$(date +%s)"
wait "$client" || true
took=$(($(date +%s) - began))
whole "$(cat "$work/cut.txt")" 20 || fail "a request sent to a server behind a cut link was not answered whole; it ends: $(tail -c 300 "$work/cut.txt")"
[ "$took" -lt 30 ] || fail "the request sent into the cut link took $took s, want it moved within a few times drop_after"
grep -q '"server":"azure-1".*its heartbeats stopped and it sent nothing' "$work/gateway.log" \
  || fail "the gateway's log does not say it gave up on azure-1 because its heartbeats stopped: $(grep 'model server failed' "$work/gateway.log" | tail -n 3)"
replaced() { in_state aws-1 aws ready && in_state azure-1 azure stopped && [ "$(servers_on)" = 1 ]; }
wait_long "the cut-off server is stopped and one runs in aws" replaced
grep -q '"step":"stop a server no gateway hears","server":"azure-1"' "$work/clouds.log" \
  || fail "the autoscaler's log does not show it stopping the server no gateway hears: $(grep '"step"' "$work/clouds.log" | tail -n 8)"
pass "with the link cut, the request sent to azure is answered whole from aws after $took s, and the autoscaler stops the cut-off server"

# A server that is cut off while nobody is left to stop it turns itself off.
# This one is started by hand, behind the link, and the link is cut again.
link false
"$work/fakeserver" -addr "127.0.0.1:$((a1 + 9))" -id azure-9 -cloud azure -reply-tokens 20 -cache-tokens 200000 -slots 2 -heartbeat 200ms \
  -server-key dev-server-key -url "http://127.0.0.1:$((a1 + 109))" -register "http://127.0.0.1:$((gw + 20))" \
  -stop-after-silence 3s 2>> "$work/azure-9.log" & alone=$!; pids+=("$alone")
alone_listed() { listed azure-9; }
wait_until "the gateway lists the server started by hand" alone_listed
sleep 4 # longer than its limit on silence: heartbeats that are taken keep it up
kill -0 "$alone" 2>/dev/null || fail "a server whose heartbeats are taken turned itself off: $(tail -n 3 "$work/azure-9.log")"
link true
off() { ! kill -0 "$alone" 2>/dev/null; }
wait_long "the cut-off server has turned itself off" off
grep -q 'no gateway has taken a heartbeat; turning off' "$work/azure-9.log" || fail "the server stopped without saying why: $(tail -n 3 "$work/azure-9.log")"
pass "a model server that no gateway hears for 3 s turns itself off, and one that is heard stays up"
kill "$as_pid"; wait "$as_pid" 2>/dev/null || true
pkill -f "^$work/fakeserver " 2>/dev/null || true

# The autoscaler has done its part and is stopped. The checks below start
# and stop model servers by hand again, so nothing may start any meanwhile,
# and the servers of the two clouds must be off the gateway's list first, or
# a request could be sent to one that is no longer there.
no_clouds() { ! curl -s -H "Authorization: Bearer $key" "$url/debug/servers" | grep -Eq '"id":"(aws|azure)-'; }
wait_until "the servers of the two clouds are off the gateway's list" no_clouds
start_fake 1 "$f1"
wait_until "the first model server is on the list again" listed fake-1

# Told to stop. A program that is asked to stop (SIGTERM, which is what
# Ctrl-C, a process manager and Kubernetes all send) finishes what it has
# before it leaves. First a model server: it drains itself, so the reply it
# is writing arrives from that same server and nobody has to carry it on.
start_fake 2 "$f2"; stopped_pid=$fake_pid
wait_until "both model servers are on the list" eval "listed fake-1 && listed fake-2"
two_seconds "$f1"; two_seconds "$f2"
resumes() { curl -s "$url/metrics" | awk '/^gateway_reply_resumes_total/ { n += $NF } END { print n + 0 }'; }
carried="$(resumes)"
# Sent until one lands on the server that will be stopped.
for i in 1 2 3 4; do
  ask "before the stop $i" > "$work/stop-$i.txt" & stop_clients+=($!)
  busy "$f2" && break; sleep 0.2; busy "$f2" && break
done
busy "$f2" || fail "no request reached the model server that is to be stopped"
kill -TERM "$stopped_pid"
wait_until "the gateway shows the stopping model server as draining" shows fake-2 draining
wait "${stop_clients[@]}" || true
for file in "$work"/stop-*.txt; do
  whole "$(cat "$file")" 100 || fail "a reply that was running when its model server was told to stop is not whole; it ends: $(tail -c 300 "$file")"
done
[ "$(resumes)" = "$carried" ] || fail "a reply was carried on by another server ($carried -> $(resumes)); the stopping server should have finished its own"
wait "$stopped_pid" || fail "the model server that was told to stop did not exit cleanly"
pass "a model server told to stop says it is draining, finishes the reply it is writing, and then exits"

wait_until "no slot is held at the end" idle
! curl -s "$url/metrics" | grep -q '^gateway_requests_total{outcome="server_failed"' \
  || fail "/metrics counts a failed request, and no client saw one"
pass "through all of it no request failed, and no slot is held"

# Then the gateway itself, with no front door before it this time, two
# replies running on the one model server left and a third request waiting
# in line. It must finish all three: it
# keeps taking heartbeats, or it would drop the server its line is waiting
# for, and it answers its health check with 503 so that nothing new is sent.
# Replies of three seconds: longer than the two seconds after which a
# server that is not heard from is dropped.
#
# A client that checks no health keeps sending to it all the same. For the
# two seconds of the handover such a request is still taken, and after that
# it is refused and told to come back, so that the gateway is sure to empty.
curl -sf -X PUT "http://127.0.0.1:$f1/fake/behavior" -d '{"reply_tokens":150,"tokens_per_second":50,"prompt_tokens_per_second":5000}'
for i in 1 2 3; do ask "before the gateway stops $i" > "$work/last-$i.txt" & last_clients+=($!); done
in_line() { local snap; snap="$(snapshot)"; grep -q '"waiting":1' <<<"$snap"; }
wait_until "two replies run and a third request waits in line" in_line
first_gateway="$(pgrep -f "$work/gateway -config $work/config.yaml")"
kill -TERM "$first_gateway"
ask "in the moment the gateway is told to stop" > "$work/last-4.txt" & last_clients+=($!)
closed() { [ "$(curl -s -o /dev/null -w '%{http_code}' "$url/healthz")" = 503 ]; }
wait_until "the stopping gateway answers its health check with 503" closed
sleep 2.2 # the handover is over
# Two seconds at most: a request that is let in would take six.
late="$(curl -s --max-time 2 -o /dev/null -D - "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
  -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"after the handover"}]}' || true)"
grep -q '^HTTP/1.1 503' <<<"$late" && grep -qi '^retry-after: ' <<<"$late" \
  || fail "a chat request sent to a stopping gateway after its handover was not refused with 503 and a time to come back; it was answered: $(head -n 5 <<<"$late")"
wait "${last_clients[@]}" || true
for file in "$work"/last-*.txt; do
  whole "$(cat "$file")" 150 || fail "a request the gateway had when it was told to stop did not get a whole reply; it ends: $(tail -c 300 "$file")"
done
wait "$first_gateway" || fail "the gateway that was told to stop did not exit cleanly"
pass "a gateway told to stop finishes its running replies and its waiting line, refuses new requests after the handover, then exits"

# Whoever pressed Ctrl-C and does not want to wait presses it again: a
# second signal ends a stopping gateway at once, whatever it still has.
"$work/gateway" -config "$work/config.yaml" 2>> "$work/gateway.log" & again=$!
wait_until "the gateway that was started again lists the model server" listed fake-1
ask "before the second signal" > "$work/cut.txt" & cut=$!
running() { local snap; snap="$(snapshot)"; grep -q '"slots_in_use":1' <<<"$snap"; }
wait_until "a reply runs through the gateway that was started again" running
kill -TERM "$again"
wait_until "the stopping gateway answers its health check with 503" closed
kill -TERM "$again"; sleep 0.5
! kill -0 "$again" 2>/dev/null || fail "half a second after a second signal the gateway still runs; its three-second reply should not hold it"
wait "$again" 2>/dev/null || true; wait "$cut" || true
pass "a second signal stops a stopping gateway at once"

echo "verify: all checks passed"
