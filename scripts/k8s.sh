#!/usr/bin/env bash
# Runs the gateway, Redis and fake model servers on a Kubernetes cluster on
# this machine. The cluster is made by kind: one Docker container that plays
# the part of a whole machine. Nothing here costs money or touches a cloud.
#
#   scripts/k8s.sh up       make the cluster, install everything, and leave
#                           it running
#   scripts/k8s.sh verify   the same, then check it from outside
#   scripts/k8s.sh down     delete the cluster
#
# You need Docker, kind, kubectl, helm and Go. docs/kubernetes.md explains
# what each Kubernetes part does here, and lists what "verify" checks.
#
#   KIND_CONFIG   the cluster's config file (default deploy/kind.yaml)
#   K6            the k6 program for the load in "verify" (default: built
#                 from source the first time, which takes a minute or two)
set -euo pipefail
cd "$(dirname "$0")/.."

cluster=gateway
ns=gateway
url="http://127.0.0.1:8480" # deploy/kind.yaml maps this to the gateway
key="dev-laptop-key"
keda_version=2.21.2
# What the cluster runs besides our own image. They are downloaded here and
# copied into the cluster, so the cluster itself needs no internet.
images=(redis:8
  "ghcr.io/kedacore/keda:$keda_version"
  "ghcr.io/kedacore/keda-metrics-apiserver:$keda_version"
  "ghcr.io/kedacore/keda-admission-webhooks:$keda_version")

k() { kubectl --context "kind-$cluster" -n "$ns" "$@"; }
chart() { # chart [--set ...]: install the chart, or change the install
  helm --kube-context "kind-$cluster" -n "$ns" upgrade --install gateway deploy/chart \
    --create-namespace --wait --timeout 3m --set "image.tag=$tag" "$@" >/dev/null
}

up() { # up [--set ...]
  if ! kind get clusters 2>/dev/null | grep -qx "$cluster"; then
    kind create cluster --name "$cluster" --config "${KIND_CONFIG:-deploy/kind.yaml}" --wait 2m
  fi

  # Build both programs for Linux, whatever this machine is, and put them
  # in an image the cluster can run. The image is named after its content,
  # so a change to the code is a new name, and a new name is what makes
  # Kubernetes replace the pods.
  local build id
  build="$(mktemp -d)"
  GOOS=linux CGO_ENABLED=0 go build -trimpath -o "$build/" ./cmd/gateway ./cmd/fakeserver
  id="$(docker build -q -f deploy/Dockerfile "$build")"
  tag="$(cut -c8-19 <<<"$id")" # the first 12 characters after "sha256:"
  docker tag "$id" "gateway:$tag"
  for image in "${images[@]}"; do
    docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null
  done
  # "docker save" with one platform named, because an image from a registry
  # can hold several (Intel, ARM) and the cluster takes only its own.
  docker save --platform "linux/$(go env GOARCH)" -o "$build/images.tar" "gateway:$tag" "${images[@]}"
  kind load image-archive --name "$cluster" "$build/images.tar"
  rm -rf "$build"

  # KEDA is the scaler. It is installed for the whole cluster, in its own
  # namespace. Its install file says "always download the image"; the images
  # were copied in above, so that is changed to "use the copy". --server-side
  # because its definitions are too large for the ordinary "kubectl apply".
  curl -fsSL "https://github.com/kedacore/keda/releases/download/v$keda_version/keda-$keda_version.yaml" \
    | sed 's/imagePullPolicy: Always/imagePullPolicy: IfNotPresent/' \
    | kubectl --context "kind-$cluster" apply --server-side -f - >/dev/null
  kubectl --context "kind-$cluster" -n keda rollout status deployment --timeout 3m >/dev/null

  chart "$@"
}

mode="${1:-}"
case "$mode" in
  up)
    up
    echo "The gateway is on $url. Try:"
    echo
    echo "  curl -N $url/v1/chat/completions \\"
    echo "    -H \"Authorization: Bearer $key\" \\"
    echo "    -d '{\"model\":\"fake-model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}'"
    echo
    echo "  kubectl -n $ns get pods"
    echo "  kubectl -n $ns logs deployment/gateway"
    echo
    echo "\"make k8s-down\" deletes the cluster."
    exit 0 ;;
  down) kind delete cluster --name "$cluster"; exit 0 ;;
  verify) ;;
  *) echo "usage: $0 up|verify|down" >&2; exit 2 ;;
esac

# ---- verify ----
#
# Every check looks from outside, the way a client or an operator does:
# HTTP to the gateway, and kubectl for what Kubernetes reports. The list of
# cases, with what each one proves, is in docs/kubernetes.md.

work="$(mktemp -d)"
# On the way out, also stop any request or load a failed check left running.
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$work"' EXIT

# The model servers write 20 tokens a second here, and may write up to 800
# in one reply, so that a reply can still be running when something is
# replaced. Each request below says how many tokens it wants.
sets=(--set fakeserver.tokensPerSecond=20 --set fakeserver.replyTokens=800 --set keda.scaleDownAfterSeconds=20)
up "${sets[@]}" --set keda.enabled=false

fail() {
  echo "FAIL: $1" >&2
  echo "--- pods ---" >&2; k get pods -o wide >&2 || true
  echo "--- gateway log ---" >&2; k logs deployment/gateway --tail 20 >&2 || true
  exit 1
}
pass() { echo "ok   $1"; }
wait_until() { # wait_until <seconds> <description> <command...>
  local seconds="$1" what="$2"; shift 2
  for _ in $(seq $((seconds * 5))); do "$@" && return 0; sleep 0.2; done
  fail "after $seconds s, still not true: $what"
}
ask() { # ask <question> <reply tokens> -- a streamed chat request
  curl -sN "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d "{\"model\":\"fake-model\",\"stream\":true,\"max_tokens\":$2,\"messages\":[{\"role\":\"user\",\"content\":\"$1\"}]}"
}
whole() { # whole <file> <tokens> -- the reply has that many tokens, each once, then [DONE], and no error
  local reply tokens
  reply="$(cat "$1")" # $(...) drops the blank line a stream ends with
  tokens="$(grep -o '"content":"tok[0-9]* "' <<<"$reply" || true)"
  [ "$(wc -l <<<"$tokens")" = "$2" ] && [ "$(sort -u <<<"$tokens" | wc -l)" = "$2" ] \
    && [ "$(tail -n 1 <<<"$reply")" = "data: [DONE]" ] && ! grep -q '"error"' <<<"$reply"
}
admission() { curl -s -m 5 "$url/debug/admission" -H "Authorization: Bearer $key" || true; }
servers() { curl -s -m 5 "$url/debug/servers" -H "Authorization: Bearer $key" || true; }
in_state() { servers | grep -o "\"id\":\"[^\"]*\"[^}]*\"state\":\"$1\"" | cut -d'"' -f4 || true; } # the servers the gateway shows in that state
serving() { in_state serving | grep -c . || true; }
busy_server() { servers | grep -o '"id":"[^"]*"[^}]*"running":[1-9]' | head -n 1 | cut -d'"' -f4 || true; } # one with a reply running
idle() { local snap; snap="$(admission)"; grep -q '"waiting":0' <<<"$snap" && ! grep -q '"slots_in_use":[1-9]' <<<"$snap"; }
resumes() { curl -s "$url/metrics" | awk '/^gateway_reply_resumes_total/ { n += $NF } END { print n + 0 }'; }
# Pods of one kind, leaving out those on their way out.
pods() { k get pods -l "app=$1" --no-headers 2>/dev/null | grep -v Terminating | awk '{ print $1 }' || true; }
gateway_pod() { pods gateway | tail -n 1; }
# load <seconds> [VAR=value for k6...]: 20 agents and one person. It fails
# unless every reply is whole. A request that hangs counts as failed after
# 25 seconds; without that limit k6 would drop it at the end and say nothing.
load() {
  local seconds="$1"; shift
  env REQUEST_TIMEOUT=25s "$@" ${K6:-go run go.k6.io/k6@v1.8.3} run --quiet --no-usage-report \
    -e "GATEWAY_URL=$url" -e "DURATION=${seconds}s" test/load/chat.js > "$work/k6.txt" 2>&1
}
load_failures() { grep -E '✗|level=(warning|error)' "$work/k6.txt" | head -n 5; }

# -- the request path, inside a cluster --

wait_until 30 "the gateway answers on $url" curl -sf -o /dev/null "$url/healthz"
wait_until 30 "the gateway lists two serving model servers" eval '[ "$(serving)" = 2 ]'
for pod in $(pods fakeserver); do
  in_state serving | grep -qx "$pod" || fail "the gateway does not list the model server pod $pod: $(servers)"
done
pass "the gateway answers through its Service, and both model server pods registered themselves under their pod names"

ask hello 20 > "$work/first.txt"
whole "$work/first.txt" 20 || fail "a streamed reply is not whole; it ends: $(tail -c 300 "$work/first.txt")"
pass "a streamed reply arrives whole through the cluster, 20 tokens then [DONE]"

# -- config and secrets --

status="$(curl -s -o /dev/null -w '%{http_code}' "$url/v1/models" -H "Authorization: Bearer not-a-key")"
[ "$status" = 401 ] || fail "a request with a key that is not in the Secret got $status, want 401"
! k get configmap gateway-config -o yaml | grep -q "$key" || fail "the gateway's key is readable in the ConfigMap; it belongs in the Secret only"
pass "the keys come from the Secret: an unknown key is refused (401), and the ConfigMap holds none"

before="$(gateway_pod)"
sets+=(--set 'gateway.models={fake-model,changed-by-verify}') # kept from here on, or the next change to the chart would undo it and replace the gateway again
chart "${sets[@]}" --set keda.enabled=false
k rollout status deployment/gateway --timeout 2m >/dev/null
wait_until 30 "GET /v1/models shows the model name that was added to the config" \
  eval 'curl -s "$url/v1/models" -H "Authorization: Bearer $key" | grep -q changed-by-verify'
[ "$(gateway_pod)" != "$before" ] || fail "the config changed and the gateway's pod was not replaced"
pass "a change to the config replaces the gateway's pod by itself, and the new pod runs with the new config"

# -- resource limits --

for kind in gateway fakeserver redis; do
  got="$(k get pods -l "app=$kind" -o jsonpath='{.items[0].spec.containers[0].resources}')"
  grep -q '"limits":{"cpu"' <<<"$got" && grep -q '"requests":{"cpu"' <<<"$got" \
    || fail "the $kind pod has no CPU and memory requests and limits: $got"
done
pass "every pod states what it needs and the most it may use (requests and limits)"

# -- health probes --

# A third model server is added. It "loads its model" for five seconds, and
# in that time it must not be ready and must not be given requests.
# The count is changed in the chart's values, not with "kubectl scale":
# the chart stays the one place that says how many there are.
sets+=(--set fakeserver.replicas=3)
chart "${sets[@]}" --set keda.enabled=false & scaling=$!
wait_until 30 "the gateway shows the new model server as starting" eval '[ -n "$(in_state starting)" ]'
new="$(in_state starting)"
ready() { [ "$(k get pod "$1" -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null)" = true ]; }
! ready "$new" || fail "Kubernetes reports the model server $new as ready while it is still loading"
[ "$(serving)" = 2 ] || fail "the gateway gives requests to $(serving) servers while the third is still loading, want 2"
wait_until 30 "the third model server is serving" eval '[ "$(serving)" = 3 ]'
wait_until 30 "Kubernetes reports the third model server as ready" ready "$new"
wait "$scaling" || fail "the chart could not be changed to three model servers"
pass "a model server that is still loading is not ready and gets no requests; once loaded it is ready and serving"

# The gateway's process is killed, as a crash would. Nobody restarts it by
# hand: Kubernetes sees the container is gone and starts it again.
restarts() { k get pod "$1" -o jsonpath='{.status.containerStatuses[0].restartCount}' 2>/dev/null || true; }
crashed="$(gateway_pod)"; was="$(restarts "$crashed")"; crashed_at="$(date +%s)"
docker exec "$cluster-control-plane" pkill -9 -x gateway
back() { [ "$(restarts "$crashed")" = $((was + 1)) ] && [ "$(serving)" = 3 ]; }
wait_until 60 "the gateway is restarted and lists its three model servers again" back
ask "after the crash" 20 > "$work/crash.txt"
whole "$work/crash.txt" 20 || fail "after the gateway was restarted a reply is not whole; it ends: $(tail -c 300 "$work/crash.txt")"
pass "a gateway whose process is killed is started again by Kubernetes, and answers with all its servers after $(($(date +%s) - crashed_at)) s"

# -- a model server goes away --

# Removed the polite way, which is also what scaling down does: Kubernetes
# tells the pod to stop and waits. The server must finish its reply first.
carried="$(resumes)"
ask "a reply of five seconds" 100 > "$work/removed.txt" & client=$!
wait_until 10 "a model server is writing the reply" eval '[ -n "$(busy_server)" ]'
victim="$(busy_server)"
k delete pod "$victim" --wait=false >/dev/null
wait_until 10 "the gateway shows the removed model server as draining" eval 'in_state draining | grep -qx "$victim"'
wait "$client" || true
whole "$work/removed.txt" 100 || fail "the reply a removed model server was writing is not whole; it ends: $(tail -c 300 "$work/removed.txt")"
[ "$(resumes)" = "$carried" ] || fail "the reply was carried on by another server; the removed one should have finished it itself"
pass "a model server that Kubernetes removes drains first: the reply it was writing arrives whole, from that same server"

# Killed with no warning, as when a machine dies. Kubernetes starts a
# replacement, which takes seconds. Hiding the death from the client whose
# reply was cut is the gateway's work, and Kubernetes has no part in it.
wait_until 60 "three model servers are serving again" eval '[ "$(serving)" = 3 ]'
ask "another reply of five seconds" 100 > "$work/killed.txt" & client=$!
wait_until 10 "reply text has reached the client" grep -q '"content":"tok' "$work/killed.txt"
victim="$(busy_server)"
k delete pod "$victim" --grace-period=0 --force >/dev/null 2>&1
wait "$client" || true
whole "$work/killed.txt" 100 || fail "after its model server was killed mid-reply the client does not hold one whole reply; it ends: $(tail -c 300 "$work/killed.txt")"
[ "$(resumes)" = $((carried + 1)) ] || fail "/metrics counts $(resumes) replies carried on, want $((carried + 1)): the one that was cut by the kill"
replaced() { [ "$(serving)" = 3 ] && ! servers | grep -q "\"id\":\"$victim\""; }
wait_until 60 "Kubernetes has replaced the killed model server and the new pod is serving" replaced
pass "a model server pod killed mid-reply: the gateway has another server finish the reply, and Kubernetes starts a replacement under a new name"

# -- Redis --

k exec redis-0 -- redis-cli SET verify:marker kept >/dev/null
ask "a reply while redis is replaced" 100 > "$work/redis.txt" & client=$!
recorded() { [ "$(k exec redis-0 -- redis-cli HLEN gateway:slots 2>/dev/null || echo 0)" -ge 1 ]; }
wait_until 10 "the slot in use is recorded in Redis" recorded
k delete pod redis-0 >/dev/null
ask "a question with redis away or just back" 20 > "$work/redis-2.txt"
whole "$work/redis-2.txt" 20 || fail "a request sent while Redis was being replaced did not get a whole reply"
wait "$client" || true
whole "$work/redis.txt" 100 || fail "a reply that was running when Redis went away is not whole; it ends: $(tail -c 300 "$work/redis.txt")"
k rollout status statefulset/redis --timeout 2m >/dev/null
[ "$(k exec redis-0 -- redis-cli GET verify:marker)" = kept ] || fail "Redis's replacement pod did not get the old pod's data back"
k exec redis-0 -- redis-cli DEL verify:marker >/dev/null
pass "Redis's pod is deleted: no client notices, and the replacement comes back with the same data on the same disk"

# -- the gateway is replaced: a rolling update --
#
# First an idle gateway, while one client asks 20 times a second for the
# list of models. An idle gateway has nothing to finish. The cluster needs
# a moment to stop sending it requests all the same, and a request sent in
# that moment must not find the door closed. That is what the gateway's
# handover is for: told to stop, it serves for five more seconds
# (gateway.handoverSeconds).
before="$(gateway_pod)"
( for _ in $(seq 300); do
    curl -s -m 2 -o /dev/null -w '%{http_code}\n' "$url/v1/models" -H "Authorization: Bearer $key"; sleep 0.05
  done > "$work/asked.txt" ) & asking=$!
sleep 2
k rollout restart deployment/gateway >/dev/null
# The new pod, at the moment Kubernetes first calls it ready, is asked
# directly (from the node, by its own address) which model servers it
# knows. Ready means "send me requests", so by then it must know them all.
new_ready() {
  new="$(k get pods -l app=gateway --no-headers 2>/dev/null | awk -v old="$before" '$1 != old && $2 == "1/1" { print $1 }' | head -n 1)"
  [ -n "$new" ]
}
wait_until 60 "the new gateway pod is ready" new_ready
ip="$(k get pod "$new" -o jsonpath='{.status.podIP}')"
knows="$(docker exec "$cluster-control-plane" curl -s -m 5 "http://$ip:8080/debug/servers" -H "Authorization: Bearer $key" | grep -o '"state":"serving"' | wc -l)"
[ "$knows" = 3 ] || fail "the new gateway was called ready while it listed $knows of the 3 model servers"
pass "a new gateway is called ready only once it lists every model server"
k rollout status deployment/gateway --timeout 2m >/dev/null
wait "$asking" || true
refused="$(grep -vc '^200$' "$work/asked.txt" || true)"
[ "$refused" = 0 ] || fail "while an idle gateway was replaced, $refused of 300 requests were refused or got no answer"
wait_until 30 "the old gateway pod has left" eval '! k get pod "$before" >/dev/null 2>&1'
pass "an idle gateway is replaced while a client asks 20 times a second: none of 300 requests is refused"

# Then under load. This is what the plan asks of this phase: replacing the
# gateway must not drop a request. 20 agents and a person send requests the
# whole time, so some are running and some are waiting in line at the
# moment of the swap.

swap_under_load() { # swap_under_load <description> [VAR=value for k6...]
  local what="$1" before; shift
  before="$(gateway_pod)"
  load 30 "$@" & local k6=$!
  sleep 8
  k rollout restart deployment/gateway >/dev/null
  k rollout status deployment/gateway --timeout 2m >/dev/null
  wait "$k6" || fail "$what: a request failed or a reply was not whole while the gateway was replaced: $(load_failures)"
  [ "$(gateway_pod)" != "$before" ] || fail "$what: the gateway's pod was not replaced"
  wait_until 30 "no slot is held and nobody waits after the load" idle
  # The old pod leaves by itself when its last request is done. One that
  # is still there holds a request that will never finish.
  wait_until 30 "the old gateway pod has finished its requests and left" eval '! k get pod "$before" >/dev/null 2>&1'
  pass "$what: $(grep -o 'http_reqs[. ]*: *[0-9]*' "$work/k6.txt" | grep -o '[0-9]*$') requests, none failed, every reply whole"
}
swap_under_load "the gateway is replaced under load, clients that keep their connections"

# The same with clients that open a new connection for every request, and
# with one reply of 40 seconds running through it. Before this phase a
# stopping gateway cut any reply still running after 30 seconds.
ask "a reply of forty seconds" 800 > "$work/long.txt" & long=$!
wait_until 10 "the long reply has begun" grep -q '"content":"tok' "$work/long.txt"
swap_under_load "the gateway is replaced under load, clients that connect anew each time" K6_NO_CONNECTION_REUSE=true
wait "$long" || true
whole "$work/long.txt" 800 || fail "a reply of 40 seconds that was running when the gateway was replaced is not whole; it ends: $(tail -c 300 "$work/long.txt")"
pass "a reply of 40 seconds that was running when the gateway was replaced arrives whole: the old pod stays until it is done"

# -- KEDA decides how many model servers run --

chart "${sets[@]}" --set keda.enabled=true
k rollout status deployment/gateway --timeout 2m >/dev/null
none() { [ -z "$(pods fakeserver)" ] && ! servers | grep -q '"id"'; }
wait_until 90 "with nobody asking, every model server is stopped" none
pass "with nobody asking, KEDA stops every model server"

asked_at="$(date +%s)"
ask "is anyone there" 20 > "$work/zero.txt"
whole "$work/zero.txt" 20 || fail "a request that arrived with no model server running did not get a whole reply; it ends: $(tail -c 300 "$work/zero.txt")"
pass "a request that arrives with no model server running waits in line, KEDA starts one, and the reply arrives whole after $(($(date +%s) - asked_at)) s"

# Three agents and a person keep two servers busy, and nobody has to wait.
# An empty line must not be read as "no servers needed": a rule that looked
# at the line alone would take the servers away from under their replies.
least=""
load 60 AGENTS=3 & k6=$!
while kill -0 "$k6" 2>/dev/null; do
  now="$(pods fakeserver | grep -c . || true)"
  if [ -n "$least" ] || [ "$now" -ge 2 ]; then
    [ -n "$least" ] && [ "$now" -ge "$least" ] || least="$now"
  fi
  sleep 1
done
wait "$k6" || fail "a request failed under a steady load of three agents: $(load_failures)"
# Two at least. A third may be added when a request waits for a moment.
[ -n "$least" ] && [ "$least" -ge 2 ] || fail "under a steady load that keeps two model servers busy, the fewest running after two had started was ${least:-never two}, want 2 or more"
pass "under a steady load that keeps two model servers busy and nobody waiting, KEDA never runs fewer than two"

most=0
load 30 & k6=$!
while kill -0 "$k6" 2>/dev/null; do
  now="$(pods fakeserver | grep -c . || true)"
  [ "$now" -le "$most" ] || most="$now"
  sleep 1
done
wait "$k6" || fail "a request failed while KEDA was adding model servers: $(load_failures)"
[ "$most" = 3 ] || fail "under 20 agents the most model servers that ran was $most, want the maximum of 3 and never more"
pass "under 20 agents KEDA runs three model servers, its maximum, and no request fails while they are added"

wait_until 90 "the load is over and every model server is stopped again" none
wait_until 10 "no slot is held and nobody waits" idle
pass "when the load stops, KEDA removes the model servers again"

echo "verify: all checks passed. The cluster is still running: \"make k8s-down\" deletes it."
