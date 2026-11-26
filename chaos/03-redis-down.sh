#!/usr/bin/env bash
# Chaos 3: the limit store (Redis) stops working while clients send steady
# traffic. The kind release uses limits.on_store_error: fail_open, so requests
# should still succeed. See 03-redis-down.md.
#   MODE=hang (default): Redis accepts connections but answers nothing for
#             3 minutes (CLIENT PAUSE), like a stuck or partitioned server.
#   MODE=kill: the Redis pod is deleted; Kubernetes starts a new one, empty
#             (the dev Redis keeps its data in an emptyDir).
source "$(dirname "$0")/lib.sh"
MODE=${MODE:-hang}
OUT=$OUT-$MODE
mkdir -p "$OUT"
: > "$OUT/events.txt"
: > "$OUT/alerts.txt"
LOAD=${LOAD:-330}
REDIS="kubectl -n $NS exec deploy/llm-gateway-redis -- redis-cli"
SPENT_KEY="gw:usd:day:demo:$(date -u +%Y-%m-%d)"   # the demo key's spend today, in nano-USD
curl -sf -X POST $MOCK_A/admin/reset > /dev/null
echo "## Chaos 3 ($MODE): limit store down (${RATE} req/s for ${LOAD} s)"
echo "demo key's spend today before the test: $($REDIS GET "$SPENT_KEY") nano-USD"
start_load "$LOAD"
at 30
if [ "$MODE" = hang ]; then
  $REDIS CLIENT PAUSE 180000 ALL > /dev/null && mark fault "Redis paused: no answers for 180 s"
  at 210
  mark recover "Redis pause over"
else
  kubectl -n $NS delete pod -l app.kubernetes.io/name=llm-gateway-redis --wait=false > /dev/null && mark fault "Redis pod deleted"
  kubectl -n $NS wait pod -l app.kubernetes.io/name=llm-gateway-redis --for=condition=Ready --timeout=120s > /dev/null 2>&1
  until [ "$($REDIS PING 2>/dev/null | tr -d '\r')" = PONG ]; do sleep 0.5; done
  mark recover "new Redis pod answers PING"
  echo "demo key's spend today right after the restart: $($REDIS GET "$SPENT_KEY" | tr -d '\r') nano-USD"
fi
finish 90
echo "demo key's spend today at the end: $($REDIS GET "$SPENT_KEY" | tr -d '\r') nano-USD"
echo
echo "### Limit store messages in the gateway logs"
gateway_logs '"limit store is (down|back)"'
echo
echo "### Gateway metrics over the test (Prometheus)"
s=$(test_secs)
prom "sum by (status) (round(increase(llm_gateway_requests_total[${s}s])))" \
     "histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[${s}s])))" \
     "max_over_time(llm_gateway:overhead_slow:ratio_rate5m[${s}s])" \
     "min_over_time(min(llm_gateway_limit_store_up)[${s}s:15s])"
