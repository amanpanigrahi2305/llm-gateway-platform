#!/usr/bin/env bash
# A/B of one pod's capacity: an older commit against the current code, on the
# same cluster, one after the other (old, new, old, new), so that the laptop's
# state affects both alike. Each run builds both images as tag p5 from its
# source and runs the capacity part of phase5-capacity.sh.
#
#   OLD=886c4ee RATES="100 200" docs/evidence/phase5-capacity-ab.sh
#
# Needs what phase5-capacity.sh needs (make kind-up). Uses only the mock
# providers (no LLM cost). The old commit is checked out in a temporary git
# worktree, removed at the end.
set -u
cd "$(dirname "$0")/../.." || exit 1
OLD=${OLD:-886c4ee}
RATES=${RATES:-100 200}
OUT=${OUT:-/tmp/phase5-capacity-ab}
WT=$(mktemp -d)/old
mkdir -p "$OUT"
git worktree add --detach "$WT" "$OLD" > /dev/null || exit 1
trap 'git worktree remove --force "$WT"' EXIT
echo "old = $(git -C "$WT" rev-parse --short HEAD), new = $(git rev-parse --short HEAD)"

gone() { while kubectl get namespace perf > /dev/null 2>&1; do sleep 3; done; }
run() {  # run LABEL SOURCE_DIR
  echo "== $1: build p5 from $(git -C "$2" rev-parse --short HEAD)"
  (cd "$2" && make kind-load TAG=p5 > /dev/null 2>&1) || { echo "build failed"; return 1; }
  gone
  OUT=$OUT/$1 PART=capacity RATES="$RATES" docs/evidence/phase5-capacity.sh > "$OUT/$1.out" 2>&1
  grep -E '^\| [0-9]+ \(' "$OUT/$1.out"
  sleep 20
}
run old-1 "$WT"
run new-1 .
run old-2 "$WT"
run new-2 .
gone
