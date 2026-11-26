# Phase 4 evidence: metrics, dashboards and traces on kind

Raw output of `docs/evidence/phase4-observability.sh` (2026-11-26 18:38 UTC,
commit 377079c, synced by Argo CD from the in-cluster git server). The cluster
was rebuilt from scratch for this phase: `make kind-down`, `make kind-up`
(145 s), `make gitops-up` with the monitoring stack (899 s, mostly image
pulls). Only the mock providers are used.

## Results

| Check | Result |
|---|---|
| Prometheus scrapes the gateway | 10 of 10 pods up |
| Dashboards | all 34 panel queries return data (cost 9/9, service health 17/17, providers 8/8); Grafana loaded the 3 dashboards and the Prometheus and Tempo data sources |
| Load during a 15 s mock-a outage (k6, 50 requests/s, 90 s) | 4,500 requests, **0 failed**, p95 111.4 ms |
| Failures hidden by failover, still visible | mock-a: ~56 failed calls (`upstream_requests_total{result="temporary"}`), 1,637 failovers, each pod's breaker open -> half-open -> closed |
| Gateway overhead (duration minus time in provider calls) | **p95 4.2 ms, p99 9.5 ms** |
| Response cache, 30 identical temperature-0 requests | 20 hits, 10 misses: one miss per replica (the cache is per pod) |
| One request with a known traceparent | in Tempo as `chat fast` (server, 103.4 ms) with child `chat mock-1` (client, 101.8 ms) and gen_ai.* attributes; the prompt text is **not** in the trace; the pod's log line carries the same trace_id |
| Usage ledger | last 10 min: 0 failed, 0 dropped; 4,571 rows in Postgres |

## Found by these runs (and fixed)

1. **Every ledger write failed after an Argo CD sync** (fixed in f03e128).
   The first measurements showed `llm_gateway_ledger_records_total{result="failed"}`
   = 3838 and `written` = 0; Postgres logged `password authentication failed
   for user "gateway"` from the second a sync happened. The dev Postgres
   Secret was rendered with `stringData`; the Application ignores `/data` on
   it (Argo CD renders offline, so the random password is new on every
   render), which kept the diff "Synced" but did not stop the apply from
   sending the new password. Rendered as `data`, the ignore covers the apply.
   Check after the fix: the password's SHA-256 fingerprint stayed
   `c195c2775cff` across two syncs; 20 of 20 test requests were written.
2. **Dashboard panels showed "No data" instead of 0** when nothing failed or
   nothing was refused (fixed in cf2b448 with `or vector(0)`).
3. **The first evidence run started during a canary rollout**: the script
   waited for the Rollout phase "Healthy", which was still true before the
   canary began. The runs now wait with `kubectl argo rollouts status`.

Section D's `failed=3839` is a counter since pod start; those failures are
from before fix 1 and the Postgres restart. Section H shows the window after.

## Raw output

```
started: 2026-11-26 18:38 UTC  commit 377079c (pushed to the in-cluster git server; Argo CD synced it)
## A. What runs
  alertmanager-monitoring-kube-prometheus-alertmanager-0 2/2 Running
  monitoring-grafana-655b6b758c-xgvpf 3/3 Running
  monitoring-kube-prometheus-operator-7465fdcc58-wkf84 1/1 Running
  monitoring-kube-state-metrics-599b97c458-shv7f 1/1 Running
  monitoring-prometheus-node-exporter-mlpvh 1/1 Running
  monitoring-prometheus-node-exporter-msfr5 1/1 Running
  monitoring-prometheus-node-exporter-z68wk 1/1 Running
  otel-collector-84fd544db8-wnrrl 1/1 Running
  prometheus-monitoring-kube-prometheus-prometheus-0 2/2 Running
  tempo-0 1/1 Running
  argocd app: Synced Healthy
  gateway pods ready: 10

## B. Traffic: 50 requests/s for 90 s, 20 streams, 30 cacheable requests, mock-a down from second 30 to 45
  cacheable requests (temperature 0):      20 hit      10 miss 
  t~30s mock-a outage on
  t~45s mock-a outage off
  k6: 4500 requests, 0 failed, p95 111.4 ms

## C. Prometheus scrapes every gateway pod
  targets up: {} 10
  targets total: {} 10

## D. Selected measurements (PromQL over the test window)
  sum by (status) (increase(llm_gateway_requests_total[3m]))
      -> {status=200} 4852
  sum by (provider, result) (increase(llm_gateway_upstream_requests_total[3m]))
      -> {provider=mock-a,result=ok} 3212; {provider=mock-a,result=timeout} 0; {provider=mock-a,result=temporary} 55.66; {provider=mock-b,result=ok} 1637
  sum(increase(llm_gateway_failovers_total[3m]))
      -> {} 1637
  sum by (provider, to) (increase(llm_gateway_circuit_breaker_transitions_total[3m]))
      -> {provider=mock-a,to=open} 10.7; {provider=mock-a,to=closed} 10.7; {provider=mock-a,to=half_open} 10.7
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_request_duration_seconds_bucket[3m])))
      -> {} 0.2425
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[3m])))
      -> {} 0.004208
  histogram_quantile(0.99, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[3m])))
      -> {} 0.009503
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_time_to_first_token_seconds_bucket[3m])))
      -> {} 0.2282
  sum by (direction) (increase(llm_gateway_tokens_total[3m]))
      -> {direction=input} 1.458e+04; {direction=output} 2.424e+04
  sum(increase(llm_gateway_cost_usd_total[3m]))
      -> {} 0.06362
  min(llm_gateway_limit_store_up)
      -> {} 1
  sum by (result) (llm_gateway_ledger_records_total)
      -> {result=dropped} 0; {result=failed} 3839; {result=written} 4570

## E. Every dashboard panel query returns data
  LLM Gateway / Cost: 9 of 9 queries return data
  LLM Gateway / Service health: 17 of 17 queries return data
  LLM Gateway / Providers: 8 of 8 queries return data

## F. Grafana loaded the dashboards and both data sources
  dashboard: LLM Gateway / Cost
  dashboard: LLM Gateway / Providers
  dashboard: LLM Gateway / Service health
  data source: Alertmanager (alertmanager)
  data source: Prometheus (prometheus)
  data source: Tempo (tempo)

## G. One traced request, end to end
  request with traceparent 00-28a5ef21710c63912c2bb6044c2ee790-...: 200
  Tempo has the trace: 2 spans
    llm-gateway | chat fast | server | 103.4 ms | {'gen_ai.operation.name': 'chat', 'http.response.status_code': '200', 'gen_ai.request.model': 'fast', 'llm_gateway.attempts': '1', 'llm_gateway.failovers': '0', 'gen_ai.provider.name': 'mock-a', 'gen_ai.response.model': 'mock-1', 'gen_ai.usage.input_tokens': '6', 'gen_ai.usage.output_tokens': '5'}
    llm-gateway | chat mock-1 | client | 101.8 ms | {'gen_ai.operation.name': 'chat', 'gen_ai.provider.name': 'mock-a', 'gen_ai.request.model': 'mock-1', 'llm_gateway.attempt': '1'}
  prompt text in the trace: not found
  log line in pod/llm-gateway-6895ff9498-wbkfq:
    {'msg': 'request', 'trace_id': '28a5ef21710c63912c2bb6044c2ee790', 'span_id': 'f618a848da6021d0', 'alias': 'fast', 'provider': 'mock-a', 'status': 200, 'latency_ms': 105, 'upstream_ms': 101}
## H. Ledger after the Postgres fix
  sum by (result) (increase(llm_gateway_ledger_records_total[10m])) -> dropped=0; failed=0; written=4638
  rows in usage_records: 4571
  (failed=3839 in section D is a counter since pod start: those failures happened before the fix and the Postgres restart)
```
