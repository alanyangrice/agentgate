#!/usr/bin/env bash
# Runs the real gateway and two real fake model servers on this machine.
#
#   scripts/local.sh run      start them and leave them running until Ctrl-C
#   scripts/local.sh verify   start them, check the request path from outside
#                             with curl, and stop them
#
# "verify" is the proof that the programs work as built, not only that
# their tests pass. Run it before saying a change to the request path works.
set -euo pipefail
cd "$(dirname "$0")/.."

mode="${1:-}"
case "$mode" in
  run)    gw=8080;  f1=9001;  f2=9002 ;;
  verify) gw=18080; f1=19001; f2=19002 ;;
  *) echo "usage: $0 run|verify" >&2; exit 2 ;;
esac

work="$(mktemp -d)"
pids=()
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

go build -o "$work/" ./cmd/...
sed -e "s/:8080/:$gw/" -e "s/:9001/:$f1/" -e "s/:9002/:$f2/" config.example.yaml > "$work/config.yaml"

"$work/fakeserver" -addr "127.0.0.1:$f1" -reply-tokens 20 -tokens-per-second 100 2> "$work/fake-1.log" & pids+=($!); fake1=$!
"$work/fakeserver" -addr "127.0.0.1:$f2" -reply-tokens 20 -tokens-per-second 100 2> "$work/fake-2.log" & pids+=($!); fake2=$!
"$work/gateway" -config "$work/config.yaml" 2> "$work/gateway.log" & pids+=($!)

url="http://127.0.0.1:$gw"
key="dev-laptop-key"
for _ in $(seq 100); do
  curl -sf "$url/healthz" >/dev/null && curl -sf "http://127.0.0.1:$f1/health" && curl -sf "http://127.0.0.1:$f2/health" && break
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

Ctrl-C stops everything.
EOF
  tail -f "$work/gateway.log"
  exit 0
fi

# ---- verify ----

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
snapshot() { curl -s "$url/debug/admission" -H "Authorization: Bearer $key"; }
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

[ "$(curl -s "$url/healthz")" = ok ] || fail "the gateway is not healthy"
pass "gateway is up"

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

chat > "$work/cut.txt" & client=$!
busy() { local st; st="$(stats "$1")"; grep -q '"in_flight":1' <<<"$st"; }
wait_until "a model server is generating" eval "busy $f1 || busy $f2"
if busy "$f1"; then victim=$fake1; else victim=$fake2; fi
kill -9 "$victim"; wait "$victim" 2>/dev/null || true
wait "$client" || true # returning at all shows the request did not hang
grep -q '"type":"upstream_error"' "$work/cut.txt" || fail "no error event after the model server was killed: $(tail -c 300 "$work/cut.txt")"
! grep -q '\[DONE\]' "$work/cut.txt" || fail "a cut-off reply ended with [DONE]"
wait_until "the slot is free after the model server died" idle
pass "killing a model server mid-reply ends the stream with an error event, no hang, slot freed"

metrics="$(curl -s "$url/metrics")"
for outcome in completed canceled server_failed; do
  grep -q "^gateway_requests_total{outcome=\"$outcome\",source=\"laptop\"} 1$" <<<"$metrics" \
    || fail "/metrics does not count one $outcome request: $(grep ^gateway_requests_total <<<"$metrics")"
done
pass "/metrics counts one completed, one canceled and one server_failed request"

echo "verify: all checks passed"
