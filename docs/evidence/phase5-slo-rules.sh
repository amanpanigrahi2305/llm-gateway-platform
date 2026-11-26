#!/usr/bin/env bash
# Phase 5 evidence: the SLO and dependency alert rules are valid, their unit
# tests pass, and the tests fail when a threshold is weakened (mutation check).
set -u
cd "$(dirname "$0")/../.." || exit 1
RULES=deploy/helm/llm-gateway/rules/gateway.rules.yaml
TESTS=observability/rules/tests/gateway.rules.test.yaml
promtool --version | head -1
echo "## 1. promtool check rules"
promtool check rules "$RULES"
echo "## 2. promtool test rules"
promtool test rules "$TESTS"
echo "unit tests in the file: $(grep -c '^  - name:' "$TESTS")"
echo "## 3. Mutation check: each weakened rule must make a test fail"
mutate() { # sed-expression label
  d=$(mktemp -d); mkdir -p "$d/$(dirname "$RULES")" "$d/$(dirname "$TESTS")"
  sed "$1" "$RULES" > "$d/$RULES"; cp "$TESTS" "$d/$TESTS"
  out=$(promtool test rules "$d/$TESTS" 2>&1); rc=$?
  if [ $rc -ne 0 ]; then
    echo "  caught: $2 (failing test: $(echo "$out" | grep -oE 'name: [^,]+' | head -1 | cut -c7-))"
  else
    echo "  MISSED: $2"
  fi
  rm -rf "$d"
}
mutate 's/(14.4 \* 0.001)/(144 * 0.001)/g' "page threshold, 1 h window: 14.4x -> 144x"
mutate 's/(6 \* 0.001)/(60 * 0.001)/g'     "page threshold, 6 h window: 6x -> 60x"
mutate 's/(14.4 \* 0.05)/(1.44 * 0.05)/g'  "latency page 10x too sensitive"
mutate 's/status!~"4.."/status!~"5.."/g'   "4xx counted as valid traffic"
mutate 's/>= 0.8/>= 0.9/'                  "budget alert at 90% instead of 80%"
mutate 's/== 2$/== 1/'                     "breaker alert on half-open instead of open"
