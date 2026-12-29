#!/usr/bin/env bash
# Prometheus and Grafana for the dashboards (docs/monitoring.md).
#
#   scripts/monitoring.sh up      start Prometheus and Grafana beside programs
#                                 that are already running ("make run")
#   scripts/monitoring.sh down    stop them. What Prometheus collected is kept
#   scripts/monitoring.sh test    check the config and hold each alert to its
#                                 limit, without starting anything
#   scripts/monitoring.sh demo    start the real programs with the autoscaler
#                                 in charge of fake servers in two clouds,
#                                 send them load, and leave everything running
#                                 until Ctrl-C, so that every panel moves
#   scripts/monitoring.sh verify  the same on other ports for three minutes,
#                                 then check from outside that every panel
#                                 draws something and the alerts it can stage go off
#
# Everything here is a fake server and costs nothing. The dollars on the
# dashboards are what real servers would have cost at the prices given to
# the autoscaler below.
#
# It needs Docker. "demo" and "verify" also need what "make load" needs.
set -euo pipefail
cd "$(dirname "$0")/.."

mode="${1:-}"
case "$mode" in
  up | down | test | demo) gw=8080; f1=9001; as=8090; prom=9090; graf=3000; project=gateway-monitoring ;;
  # "verify" has ports and containers of its own, so that it can run
  # while "make run" and the dashboards beside it are up. The ports are
  # all under 32768: from there up Linux hands ports out to outgoing
  # connections, and a port one of those holds cannot be listened on.
  verify) gw=27080; f1=27101; as=27090; prom=27990; graf=27300; project=gateway-monitoring-verify ;;
  *) echo "usage: $0 up|down|test|demo|verify" >&2; exit 2 ;;
esac

dir=deploy/monitoring
image="$(sed -n 's/^ *image: *\(prom\/prometheus:.*\)$/\1/p' "$dir/compose.yaml")"
files=(-f "$dir/compose.yaml")
# On Linux the containers share the machine's network (compose.linux.yaml
# says why).
[ "$(uname -s)" = Linux ] && files+=(-f "$dir/compose.linux.yaml")
compose() { PROMETHEUS_PORT="$prom" GRAFANA_PORT="$graf" docker compose -p "$project" "${files[@]}" "$@"; }

promtool() { # promtool <folder to work in> <arguments...>
  local where="$1"; shift
  docker run --rm -v "$PWD/$dir:/monitoring:ro" -w "/monitoring/$where" --entrypoint promtool "$image" "$@"
}
check_rules() {
  promtool . check config prometheus.yml
  # The job for real GPUs is not read by the Prometheus started here, so
  # it is checked by itself: a copy of the config that names it.
  promtool . check config --syntax-only real-gpu/dcgm.yml
  promtool rules test rules alerts_test.yml alerts_fine_test.yml
}

if [ "$mode" = test ]; then check_rules; exit; fi
if [ "$mode" = down ]; then compose down; exit; fi
if [ "$mode" = up ]; then
  compose up -d
  cat <<EOF
Grafana:    http://localhost:$graf   (the dashboards; no sign-in)
Prometheus: http://localhost:$prom   (its /targets page shows what it reads, /alerts the alerts)

They read the programs "make run" starts. For panels that all move,
with an autoscaler and load, stop "make run" and use "make dashboards-demo".
"make dashboards-down" stops both and keeps what was collected.
EOF
  exit
fi

# ---- demo and verify: the real programs, with an autoscaler and load ----

work="$(mktemp -d)"
pids=()
cleanup() {
  for pid in "${pids[@]}" $(cat "$work/k6.pid" 2>/dev/null); do kill "$pid" 2>/dev/null || true; done
  # The autoscaler leaves the servers it started running when it is
  # stopped, on purpose. They are this run's own, so they are stopped here.
  pkill -f "^$work/fakeserver " 2>/dev/null || true
  wait 2>/dev/null || true
  # verify removes its containers and what they collected. demo leaves
  # Prometheus and Grafana up, so that the history can still be read.
  if [ "$mode" = verify ]; then compose down -v >/dev/null 2>&1 || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

go build -o "$work/" ./cmd/...
url="http://127.0.0.1:$gw"; url2="http://127.0.0.1:$((gw + 1))"; door="http://127.0.0.1:$((gw + 2))"
key=dev-laptop-key

# A request that finds no server on waits for the one the autoscaler
# starts for it. Without that, scaling to zero would refuse the first
# request of every morning.
sed -e "s/:8080/:$gw/" -e "s/# wait_for_server_seconds: 240/wait_for_server_seconds: 30/" config.example.yaml > "$work/config.yaml"
grep -q "^  wait_for_server_seconds: 30" "$work/config.yaml" || { echo "config.example.yaml has no wait_for_server_seconds line to switch on" >&2; exit 1; }
if [ -n "${REDIS_URL:-}" ]; then printf 'redis:\n  url: "%s"\n' "$REDIS_URL" >> "$work/config.yaml"; fi
sed "s/^listen: .*/listen: \":$((gw + 1))\"/" "$work/config.yaml" > "$work/config-2.yaml"
"$work/gateway" -config "$work/config.yaml" 2> "$work/gateway.log" & pids+=($!)
"$work/gateway" -config "$work/config-2.yaml" 2> "$work/gateway-2.log" & second=$!; pids+=("$second")
"$work/frontdoor" -listen "127.0.0.1:$((gw + 2))" -gateways "$url,$url2" 2> "$work/frontdoor.log" & pids+=($!)

# The autoscaler runs fake servers in two pretend clouds at the prices of
# the real machines (docs/autoscaling.md, "Two clouds"). Its times are
# seconds where a real one's are minutes, so that a start, a quiet period
# and a stop all happen while someone watches. Each server holds 6,000
# tokens of conversation, which is a few agents, so that more agents need
# more servers.
#
# The spending cap is pretend money too. demo reaches its 2 dollars after
# about twenty minutes, and then shows what the cap does: every server is
# stopped, requests wait, and the alerts say so. Start it again for a new
# bill. Set DEMO_CAP=0 for no cap.
cap="${DEMO_CAP:-2}"; [ "$mode" = verify ] && cap=0.25
"$work/autoscaler" -addr "127.0.0.1:$as" -gateways "$url,$url2" -key "$key" -server-key dev-server-key \
  -fakeserver "$work/fakeserver" -dir "$work/pool" -max 3 -slots 2 -cache-tokens 6000 -spending-cap "$cap" \
  -cloud "name=aws,price=3.36,servers=2,first-port=$f1" \
  -cloud "name=azure,price=6.38,servers=2,first-port=$((f1 + 10))" \
  -interval 1s -quiet 20s -active-for 20s -empty-for 2s -startup 3s -start-timeout 30s -server-startup-delay 3s -lost-after 6s -retry-cloud 10s \
  -server-args "-tokens-per-second 40 -prompt-tokens-per-second 5000" 2> "$work/autoscaler.log" & pids+=($!)

fail() {
  echo "FAIL: $1" >&2
  for log in gateway autoscaler; do echo "--- the end of the $log log ---" >&2; tail -n 15 "$work/$log.log" >&2 || true; done
  compose logs --tail 5 >&2 || true
  exit 1
}
pass() { echo "ok   $1"; }
wait_until() { # wait_until <seconds> <description> <command...>
  local n="$1" what="$2"; shift 2
  for _ in $(seq "$((n * 5))"); do "$@" && return 0; sleep 0.2; done
  fail "timed out waiting until $what"
}
up_at() { curl -sf "$1/healthz" >/dev/null; }
# The front door uses a gateway only after it has passed three health
# checks, and answers 503 until then.
in_use() { curl -s "$door/frontdoor/status" | grep -q '"in_use":"http'; }
wait_until 20 "both gateways are up and the front door uses one" eval "up_at $url && up_at $url2 && in_use"

if [ "$mode" = verify ]; then
  # Prometheus reads a copy of the config with this run's ports in it. The
  # container runs as another user, so the copy must be open to read.
  mkdir "$work/monitoring" "$work/monitoring/scrape"
  sed -e "s/:8080/:$gw/g" -e "s/:8081/:$((gw + 1))/g" -e "s/:8090/:$as/g" "$dir/prometheus.yml" > "$work/monitoring/prometheus.yml"
  chmod -R a+rX "$work"
  export MONITORING_CONFIG="$work/monitoring" MONITORING_SCRAPE="$work/monitoring/scrape"
  check_rules
  pass "the Prometheus config is valid, and every alert is held to its limit, just under and just over"
  compose down -v >/dev/null 2>&1 || true # what a run that was cut short left behind
fi
compose up -d
P="http://127.0.0.1:$prom"; G="http://127.0.0.1:$graf"
query() { curl -sf "$P/api/v1/query" --data-urlencode "query=$1"; } # query <PromQL>: Prometheus's answer, as JSON
some() { query "$1" | grep -q '"result":\[{'; }                      # some <PromQL>: the answer is not empty
wait_until 90 "Prometheus and Grafana are up" eval "curl -sf $P/-/ready >/dev/null && curl -sf $G/api/health >/dev/null"

# The load. A swarm of agents and one person come from test/load/chat.js,
# and a phone asks a question every few seconds. The swarm grows and
# shrinks in turns, so that the autoscaler has something to follow.
#
# k6 is built into this run's folder and started from there, not through
# "go run": stopping "go run" leaves the k6 it started running, and a
# swarm that outlives its run sends its requests into the next one.
k6="${K6:-}"
if [ -z "$k6" ]; then
  GOBIN="$work" go install go.k6.io/k6@v1.8.3 # built from source the first time, which takes a minute or two
  k6="$work/k6"
fi
swarm() { # swarm <agents> <for how long>: runs until that time is up
  "$k6" run --quiet --no-usage-report --no-summary -e "GATEWAY_URL=$door" -e "AGENTS=$1" -e "DURATION=$2" -e THINK=1 -e REQUEST_TIMEOUT=40s \
    test/load/chat.js > "$work/k6.log" 2>&1 &
  echo $! > "$work/k6.pid"
  wait $! || true # a request refused at the spending cap fails k6's own checks, and is meant to
}
phone() {
  while sleep 4; do
    curl -s -o /dev/null --max-time 40 "$door/v1/chat/completions" -H "Authorization: Bearer dev-phone-key" \
      -d "{\"model\":\"fake-model\",\"stream\":true,\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"From the phone, $RANDOM?\"}]}" || true
  done
}

if [ "$mode" = demo ]; then
  cat <<EOF

Grafana:    http://localhost:$graf   (the dashboards; no sign-in)
Prometheus: http://localhost:$prom   (its /targets page shows what it reads, /alerts the alerts)

Two gateways ($url, $url2) behind the front door ($door), and an
autoscaler (http://127.0.0.1:$as/debug/autoscaler) that starts and stops
fake model servers in two pretend clouds. A swarm of agents, a person and
a phone send requests, and the swarm grows and shrinks every minute or two.
The pretend spending cap of $cap dollars is reached after about twenty
minutes. Ctrl-C stops the programs. Prometheus and Grafana stay up, so
the history can still be read; "make dashboards-down" stops them.
EOF
  phone & pids+=($!)
  while true; do
    swarm 3 60s
    swarm 9 90s
    sleep 45 # quiet, so that the autoscaler removes servers
  done
fi

# ---- verify ----

began="$(date +%s)"
both_up() { [ "$(query 'count(up{job="gateway"} == 1)' | grep -o '"[0-9]*"\]' | tr -dc 0-9)" = 2 ]; }
wait_until 30 "Prometheus reads both gateways and the autoscaler" eval "both_up && some 'up{job=\"autoscaler\"} == 1'"
pass "Prometheus reads both gateways and the autoscaler"

# One question, to an empty house: the autoscaler starts a server for it.
ask() { curl -s --max-time 40 "$door/v1/chat/completions" -H "Authorization: Bearer $key" -d '{"model":"fake-model","stream":true,"max_tokens":5,"messages":[{"role":"user","content":"Is anyone there?"}]}'; }
out="$(ask)"
[ "$(tail -n 1 <<<"$out")" = "data: [DONE]" ] || fail "the first request, which finds no server on, was not answered whole: $(tail -c 300 <<<"$out")"
wait_until 30 "Prometheus has found the model server through the gateway's list" some 'up{job="model-server", server=~"aws-.+", cloud="aws"} == 1'
pass "Prometheus finds a model server the autoscaler started, through the gateways' list, and labels it with its name and cloud"

# That server now has nothing to do, which is what the idle alert asks
# about. It fires after half an hour. Within seconds it must be pending.
# The phone starts only after this: a server that answers a question
# every four seconds is not idle, and the alert must not say it is.
alert() { some "ALERTS{alertname=\"$1\", alertstate=\"$2\"${3:+, $3}}"; } # alert <name> <pending|firing> [more labels]
wait_until 30 "the idle alert is pending for the server with nothing to do" alert GPUIdle pending 'server=~"aws-.+"'
pass "a model server with nothing to do makes GPUIdle pending"
phone & pids+=($!)

# The swarm, for as long as the spending cap lasts and a while after.
swarm 8 300s & pids+=($!)
wait_until 60 "a second model server is serving" some 'sum(max by (cloud) (gateway_servers{state="serving"})) >= 2'
# One model server breaks in the middle of the load: it cuts every reply
# after five tokens, and is then killed. The panels for failed tries and
# rescued replies need something to draw.
victim="$(pgrep -af "^$work/fakeserver " | head -n 1)"
[ -n "$victim" ] || fail "no model server process to break"
port="$(sed -n 's/.* -addr 127\.0\.0\.1:\([0-9]*\) .*/\1/p' <<<"$victim")"
curl -sf -o /dev/null -X PUT "http://127.0.0.1:$port/fake/behavior" -d '{"tokens_per_second":40,"prompt_tokens_per_second":5000,"drop_after_tokens":5}' \
  || fail "the model server on port $port did not take its new behaviour"
wait_until 30 "a reply cut by the broken server is written on by another" some 'sum(gateway_reply_resumes_total) > 0'
kill -9 "${victim%% *}"
some 'sum(gateway_server_failures_total) > 0' || fail "the gateways count no failed try on the broken server"
pass "a model server that breaks under load shows as failed tries and as replies rescued"

# The bill passes 50%, 75% and 90% of the cap, and each alert fires in its turn.
for share in 50 75 90; do
  wait_until 120 "the alert for $share% of the spending cap fires" alert "SpendPast${share}PercentOfCap" firing
  pass "SpendPast${share}PercentOfCap fires as the bill passes $share% of the cap: $(query 'gateway:spend_share_of_cap:ratio' | grep -o '"[0-9.]*"\]' | tr -d '"]')"
done
some 'ALERTS{alertname=~"SpendPast(50|75)PercentOfCap", alertstate="firing"}' && fail "an alert for a lower share of the cap still fires beside the one for 90%"
pass "only one of the three shows at a time"

# At the cap the autoscaler stops every server. The swarm keeps asking,
# so requests wait with nobody to serve them.
wait_until 120 "the autoscaler says the cap is reached" some 'gateway_autoscaler_looks_total{reason="cap_reached"} > 0'
wait_until 60 "requests wait with no server serving" alert NoServerForWaitingRequests pending
pass "at the spending cap every server is stopped, and requests that wait with none serving make NoServerForWaitingRequests pending"

# A gateway that is killed stops answering Prometheus.
kill -9 "$second"; wait "$second" 2>/dev/null || true
wait_until 30 "the alert for the killed gateway is pending" alert TargetDown pending "instance=\"host.docker.internal:$((gw + 1))\""
pass "a killed gateway makes TargetDown pending"

# Every panel of both dashboards, asked through Grafana as a browser asks,
# over the time this run took.
MONITORING_GRAFANA="$G" MONITORING_PROMETHEUS="$P" MONITORING_SINCE="$began" go test -count=1 ./test/monitoring -run 'OnTheRealPrograms' -v > "$work/panels.log" 2>&1 \
  || { cat "$work/panels.log" >&2; fail "a panel or an alert reads a number that is not there"; }
grep -E '^ +[a-z_]+\.go:[0-9]+: (ok|note) ' "$work/panels.log" | sed -E 's/^ +[a-z_]+\.go:[0-9]+: //'
echo "verify: all checks passed"
