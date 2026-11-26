# Shared helpers for the chaos experiments in chaos/ (source this file).
#
# Each experiment sends steady load with k6 (loadtest/steady.js, an open model:
# RATE requests per second whatever the answers are) from the host through the
# NodePort, records every request in a CSV, injects a fault at a known time,
# polls Prometheus for the gateway's alerts every 10 s, and ends with
# chaos/report.py: failures and latency before, during and after the fault, a
# 5-second timeline, and when each alert went pending, fired and resolved.
#
# Needs the kind cluster from `make gitops-up` (Argo CD release in namespace
# llm-gateway, monitoring in namespace observability). Uses only the mock
# providers (no LLM cost).
set -u
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$ROOT" || exit 1
NS=llm-gateway
KEY=sk-gw-local-demo-only   # the public demo key of deploy/kind/values.yaml
GW=http://127.0.0.1:8088
MOCK_A=http://127.0.0.1:9190   # mock admin APIs (NodePorts)
MOCK_B=http://127.0.0.1:9191
SEL=app.kubernetes.io/name=llm-gateway
RATE=${RATE:-100}
NAME=$(basename "$0" .sh)
OUT=${OUT:-/tmp/chaos/$NAME}
mkdir -p "$OUT"
: > "$OUT/events.txt"
: > "$OUT/alerts.txt"

ms() { date +%s%3N; }
# mark KIND TEXT: record an event. KIND "fault" starts the fault window and
# "recover" ends it; anything else is a note on the timeline.
mark() {
  local kind=$1
  shift
  echo "$(ms) $kind $*" >> "$OUT/events.txt"
  echo "  [t=$(( ($(ms) - T0) / 1000 ))s] $kind: $*"
}

# start_load SECS: k6 in the background, plus the alert poller.
start_load() {
  T0=$(ms)
  echo "$T0 load ${RATE} req/s for $1 s" >> "$OUT/events.txt"
  K6_CSV_TIME_FORMAT=unix_milli k6 run -q --out csv="$OUT/k6.csv" \
    -e GATEWAY_URL=$GW -e GATEWAY_KEY=$KEY -e RATE="$RATE" -e DURATION="$1s" \
    -e VUS=100 -e MAX_VUS=3000 loadtest/steady.js > "$OUT/k6.txt" 2>&1 &
  K6_PID=$!
  watch_alerts &
  ALERT_PID=$!
}

# at SECS: wait until SECS seconds after the load started.
at() {
  local left=$(( $1 * 1000 - ($(ms) - T0) ))
  [ "$left" -gt 0 ] && sleep "$(awk -v l="$left" 'BEGIN {print l / 1000}')"
  return 0
}

watch_alerts() {
  kubectl -n observability port-forward svc/monitoring-kube-prometheus-prometheus 19095:9090 >/dev/null 2>&1 &
  local pf=$!
  trap 'kill $pf 2>/dev/null' EXIT
  sleep 2
  while :; do
    echo "$(ms) $(python3 chaos/report.py alerts http://127.0.0.1:19095 2>/dev/null || echo error)" >> "$OUT/alerts.txt"
    sleep 10
  done
}

# finish [EXTRA_SECS]: wait for k6, keep polling alerts EXTRA_SECS longer, report.
finish() {
  wait "$K6_PID"
  sleep "${1:-0}"
  kill "$ALERT_PID" 2>/dev/null
  wait "$ALERT_PID" 2>/dev/null
  python3 chaos/report.py summary "$OUT"
}

# prom QUERY...: print the result of each PromQL query.
prom() {
  kubectl -n observability port-forward svc/monitoring-kube-prometheus-prometheus 19096:9090 >/dev/null 2>&1 &
  local pf=$! q
  sleep 2
  for q in "$@"; do
    echo "  $q"
    echo "    = $(python3 chaos/report.py query http://127.0.0.1:19096 "$q")"
  done
  kill $pf
  wait $pf 2>/dev/null
}

# gateway_logs REGEX: log lines of the current gateway pods since the load
# started that match REGEX, with times relative to the fault.
gateway_logs() {
  local since p
  since=$(date -u -d "@$(( T0 / 1000 - 5 ))" +%Y-%m-%dT%H:%M:%SZ)
  for p in $(kubectl -n $NS get pods -l $SEL -o name); do
    kubectl -n $NS logs "$p" --since-time="$since" 2>/dev/null | grep -E "$1" | sed "s|^|${p#pod/} |"
  done | python3 chaos/report.py logs "$OUT"
}

# Seconds since the load started, for prom's [range] selectors.
test_secs() { echo $(( ($(ms) - T0) / 1000 + 30 )); }

gateway_pods() { kubectl -n $NS get pods -l $SEL --no-headers 2>/dev/null; }
ready_count()  { kubectl -n $NS get pods -l $SEL -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | grep -c True; }
