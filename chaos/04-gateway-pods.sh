#!/usr/bin/env bash
# Chaos 4: gateway pods go away under load. See 04-gateway-pods.md.
#   MODE=evict-pdb   (default) evict all 10 pods at once through the eviction
#                    API, as `kubectl drain` does, with the PodDisruptionBudget
#                    (maxUnavailable 1) in place
#   MODE=evict-nopdb the same without the PDB: Argo CD auto-sync is paused, the
#                    PDB deleted, and both are restored at the end
#   MODE=kill        force-delete 5 of the 10 pods with no grace period, like a
#                    crash or a lost node (a PDB never applies to this)
source "$(dirname "$0")/lib.sh"
MODE=${MODE:-evict-pdb}
OUT=$OUT-$MODE
mkdir -p "$OUT"
: > "$OUT/events.txt"
: > "$OUT/alerts.txt"
LOAD=${LOAD:-150}

# evict POD: ask the API server to evict the pod; retry every second while the
# PDB refuses (HTTP 429), like kubectl drain. Prints the number of refusals.
evict() {
  local body refused=0
  body="{\"apiVersion\":\"policy/v1\",\"kind\":\"Eviction\",\"metadata\":{\"name\":\"$1\",\"namespace\":\"$NS\"}}"
  until echo "$body" | kubectl create --raw "/api/v1/namespaces/$NS/pods/$1/eviction" -f - > /dev/null 2>&1; do
    kubectl -n $NS get pod "$1" > /dev/null 2>&1 || break
    refused=$((refused + 1))
    sleep 1
  done
  echo "$refused"
}

restore() {
  kubectl apply -f deploy/gitops/application.yaml > /dev/null
  for _ in $(seq 1 60); do kubectl -n $NS get pdb llm-gateway > /dev/null 2>&1 && break; sleep 2; done
  echo "restored: Argo CD auto-sync on, PDB $(kubectl -n $NS get pdb llm-gateway -o jsonpath='{.spec.maxUnavailable}' 2>/dev/null || echo missing) max unavailable"
}

kubectl argo rollouts status llm-gateway -n $NS --timeout 120s > /dev/null
if [ "$MODE" = evict-nopdb ]; then
  trap restore EXIT
  kubectl -n argocd patch application llm-gateway --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}' > /dev/null
  kubectl -n $NS delete pdb llm-gateway > /dev/null
  echo "Argo CD auto-sync paused, PDB deleted"
fi
echo "## Chaos 4 ($MODE): ${RATE} req/s for ${LOAD} s; $(ready_count) of 10 gateway pods ready"
echo "PDB: $(kubectl -n $NS get pdb llm-gateway -o jsonpath='maxUnavailable={.spec.maxUnavailable}' 2>/dev/null || echo none)"

# Ready gateway pods, every second.
(while :; do echo "$(ms) $(ready_count)"; sleep 1; done) > "$OUT/ready.txt" &
RP=$!
start_load "$LOAD"
at 30
pods=$(kubectl -n $NS get pods -l $SEL -o jsonpath='{.items[*].metadata.name}')
case $MODE in
  kill)
    victims=$(echo "$pods" | tr ' ' '\n' | head -5 | tr '\n' ' ')
    # shellcheck disable=SC2086
    kubectl -n $NS delete pod $victims --grace-period=0 --force > /dev/null 2>&1
    mark fault "force-deleted 5 pods: $victims"
    ;;
  *)
    mark fault "eviction of all 10 pods requested"
    evictions=()
    for p in $pods; do
      (echo "$p $(evict "$p")" >> "$OUT/refusals.txt") &
      evictions+=($!)
    done
    wait "${evictions[@]}"
    mark note "all 10 evictions accepted"
    ;;
esac
until [ "$(kubectl -n $NS get pods -l $SEL --no-headers | grep -c .)" = 10 ] && [ "$(ready_count)" = 10 ]; do sleep 1; done
mark recover "10 new pods ready, no old pod left"
finish 30
kill $RP
echo
python3 - "$OUT" <<'EOF'
import sys
d = sys.argv[1]
t0 = int(open(f"{d}/events.txt").readline().split()[0])
fault = next(int(l.split()[0]) for l in open(f"{d}/events.txt") if l.split()[1] == "fault")
rows = [tuple(map(int, l.split())) for l in open(f"{d}/ready.txt") if len(l.split()) == 2]
after = [(ts, n) for ts, n in rows if ts >= fault]
low = min(n for _, n in after)
first_low = next(ts for ts, n in after if n == low)
print(f"ready gateway pods after the fault: lowest {low} (first at fault+{(first_low - fault) / 1000:.0f}s)")
zero = [ts for ts, n in after if n == 0]
if zero:
    print(f"no ready pod for about {len(zero)} s (fault+{(zero[0] - fault) / 1000:.0f}s to fault+{(zero[-1] - fault) / 1000:.0f}s)")
EOF
if [ -s "$OUT/refusals.txt" ]; then
  echo "eviction refusals (HTTP 429 from the PDB) per pod: $(sort -k2 -n "$OUT/refusals.txt" | awk '{printf "%s ", $2}')"
fi
