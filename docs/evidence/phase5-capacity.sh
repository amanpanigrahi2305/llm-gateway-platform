#!/usr/bin/env bash
# Phase 5 evidence: how many requests per second one gateway pod serves within
# the SLOs, the gateway overhead at each rate, and how long the HPA takes to
# scale out. Needs: make kind-up, and images built as p5 (make kind-load TAG=p5).
# Runs a separate release in namespace "perf" (deploy/kind/perf-values.yaml)
# with the load from a k6 Job inside the cluster, and deletes the namespace at
# the end (KEEP=1 keeps it). Uses only the mock providers (no LLM cost).
#
#   docs/evidence/phase5-capacity.sh                # both parts
#   PART=capacity docs/evidence/phase5-capacity.sh  # or PART=hpa
#
# A capacity step passes when all of these hold for the whole step:
#   - fewer than 0.1% of requests fail (the availability SLO is 99.9%)
#   - gateway overhead p95 <= 50 ms (the latency SLO, docs/SLOs.md)
#   - k6 sent at least 99% of the requests (it skips one when all its
#     virtual users are still waiting for answers)
# The laptop running kind is noisy (other programs take CPU now and then), so
# a failed step runs once more: a rate fails only when it fails twice in a row.
# Both tries are in the table.
set -u
cd "$(dirname "$0")/../.." || exit 1
NS=perf
KEY=sk-gw-local-demo-only
GW=http://llm-gateway
OUT=${OUT:-/tmp/phase5-capacity}
PART=${PART:-all}
RATES=${RATES:-100 200 300 400 500 600}
STEP=${STEP:-60}
HPA_RATE=${HPA_RATE:-200}
HPA_LOAD=${HPA_LOAD:-180}
SEL=app.kubernetes.io/name=llm-gateway
MD=scripts/loadtest/metrics-diff.py
mkdir -p "$OUT"

now()   { awk '{print $1}' /proc/uptime; }
since() { awk -v a="$1" -v b="$(now)" 'BEGIN{printf "%.0f", b-a}'; }

install() {
  helm upgrade --install llm-gateway deploy/helm/llm-gateway -n $NS --create-namespace \
    -f deploy/kind/values.yaml -f deploy/kind/perf-values.yaml "$@" --wait --timeout 5m >/dev/null
}

load() {  # load RATE SECS: run capacity.js in the cluster, print its result line
  scripts/loadtest/k6-job.sh $NS capacity.js -e RATE="$1" -e DURATION="$2s" \
    -e GATEWAY_URL=$GW -e GATEWAY_KEY=$KEY | grep '^K6RESULT' | cut -d' ' -f2-
}

snap() {  # snap FILE: the gateway pod's /metrics (there is one pod)
  local pod pf
  pod=$(kubectl -n $NS get pods -l $SEL -o name | head -1)
  kubectl -n $NS port-forward "$pod" 19464:9464 >/dev/null 2>&1 & pf=$!
  for _ in $(seq 1 30); do
    python3 $MD snap http://127.0.0.1:19464/metrics "$1" 2>/dev/null && break
    sleep 0.3
  done
  kill $pf; wait $pf 2>/dev/null
}

step() {  # step RATE: one step; appends its result line to steps.jsonl
  local r=$1 k6 m top
  snap "$OUT/before-$r.txt"
  # CPU of every pod, sampled near the end of the step (metrics-server keeps a 15 s window).
  (sleep $((STEP - 10)); kubectl -n $NS top pods --no-headers > "$OUT/top-$r.txt" 2>&1) &
  k6=$(load "$r" "$STEP")
  [ -n "$k6" ] || k6='{}'
  snap "$OUT/after-$r.txt"
  m=$(python3 $MD diff "$OUT/before-$r.txt" "$OUT/after-$r.txt" "$STEP")
  wait
  top=$(awk '{sub(/-[a-z0-9]+-[a-z0-9]+$/, "", $1); printf "%s=%s ", $1, $2}' "$OUT/top-$r.txt")
  local n=$(( $(grep -c "\"rate\": $r," "$OUT/steps.jsonl") + 1 ))
  python3 - "$r" "$STEP" "$k6" "$m" "$top" "$n" <<'EOF' >> "$OUT/steps.jsonl"
import json, sys
rate, secs = int(sys.argv[1]), int(sys.argv[2])
k6, m = json.loads(sys.argv[3]), json.loads(sys.argv[4])
req = k6.get("requests", 0)
failed = sum(k6.get(k, 0) for k in ("http_4xx", "http_5xx", "conn_error"))
p95 = m["overhead_p95_ms"]
checks = {
    "errors_ok": req > 0 and failed / req < 0.001,
    "overhead_ok": p95 is not None and p95 <= 50,
    "full_rate": req >= 0.99 * rate * secs,
}
print(json.dumps({"rate": rate, "try": int(sys.argv[6]), "pass": all(checks.values()), **checks,
                  "k6": k6, "gateway": m, "top": sys.argv[5].strip()}))
EOF
}

try() {  # try RATE: one step, and one more if it failed; status 0 when a try passed
  local n
  for n in 1 2; do
    step "$1"
    if tail -1 "$OUT/steps.jsonl" | grep -q '"pass": true'; then
      echo "  $1 req/s, try $n: pass"
      return 0
    fi
    echo "  $1 req/s, try $n: fail"
  done
  return 1
}

redis_cpu() {  # "<seconds spent running commands> <seconds of CPU in total> <commands>"
  kubectl -n $NS exec deploy/llm-gateway-redis -- sh -c 'redis-cli info commandstats; redis-cli info cpu' | tr -d '\r' |
    awk -F'[,:=]' '/^cmdstat_/ {calls += $3; usec += $5} /^used_cpu_(sys|user):/ {cpu += $2}
                   END {printf "%.3f %.3f %d", usec / 1e6, cpu, calls}'
}

capacity() {
  echo "## A. Capacity of one gateway pod (CPU limit 1), ${STEP} s per step"
  install
  kubectl -n $NS get pods -o wide --no-headers | awk '{print "  " $1, $3, $7}'
  : > "$OUT/steps.jsonl"
  load 100 15 > /dev/null   # warm-up, not counted
  kubectl -n $NS exec deploy/llm-gateway-redis -- redis-cli config resetstat > /dev/null
  local redis_before
  redis_before=$(redis_cpu)
  local last_pass=0 first_fail=0 r
  for r in $RATES; do
    if try "$r"; then last_pass=$r; else first_fail=$r; break; fi
  done
  # One more rate halfway between the last pass and the first failure.
  if [ "$first_fail" -gt 0 ] && [ "$last_pass" -gt 0 ]; then
    r=$(( (last_pass + first_fail) / 2 / 25 * 25 ))
    [ "$r" -gt "$last_pass" ] && try "$r"
  fi
  # Where Redis's CPU went during the steps: running commands, or the rest
  # (mostly network I/O: reading requests, writing answers).
  read -r _ cpu0 _ <<<"$redis_before"
  read -r usec1 cpu1 calls1 <<<"$(redis_cpu)"
  awk -v u="$usec1" -v c="$((calls1))" -v cpu="$(awk -v a="$cpu0" -v b="$cpu1" 'BEGIN {print b - a}')" 'BEGIN {
    printf "Redis during the steps: %d commands, %.2f s running them, %.2f s of CPU in total (%.0f%% outside commands)\n",
      c, u, cpu, 100 * (cpu - u) / cpu }'
  python3 - "$OUT/steps.jsonl" <<'EOF'
import json, sys
rows = sorted((json.loads(l) for l in open(sys.argv[1])), key=lambda x: x["rate"])
print()
print("| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |")
print("|---|---|---|---|---|---|---|---|---|")
for x in rows:
    k, g = x["k6"], x["gateway"]
    failed = sum(k.get(n, 0) for n in ("http_4xx", "http_5xx", "conn_error"))
    why = [] if x["pass"] else [n for n in ("errors_ok", "overhead_ok", "full_rate") if not x[n]]
    secs = int(str(k.get("duration", "60s")).rstrip("s"))
    print(f"| {x['rate']} ({x['try']}) | {k.get('requests', 0):,} ({k.get('requests', 0) / secs:.0f}/s) | {failed:,} "
          f"| {k.get('p50_ms')} / {k.get('p95_ms')} / {k.get('p99_ms')} "
          f"| {g['overhead_p50_ms']} / {g['overhead_p95_ms']} / {g['overhead_p99_ms']} "
          f"| {g['cpu_cores']:.2f} cores | {1000 * g['cpu_cores'] * secs / max(k.get('requests', 0), 1):.2f} ms "
          f"| {g['upstream_mean_ms']} ms "
          f"| {'yes' if x['pass'] else 'no: ' + ', '.join(why)} |")
best = max((x["rate"] for x in rows if x["pass"]), default=0)
print(f"\nmax rate that passed: {best} req/s per pod")
for x in rows:
    print(f"  {x['rate']}/s try {x['try']}: status={x['gateway']['status']} ledger={x['gateway']['ledger']} dropped={x['k6'].get('dropped')} max_vus={x['k6'].get('max_vus')}")
    print(f"    top: {x['top']}")
EOF
}

hpa() {
  echo
  echo "## B. HPA scale-out: ${HPA_RATE} req/s for ${HPA_LOAD} s on 1 pod"
  echo "HPA: 1 to 4 pods, target 70% of the 250m CPU request."
  install --set autoscaling.enabled=true
  kubectl -n $NS scale deploy/llm-gateway --replicas=1 >/dev/null
  kubectl -n $NS rollout status deploy/llm-gateway --timeout 120s >/dev/null
  # Wait until the HPA has a CPU reading and wants 1 pod.
  for _ in $(seq 1 60); do
    [ "$(kubectl -n $NS get hpa llm-gateway -o jsonpath='{.status.currentMetrics[0].resource.current.averageUtilization} {.status.desiredReplicas}' | awk '{print ($1 != "" && $2 == 1)}')" = 1 ] && break
    sleep 5
  done
  echo "before: $(kubectl -n $NS get hpa llm-gateway --no-headers)"
  local t0 pl
  t0=$(now)
  (while :; do
     read -r cpu cur des <<<"$(kubectl -n $NS get hpa llm-gateway -o jsonpath='{.status.currentMetrics[0].resource.current.averageUtilization} {.status.currentReplicas} {.status.desiredReplicas}')"
     echo "t=$(since "$t0") cpu=${cpu:-?}% replicas=${cur:-?} desired=${des:-?} ready=$(kubectl -n $NS get deploy llm-gateway -o jsonpath='{.status.readyReplicas}')"
     sleep 2
   done) > "$OUT/hpa-timeline.txt" & pl=$!
  (sleep $((HPA_LOAD - 15)); kubectl -n $NS top pods -l $SEL --no-headers > "$OUT/hpa-top.txt" 2>&1) &
  load "$HPA_RATE" "$HPA_LOAD" > "$OUT/hpa-k6.json"
  kill $pl; wait 2>/dev/null
  echo "k6: $(cat "$OUT/hpa-k6.json")"
  echo "timeline (every 2 s, only when something changed; t = seconds since the load started):"
  awk '{k=$2" "$3" "$4" "$5} k!=last {print "  " $0; last=k}' "$OUT/hpa-timeline.txt" | head -60
  python3 - "$OUT/hpa-timeline.txt" <<'EOF'
import re, sys
rows = []
for line in open(sys.argv[1]):
    d = dict(re.findall(r"(\w+)=(\S+)", line))
    rows.append((int(d["t"]), d["desired"], d["ready"]))
num = lambda s: int(s) if s.isdigit() else 0
first_up = next((t for t, des, _ in rows if num(des) > 1), None)
final = max(num(des) for _, des, _ in rows)
all_ready = next((t for t, _, rdy in rows if num(rdy) >= final), None)
print(f"first scale-out decision: t={first_up}s; most pods wanted: {final}; all {final} ready: t={all_ready}s")
EOF
  echo "pods near the end of the load: $(awk '{printf "%s %s; ", $1, $2}' "$OUT/hpa-top.txt")"
  echo "HPA events:"
  kubectl -n $NS get events --field-selector involvedObject.kind=HorizontalPodAutoscaler \
    --sort-by=.lastTimestamp -o custom-columns=REASON:.reason,MESSAGE:.message --no-headers | tail -6 | sed 's/^/  /'
}

# CPU throttling of each container during the test (cAdvisor metrics from the
# kind cluster's Prometheus, when it is installed): the share of 100 ms CFS
# periods in which the container hit its CPU limit.
throttling() {
  kubectl -n observability get svc monitoring-kube-prometheus-prometheus > /dev/null 2>&1 || return 0
  local secs=$(( $(date +%s) - START + 60 )) pf q
  kubectl -n observability port-forward svc/monitoring-kube-prometheus-prometheus 19098:9090 > /dev/null 2>&1 & pf=$!
  sleep 2
  echo
  echo "## C. CPU throttling during the test (share of CFS periods throttled)"
  for q in \
    "sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace=\"$NS\",container=~\"gateway|mock\"}[${secs}s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace=\"$NS\",container=~\"gateway|mock\"}[${secs}s]))" \
    "max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace=\"$NS\",container=~\"gateway|mock\"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace=\"$NS\",container=~\"gateway|mock\"}[1m])))[${secs}s:15s]))"; do
    echo "  $q"
    echo "    = $(python3 chaos/report.py query http://127.0.0.1:19098 "$q")"
  done
  kill $pf; wait $pf 2>/dev/null
}

START=$(date +%s)
case $PART in
  capacity) capacity ;;
  hpa) hpa ;;
  *) capacity; hpa ;;
esac
throttling
[ -n "${KEEP:-}" ] || kubectl delete namespace $NS --wait=false >/dev/null
