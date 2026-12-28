#!/usr/bin/env bash
# Runs the real gateway and two real fake model servers on this machine.
# In "run" and "verify" the model servers register themselves with the
# gateway. In "load" they are listed in the gateway's config file, so both
# ways onto the list are run for real.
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
#   MOVE_MARGIN   routing.move_margin in the gateway's config
#   LOAD_BROKEN=1 the first model server answers 500 to every request for
#       the whole run, to see what a broken server costs
#   SET_ASIDE_AFTER   upstream.set_aside_after in the gateway's config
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
if [ "$mode" = verify ] && [ -n "${REDIS_URL:-}" ]; then
  # Given a Redis, verify runs every check through the Redis-backed waiting
  # line. The short lease keeps "wait for a crashed gateway's slots" quick.
  printf 'redis:\n  url: "%s"\n  lease_ttl_seconds: 2\n' "$REDIS_URL" >> "$work/config.yaml"
fi

# Each model server tells the gateway its own address and size: 2 requests
# at once and 200,000 tokens of memory. It reads prompt at the speed the
# gateway's routing rule is told to expect.
fake=(-reply-tokens 20 -tokens-per-second 100 -prompt-tokens-per-second 5000 -cache-tokens 200000 -slots 2 -register "$url" -server-key dev-server-key)
if [ "$mode" = verify ]; then
  # Quick heartbeats and a short limit, so that waiting for a killed server
  # to be dropped does not slow the checks down.
  sed -i -e "s/drop_after: 3s/drop_after: 2s/" -e "s/set_aside_for: 5s/set_aside_for: 2s/" "$work/config.yaml"
  # Let a request wait for a server when none is listed, for the last check.
  sed -i "s/# wait_for_server_seconds: 240/wait_for_server_seconds: 30/" "$work/config.yaml"
  grep -q "^  wait_for_server_seconds: 30" "$work/config.yaml" || { echo "config.example.yaml has no wait_for_server_seconds line to switch on" >&2; exit 1; }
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
  echo "servers:" >> "$work/config.yaml"
  for i in $(seq "${LOAD_SERVERS:-2}"); do
    ports[i-1]=$((f1 + i - 1))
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
  "$work/fakeserver" -addr "127.0.0.1:$2" -id "fake-$1" -url "http://127.0.0.1:$2" "${fake[@]}" 2>> "$work/fake-$1.log" &
  fake_pid=$!; pids+=("$fake_pid")
}
start_fake 1 "$f1"; fake1=$fake_pid
start_fake 2 "$f2"; fake2=$fake_pid
for i in $(seq 3 "${#ports[@]}"); do start_fake "$i" "${ports[i-1]}"; done
"$work/gateway" -config "$work/config.yaml" 2> "$work/gateway.log" & pids+=($!)

key="dev-laptop-key"
snapshot() { curl -s "$url/debug/admission" -H "Authorization: Bearer $key"; }
listed() { local snap; snap="$(snapshot)"; grep -q "\"id\":\"$1\"" <<<"$snap"; }
for _ in $(seq 100); do
  up=yes
  for port in "${ports[@]}"; do curl -sf "http://127.0.0.1:$port/health" || up=no; done
  [ "$up" = yes ] && curl -sf "$url/healthz" >/dev/null && listed fake-1 && listed fake-2 && break
  sleep 0.1
done

if [ "$mode" = run ]; then
  cat <<EOF
Gateway on $url, fake model servers on ports $f1 and $f2. Try:

  curl -N $url/v1/chat/completions \\
    -H "Authorization: Bearer $key" \\
    -d '{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}'

  curl -s $url/debug/admission -H "Authorization: Bearer $key"
  curl -s $url/metrics | grep ^gateway_

The model servers registered themselves. Stop one (its process is
"fakeserver -addr 127.0.0.1:$f1") and it leaves the list above within 3 s.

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
idle() { local snap; snap="$(snapshot)"; ! grep -q '"slots_in_use":[1-9]' <<<"$snap"; }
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
  ${K6:-go run go.k6.io/k6@v1.8.3} run --quiet --no-usage-report -e "GATEWAY_URL=$url" -e "AGENTS=${LOAD_AGENTS:-20}" test/load/chat.js \
    || fail "the k6 load test did not pass"
  pass "k6: no request failed and every reply arrived whole"

  wait_until "no slot or token is held after the load" idle
  pass "no slot or token is held after the load"

  metrics="$(curl -s "$url/metrics")"
  sum() { awk -v name="$1" '$1 ~ "^" name "(\\{|$)" { total += $NF } END { print total + 0 }' <<<"$metrics"; }
  finished="$(sum gateway_requests_total)"
  completed="$(awk '/^gateway_requests_total\{outcome="completed"/ { total += $NF } END { print total + 0 }' <<<"$metrics")"
  [ "$finished" -gt 0 ] && [ "$finished" = "$completed" ] \
    || fail "the gateway finished $finished requests and only $completed completed: $(grep ^gateway_requests_total <<<"$metrics")"
  pass "the gateway counts all $finished requests as completed"

  started=0; whole=0
  for port in "${ports[@]}"; do
    st="$(stats "$port")"
    grep -q '"in_flight":0' <<<"$st" && grep -q '"tokens_held":0' <<<"$st" \
      || fail "the model server on port $port is still working on something: $st"
    grep -q '"waited":0' <<<"$st" && grep -q '"preemptions":0' <<<"$st" \
      || fail "the model server on port $port ran out of memory: requests waited inside it or were preempted, which admission by tokens should prevent: $st"
    started=$((started + $(grep -o '"started":[0-9]*' <<<"$st" | cut -d: -f2)))
    whole=$((whole + $(grep -o '"completed":[0-9]*' <<<"$st" | cut -d: -f2)))
  done
  [ "$started" = "$finished" ] && [ "$whole" = "$finished" ] \
    || fail "the gateway finished $finished requests, and the model servers started $started and completed $whole"
  pass "the model servers started and completed the same $finished requests, and are idle"
  pass "no model server ran out of memory (no request waited inside one, none preempted)"

  # Not checks: the numbers the routing rule is there to move. The share of
  # prompt tokens the model servers already held, and how long the first
  # token of a reply took on average.
  cached="$(sum gateway_cached_prompt_tokens_total)"; prompt="$(sum gateway_prompt_tokens_total)"
  echo "note cached prompt tokens: $cached of $prompt ($((100 * ${cached%.*} / ${prompt%.*}))%)"
  for source in swarm laptop; do
    awk -v s="$source" '$1 == "gateway_time_to_first_token_seconds_sum{source=\"" s "\"}" { sum = $NF }
      $1 == "gateway_time_to_first_token_seconds_count{source=\"" s "\"}" { n = $NF }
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
  # A second gateway on the same Redis takes a request and is then killed.
  # The first gateway must count that slot as held, and must see it come
  # free by itself when the dead gateway's lease runs out.
  gw2=$((gw + 1))
  sed "s/^listen: .*/listen: \":$gw2\"/" "$work/config.yaml" > "$work/config-2.yaml"
  # Model servers send their heartbeats to the first gateway only, so the
  # second one is given the list in its config file. How two gateways share
  # one list is an open question (docs/open-questions.md, question 10).
  printf 'servers:\n  - {id: fake-1, url: "http://127.0.0.1:%s", slots: 2, cache_tokens: 200000}\n  - {id: fake-2, url: "http://127.0.0.1:%s", slots: 2, cache_tokens: 200000}\n' "$f1" "$f2" >> "$work/config-2.yaml"
  "$work/gateway" -config "$work/config-2.yaml" 2> "$work/gateway-2.log" & second=$!; pids+=($second)
  wait_until "the second gateway is up" curl -sf -o /dev/null "http://127.0.0.1:$gw2/healthz"
  (url="http://127.0.0.1:$gw2"; chat >/dev/null) &
  held() { local snap; snap="$(snapshot)"; grep -q '"slots_in_use":1' <<<"$snap"; }
  wait_until "the first gateway counts the slot the second one holds" held
  pass "with Redis, a slot held by a second gateway counts at the first one"
  kill -9 "$second"; wait "$second" 2>/dev/null || true
  held || fail "the slot of a gateway killed a moment ago is free already; its lease should still hold it"
  wait_until "the killed gateway's slot is free once its lease runs out" idle
  pass "with Redis, a gateway killed with kill -9 frees its slot when its 2 s lease runs out"
  generating() { local all; all="$(stats "$f1")$(stats "$f2")"; grep -q '"in_flight":[1-9]' <<<"$all"; }
  wait_until "the model servers have stopped working for the killed gateway" eval "! generating"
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
"$work/autoscaler" -addr "127.0.0.1:$as" -gateways "$url" -key "$key" -server-key dev-server-key \
  -fakeserver "$work/fakeserver" -dir "$work/pool" -first-port "$f1" -max 2 -slots 2 -cache-tokens 200000 \
  -interval 200ms -quiet 1s -active-for 1s -empty-for 500ms -startup 1s -start-timeout 30s -server-startup-delay 1s \
  -server-args "-reply-tokens 20 -tokens-per-second 100 -prompt-tokens-per-second 5000 -heartbeat 200ms" 2>> "$work/autoscaler.log" &
pids+=($!)
view() { curl -s "http://127.0.0.1:$as/debug/autoscaler"; }
looking() { local v; v="$(view)"; grep -q '"acting":true' <<<"$v"; }
servers_on() { pgrep -fc "^$work/fakeserver " || true; }
wait_until "the autoscaler is looking" looking
sleep 1 # several looks with nobody asking
[ "$(servers_on)" = 0 ] || fail "the autoscaler started a model server with nobody asking: $(view)"
whole "$(ask "wake the servers $RANDOM")" 20 || fail "a request that arrived with every server off was not answered whole; the autoscaler says: $(view)"
[ "$(servers_on)" = 1 ] || fail "$(servers_on) model servers run for one small request, want 1: $(view)"
pass "with the autoscaler running and no server on, a request starts one server and is answered whole"
# The step is logged once it is done, so the log is waited for as well.
all_off() { local v; v="$(view)"; [ "$(servers_on)" = 0 ] && grep -q '"want":0' <<<"$v" && grep -q '"step":"stop"' "$work/autoscaler.log"; }
wait_until "the autoscaler has stopped every server" all_off
grep -q '"step":"drain"' "$work/autoscaler.log" \
  || fail "the server was stopped without being drained first; the autoscaler's log ends: $(tail -n 15 "$work/autoscaler.log")"
pass "once the agent has gone quiet the autoscaler drains the server, stops it, and leaves no server process behind"

wait_until "no slot is held at the end" idle
! curl -s "$url/metrics" | grep -q '^gateway_requests_total{outcome="server_failed"' \
  || fail "/metrics counts a failed request, and no client saw one"
pass "through all of it no request failed, and no slot is held"

echo "verify: all checks passed"
