#!/usr/bin/env bash
# Chaos 2: the primary provider (mock-a) becomes slow: 8 s before the first
# token, longer than its 5 s first-token timeout (ttft_timeout in
# deploy/kind/values.yaml), for 3 minutes. See 02-provider-slow.md.
source "$(dirname "$0")/lib.sh"
LOAD=${LOAD:-330}
curl -sf -X POST $MOCK_A/admin/reset > /dev/null
curl -sf -X POST $MOCK_B/admin/reset > /dev/null
echo "## Chaos 2: slow primary provider (${RATE} req/s for ${LOAD} s)"
start_load "$LOAD"
at 30
curl -sf -X PATCH -d '{"ttft_ms": 8000}' $MOCK_A/admin/settings > /dev/null && mark fault "mock-a first token after 8 s (timeout 5 s)"
at 210
curl -sf -X POST $MOCK_A/admin/reset > /dev/null && mark recover "mock-a back to normal speed"
finish 90
echo
echo "### Breaker changes in the gateway logs"
gateway_logs '"circuit breaker state changed"'
echo
echo "### Gateway metrics over the test (Prometheus)"
s=$(test_secs)
prom "sum by (provider, result) (round(increase(llm_gateway_upstream_requests_total[${s}s])))" \
     "sum by (provider, to) (round(increase(llm_gateway_circuit_breaker_transitions_total[${s}s])))" \
     "histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[${s}s])))" \
     "max_over_time(llm_gateway:overhead_slow:ratio_rate5m[${s}s])"
