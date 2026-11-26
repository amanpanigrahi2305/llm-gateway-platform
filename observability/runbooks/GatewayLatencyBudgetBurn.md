# GatewayLatencyBudgetBurnFast / GatewayLatencyBudgetBurnSlow

**What it means:** too many requests spend more than 50 ms **in the gateway
itself**. SLO: 95% of successful requests have at most 50 ms of overhead
(`llm_gateway_overhead_seconds` = request time minus time inside provider
calls). Slow providers do not trigger this alert; a slow gateway does.

- **Fast (critical):** 72% of requests over 50 ms for 1 h, or 30% for 6 h.
- **Slow (warning):** 15% for a day, or 5% for 3 days.

**Impact:** every request is slower by the extra overhead, on top of the model.

## Check

1. Grafana, **LLM Gateway / Service health**: "Gateway overhead" p50/p95/p99,
   "In-flight requests by pod", pods reporting.
2. Overhead per pod (one bad pod or all?):
   ```promql
   histogram_quantile(0.95, sum by (le, pod) (rate(llm_gateway_overhead_seconds_bucket[5m])))
   ```
3. CPU saturation (the HPA target is 70% of the request; the limit is 1 core):
   ```promql
   sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="llm-gateway",container="gateway"}[5m]))
   ```
   `kubectl -n llm-gateway get hpa` (with autoscaling on).
4. Redis latency: each request calls Redis for limits (200 ms timeout). If Redis
   is slow or unreachable, overhead rises before `LimitStoreDown` fires.
   ```promql
   min(llm_gateway_limit_store_up)
   ```
5. Retries: backoff waits count as overhead.
   ```promql
   sum(rate(llm_gateway_upstream_attempts_total[5m])) / sum(rate(llm_gateway_requests_total[5m]))
   ```
   Well above 1 means many retries.

## Fix

- **CPU-bound pods:** scale out (raise `autoscaling.maxReplicas` or
  `replicaCount`); check that load is spread (`max_connection_age` on).
- **Slow Redis:** see `LimitStoreDown.md`.
- **Many retries:** a provider returns temporary errors; its breaker opens after
  5 in a row. Lower `max_attempts` for that alias's providers if needed.
- **After a release:** compare overhead of the canary and stable revisions
  (`rollouts_pod_template_hash` label); roll back with `git revert`.
