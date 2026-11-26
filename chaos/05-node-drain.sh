#!/usr/bin/env bash
# Chaos 5: drain a worker node under load, as a node upgrade would. The node
# is uncordoned at the end. See 05-node-drain.md.
#   NODE=llm-gateway-worker2 (default): it runs half of the gateway pods and
#   the single-replica dev mocks (mock-a, mock-b) and Redis.
source "$(dirname "$0")/lib.sh"
NODE=${NODE:-llm-gateway-worker2}
LOAD=${LOAD:-240}
trap 'kubectl uncordon "$NODE" > /dev/null 2>&1' EXIT
curl -sf -X POST $MOCK_A/admin/reset > /dev/null
curl -sf -X POST $MOCK_B/admin/reset > /dev/null
kubectl argo rollouts status llm-gateway -n $NS --timeout 120s > /dev/null

placement() {
  kubectl -n $NS get pods -o wide --no-headers | grep -v canary |
    awk '{n = $1; sub(/-[a-z0-9]+-[a-z0-9]+$/, "", n); c[$7 " " n]++} END {for (k in c) print "  " k " x" c[k]}' | sort
}
echo "## Chaos 5: drain $NODE (${RATE} req/s for ${LOAD} s)"
echo "before (node, workload, pods):"
placement
(while :; do echo "$(ms) $(ready_count)"; sleep 1; done) > "$OUT/ready.txt" &
RP=$!
start_load "$LOAD"
at 30
mark fault "kubectl drain $NODE"
kubectl drain "$NODE" --ignore-daemonsets --delete-emptydir-data --timeout=180s > "$OUT/drain.txt" 2>&1
mark recover "drain finished (exit $?)"
finish 30
kill $RP
echo
echo "after (node, workload, pods):"
placement
echo "pods not running after the drain:"
kubectl get pods -A --no-headers | awk '$4 != "Running" && $4 != "Completed" {print "  " $1, $2, $4}'
echo "drain log (evictions refused by a PDB, then retried):"
grep -c 'Cannot evict pod as it would violate' "$OUT/drain.txt" | sed 's/^/  refusals: /'
grep -E '^evicting|evicted$' "$OUT/drain.txt" | awk '{print $NF, $0}' | cut -d' ' -f2- | sed 's/^/  /' | head -40
echo
echo "### Limit store and breaker messages in the gateway logs"
gateway_logs '"limit store is (down|back)"|"circuit breaker state changed"'
