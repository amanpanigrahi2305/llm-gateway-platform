#!/usr/bin/env bash
# Phase 4 evidence: metrics, dashboards and traces on the local kind cluster.
# Needs: make kind-up && make gitops-up (monitoring + the gateway via Argo CD).
# Uses only the mock providers. Port-forwards are opened and closed here.
set -u
cd "$(dirname "$0")/../.." || exit 1
NS=llm-gateway
OBS=observability
KEY=sk-gw-local-demo-only
GW=http://127.0.0.1:8088
OUT=${OUT:-/tmp/phase4}
rm -rf "$OUT"; mkdir -p "$OUT"
PIDS=()
cleanup() { for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; curl -s -X POST http://127.0.0.1:9190/admin/reset >/dev/null; }
trap cleanup EXIT
pf() { kubectl -n "$1" port-forward "svc/$2" "$3" >/dev/null 2>&1 & PIDS+=($!); }
pf $OBS monitoring-kube-prometheus-prometheus 19090:9090
pf $OBS monitoring-grafana 13000:80
pf $OBS tempo 13200:3200
sleep 3
PROM=http://127.0.0.1:19090
promq() { curl -s "$PROM/api/v1/query" --data-urlencode "query=$1"; }
cat > "$OUT/value.py" <<'EOF'
import json, sys
out = []
for x in json.load(sys.stdin)["data"]["result"]:
    labels = ",".join(f"{k}={v}" for k, v in sorted(x["metric"].items()))
    out.append(f"{{{labels}}} {float(x['value'][1]):.4g}")
print("; ".join(out) or "no data")
EOF
value() { python3 "$OUT/value.py"; }

echo "## A. What runs"
kubectl -n $OBS get pods --no-headers | awk '{print "  " $1, $2, $3}'
echo "  argocd app: $(kubectl -n argocd get application llm-gateway -o jsonpath='{.status.sync.status} {.status.health.status}')"
echo "  gateway pods ready: $(kubectl -n $NS get rollout llm-gateway -o jsonpath='{.status.readyReplicas}')"

echo
echo "## B. Traffic: 50 requests/s for 90 s, 20 streams, 30 cacheable requests, mock-a down from second 30 to 45"
cache_codes=""
for i in $(seq 1 30); do
  cache_codes+=$(curl -s -o /dev/null -D - -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"model":"fast","temperature":0,"messages":[{"role":"user","content":"same question"}],"max_tokens":5}' \
    "$GW/v1/chat/completions" | grep -i '^x-gateway-cache:' | awk '{print $2}' | tr -d '\r')" "
done
echo "  cacheable requests (temperature 0): $(echo $cache_codes | tr ' ' '\n' | sort | uniq -c | tr '\n' ' ')"
k6 run -q --summary-export "$OUT/k6.json" -e GATEWAY_URL=$GW -e GATEWAY_KEY=$KEY -e RATE=50 -e DURATION=90s \
  loadtest/steady.js > "$OUT/k6.txt" 2>&1 & K6=$!
for i in $(seq 1 20); do
  curl -sN -o /dev/null -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"model":"fast","stream":true,"messages":[{"role":"user","content":"stream please"}],"max_tokens":5}' "$GW/v1/chat/completions"
done
sleep 25
curl -s -X PATCH -d '{"outage":true}' http://127.0.0.1:9190/admin/settings >/dev/null; echo "  t~30s mock-a outage on"
sleep 15
curl -s -X POST http://127.0.0.1:9190/admin/reset >/dev/null; echo "  t~45s mock-a outage off"
wait $K6
python3 - "$OUT/k6.json" <<'EOF'
import json, sys
m = json.load(open(sys.argv[1]))["metrics"]
n = m["http_reqs"]["count"]; f = m["http_req_failed"].get("passes", 0)
print(f"  k6: {n} requests, {f} failed, p95 {m['http_req_duration']['p(95)']:.1f} ms")
EOF
sleep 35   # two scrapes after the load, so rates and counters include it

echo
echo "## C. Prometheus scrapes every gateway pod"
echo "  targets up: $(promq 'sum(up{service="llm-gateway-metrics"})' | value)"
echo "  targets total: $(promq 'count(up{service="llm-gateway-metrics"})' | value)"

echo
echo "## D. Selected measurements (PromQL over the test window)"
W=3m
for q in \
  "sum by (status) (increase(llm_gateway_requests_total[$W]))" \
  "sum by (provider, result) (increase(llm_gateway_upstream_requests_total[$W]))" \
  "sum(increase(llm_gateway_failovers_total[$W]))" \
  "sum by (provider, to) (increase(llm_gateway_circuit_breaker_transitions_total[$W]))" \
  "histogram_quantile(0.95, sum by (le) (rate(llm_gateway_request_duration_seconds_bucket[$W])))" \
  "histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[$W])))" \
  "histogram_quantile(0.99, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[$W])))" \
  "histogram_quantile(0.95, sum by (le) (rate(llm_gateway_time_to_first_token_seconds_bucket[$W])))" \
  "sum by (direction) (increase(llm_gateway_tokens_total[$W]))" \
  "sum(increase(llm_gateway_cost_usd_total[$W]))" \
  "min(llm_gateway_limit_store_up)" \
  "sum by (result) (llm_gateway_ledger_records_total)"; do
  echo "  $q"
  echo "      -> $(promq "$q" | value)"
done

echo
echo "## E. Every dashboard panel query returns data"
python3 - <<'EOF'
import json, pathlib, urllib.parse, urllib.request
prom = "http://127.0.0.1:19090/api/v1/query?query="
for f in sorted(pathlib.Path("deploy/helm/llm-gateway/dashboards").glob("*.json")):
    d = json.loads(f.read_text())
    ok = total = 0
    empty = []
    for p in d["panels"]:
        for t in p["targets"]:
            total += 1
            q = t["expr"].replace("$__rate_interval", "3m")
            r = json.load(urllib.request.urlopen(prom + urllib.parse.quote(q)))
            if r["status"] == "success" and r["data"]["result"]:
                ok += 1
            else:
                empty.append(p["title"])
    print(f"  {d['title']}: {ok} of {total} queries return data" + (f"; empty: {', '.join(empty)}" if empty else ""))
EOF

echo
echo "## F. Grafana loaded the dashboards and both data sources"
GU=$(kubectl -n $OBS get secret grafana-admin -o jsonpath='{.data.admin-user}' | base64 -d)
GPW=$(kubectl -n $OBS get secret grafana-admin -o jsonpath='{.data.admin-password}' | base64 -d)
curl -s -u "$GU:$GPW" "http://127.0.0.1:13000/api/search?tag=llm-gateway" | python3 -c 'import json,sys; [print("  dashboard:", d["title"]) for d in json.load(sys.stdin)]'
curl -s -u "$GU:$GPW" "http://127.0.0.1:13000/api/datasources" | python3 -c 'import json,sys; [print("  data source:", d["name"], "(" + d["type"] + ")") for d in json.load(sys.stdin)]'

echo
echo "## G. One traced request, end to end"
TID=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
curl -s -o /dev/null -w "  request with traceparent 00-$TID-...: %{http_code}\n" -H "traceparent: 00-$TID-00f067aa0ba902b7-01" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"fast","messages":[{"role":"user","content":"my private prompt text"}],"max_tokens":5}' "$GW/v1/chat/completions"
for _ in $(seq 1 30); do
  curl -sf "http://127.0.0.1:13200/api/traces/$TID" -o "$OUT/trace.json" && break; sleep 2
done
python3 - "$OUT/trace.json" <<'EOF'
import json, sys
t = json.load(open(sys.argv[1]))
spans = []
for b in t.get("batches", t.get("resourceSpans", [])):
    svc = next((a["value"].get("stringValue") for a in b["resource"]["attributes"] if a["key"] == "service.name"), "?")
    for ss in b.get("scopeSpans", b.get("instrumentationLibrarySpans", [])):
        for s in ss["spans"]:
            spans.append((svc, s))
print(f"  Tempo has the trace: {len(spans)} spans")
for svc, s in sorted(spans, key=lambda x: int(x[1]["startTimeUnixNano"])):
    ms = (int(s["endTimeUnixNano"]) - int(s["startTimeUnixNano"])) / 1e6
    attrs = {a["key"]: list(a["value"].values())[0] for a in s.get("attributes", [])}
    keep = {k: v for k, v in attrs.items() if k.startswith(("gen_ai.", "http.response", "error.", "llm_gateway.attempt", "llm_gateway.failovers"))}
    kind = s.get("kind", "").replace("SPAN_KIND_", "").lower()
    print(f"    {svc} | {s['name']} | {kind} | {ms:.1f} ms | {keep}")
raw = json.dumps(t)
print("  prompt text in the trace:", "FOUND (bad)" if "private prompt" in raw else "not found")
EOF
for p in $(kubectl -n $NS get pods -l app.kubernetes.io/name=llm-gateway -o name); do
  line=$(kubectl -n $NS logs "$p" --since=2m 2>/dev/null | grep "\"trace_id\":\"$TID\"" | head -1)
  [ -n "$line" ] && { echo "  log line in $p:"; echo "$line" | python3 -c 'import json,sys; d=json.load(sys.stdin); print("   ", {k: d[k] for k in ("msg","trace_id","span_id","alias","provider","status","latency_ms","upstream_ms") if k in d})'; break; }
done
