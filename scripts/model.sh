#!/usr/bin/env bash
# Checks the model of two gateways sharing a model server's slots through
# Redis (formal/Slots.tla) with TLC, the TLA+ model checker. TLC tries every
# order the steps can happen in, which tests cannot.
#
#   scripts/model.sh           run every check and print one line for each
#   scripts/model.sh <name>    run one check and print TLC's own output,
#                              with the steps that break the promise if any
#   scripts/model.sh confirm   record that the model describes the code as
#                              it is now (formal/covered)
#
# There are three kinds of check. The promises must hold. The known limits
# must break, because they are cases the design does not cover and the
# model would be wrong if it said otherwise. And each mistake put into the
# model on purpose must be caught, because a check that cannot fail proves
# nothing. The skill .claude/skills/check-slot-model says what to do with
# a result.
#
# It needs Java. The checker itself is downloaded once, to ~/.cache.
set -euo pipefail
cd "$(dirname "$0")/.."

# formal/covered lists the files the model stands for, each with the
# fingerprint git gives its contents. A file that has changed since someone
# last confirmed the model against it is named after every run. A
# fingerprint is used and not a commit, because it stays the same when a
# branch is rebased onto main.
covered="internal/admission/line.go internal/admission/redisstore/slots.go"
if [ "${1:-}" = confirm ]; then
  for f in $covered; do echo "$(git hash-object "$f")  $f"; done > formal/covered
  echo "recorded in formal/covered: the model describes these files as they are now"
  exit
fi
stale() {
  local f
  for f in $covered; do
    grep -qx "$(git hash-object "$f")  $f" formal/covered \
      || echo "note: $f has changed since the model was last confirmed against it. See .claude/skills/check-slot-model"
  done
}

version=1.8.0
sha=660e7b331afbf57249801377f8352d12d953c838bf94e1dedd6b4c42bc6766c8
jar="${TLA_JAR:-${XDG_CACHE_HOME:-$HOME/.cache}/tla2tools-$version.jar}"
if [ ! -f "$jar" ]; then
  mkdir -p "$(dirname "$jar")"
  curl -fsSL -o "$jar.part" "https://github.com/tlaplus/tlaplus/releases/download/v$version/tla2tools.jar"
  echo "$sha  $jar.part" | sha256sum -c --quiet - || { echo "the downloaded checker is not the expected file" >&2; exit 1; }
  mv "$jar.part" "$jar"
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cp formal/Slots.tla "$work/"

# name | must | size | Redis may fail | Redis may forget | a gateway may stall | mistake | what is checked
# "must" is "hold", or the promise that has to break. "size" is the server's
# slots, the slots one gateway process asks for in its life, and how many
# times a gateway may be started. Larger sizes find nothing more and take
# many times longer.
checks='
promises-redis-healthy        | hold              | 2 3 2 | FALSE | FALSE | FALSE | none                  | INVARIANTS TypeOK NoOverfill OwnLimit InStep
promises-redis-fails          | hold              | 1 2 1 | TRUE  | FALSE | FALSE | none                  | INVARIANTS TypeOK OwnLimit Bounded InStep
promises-dead-gateway         | hold              | 1 2 2 | FALSE | FALSE | FALSE | none                  | PROPERTY DeadSlotsComeFree
limit-redis-down              | NoOverfill        | 1 2 1 | TRUE  | FALSE | FALSE | none                  | INVARIANTS NoOverfill
limit-redis-forgets           | NoOverfill        | 1 2 1 | FALSE | TRUE  | FALSE | none                  | INVARIANTS NoOverfill
limit-gateway-stalls          | NoOverfill        | 1 2 1 | FALSE | FALSE | TRUE  | none                  | INVARIANTS NoOverfill
mistake-script-ignores-others | NoOverfill        | 1 2 1 | FALSE | FALSE | FALSE | script_ignores_others | INVARIANTS NoOverfill
mistake-refusal-ignored       | NoOverfill        | 1 2 1 | FALSE | FALSE | FALSE | refusal_ignored       | INVARIANTS NoOverfill
mistake-grant-before-answer   | NoOverfill        | 1 2 1 | FALSE | FALSE | FALSE | grant_before_answer   | INVARIANTS NoOverfill
mistake-release-not-published | InStep            | 1 2 1 | FALSE | FALSE | FALSE | release_not_published | INVARIANTS InStep
mistake-probe-trusts-its-list | InStep            | 1 2 1 | TRUE  | FALSE | FALSE | probe_trusts_its_list | INVARIANTS InStep
mistake-lists-never-expire    | DeadSlotsComeFree | 1 1 1 | FALSE | FALSE | FALSE | lists_never_expire    | PROPERTY DeadSlotsComeFree
'

run() { # run <name>: writes TLC's output to $work/<name>.out and sets $must
  local name="$1" line size fail forget pause bug props
  line="$(grep -E "^$name +\|" <<<"$checks")" || { echo "no check named $name" >&2; exit 2; }
  IFS='|' read -r _ must size fail forget pause bug props <<<"$line"
  must="$(xargs <<<"$must")"
  read -r limit leases lives <<<"$size"
  cat > "$work/$name.cfg" <<EOF
SPECIFICATION Spec
CONSTANTS
  Gateways = {a, b}
  Limit = $limit
  MaxLeases = $leases
  MaxLives = $lives
  RedisMayFail = $fail
  RedisMayForget = $forget
  MayPause = $pause
  Bug = "$(xargs <<<"$bug")"
$(sed -e 's/INVARIANTS/\nINVARIANTS/' -e 's/PROPERTY/\nPROPERTY/' <<<"$props")
EOF
  (cd "$work" && java -XX:+UseParallelGC -cp "$jar" tlc2.TLC -deadlock -workers auto \
    -metadir "$work/states-$name" -config "$name.cfg" Slots.tla > "$name.out" 2>&1) || true
}

# verdict <name>: what TLC found. "hold", the name of a broken promise, or
# "error" when the model itself did not run.
verdict() {
  local out="$work/$1.out"
  if grep -q "Model checking completed. No error has been found." "$out"; then echo hold
  elif grep -q "Temporal propert.* violated" "$out"; then echo DeadSlotsComeFree
  elif grep -q "Invariant .* is violated" "$out"; then sed -n 's/.*Invariant \(.*\) is violated.*/\1/p' "$out" | head -n 1
  else echo error
  fi
}

if [ $# -gt 0 ]; then
  run "$1"
  cat "$work/$1.out"
  echo "expected: $must. found: $(verdict "$1")"
  stale
  [ "$(verdict "$1")" = "$must" ]
  exit
fi

failed=0
while IFS='|' read -r name _; do
  name="$(xargs <<<"$name")"
  [ -n "$name" ] || continue
  run "$name"
  found="$(verdict "$name")"
  states="$(sed -n 's/^\([0-9]*\) states generated, \([0-9]*\) distinct.*/\2 states/p' "$work/$name.out" | tail -n 1)"
  if [ "$found" != "$must" ]; then
    failed=1
    echo "FAIL $name: expected $must, found $found. See: scripts/model.sh $name"
  elif [ "$must" = hold ]; then
    echo "ok   $name: every promise holds in every order of steps ($states)"
  else
    echo "ok   $name: $must breaks, as it must"
  fi
done <<<"$checks"
stale
[ "$failed" = 0 ] && echo "model: all checks came out as expected"
exit "$failed"
