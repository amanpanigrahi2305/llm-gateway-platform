#!/usr/bin/env bash
# Chaos 1: the primary provider (mock-a) answers every request with 503 for
# 3 minutes while clients send steady traffic. See 01-provider-outage.md.
source "$(dirname "$0")/lib.sh"
LOAD=${LOAD:-330}
curl -sf -X POST $MOCK_A/admin/reset > /dev/null
curl -sf -X POST $MOCK_B/admin/reset > /dev/null
echo "## Chaos 1: primary provider outage (${RATE} req/s for ${LOAD} s)"
start_load "$LOAD"
at 30
curl -sf -X PATCH -d '{"outage": true}' $MOCK_A/admin/settings > /dev/null && mark fault "mock-a outage on (every call gets 503)"
at 210
curl -sf -X PATCH -d '{"outage": false}' $MOCK_A/admin/settings > /dev/null && mark recover "mock-a outage off"
finish 90
echo
echo "### Breaker changes in the gateway logs (10 pods, one breaker per provider each)"
gateway_logs '"circuit breaker state changed"'
echo
echo "### Gateway counters over the test (Prometheus)"
s=$(test_secs)
prom "sum by (provider, result) (round(increase(llm_gateway_upstream_requests_total[${s}s])))" \
     "sum by (alias) (round(increase(llm_gateway_failovers_total[${s}s])))" \
     "sum by (provider, to) (round(increase(llm_gateway_circuit_breaker_transitions_total[${s}s])))"
