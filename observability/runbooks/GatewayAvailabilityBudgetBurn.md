# GatewayAvailabilityBudgetBurnFast / GatewayAvailabilityBudgetBurnSlow

**What it means:** server errors (5xx) are using up the availability error
budget. SLO: 99.9% of requests do not fail with a 5xx (4xx are the client's
and are not counted). See `docs/SLOs.md`.

- **Fast (critical, pages):** at this rate 2% of the 30-day budget is gone in
  1 hour (14.4x) or 5% in 6 hours (6x). Act now.
- **Slow (warning, ticket):** 10% of the budget per day (3x) or per 3 days (1x).
  Fix within working hours.

**Impact:** clients get 502, 503 or 504. Which one tells you why:

| Status | error_type in the logs | Usual cause |
|---|---|---|
| 502 | upstream_error | every target of an alias failed |
| 503 | providers_unavailable | every target's circuit breaker is open |
| 503 | limit_store_unavailable | Redis down and `on_store_error: fail_closed` |
| 504 | timeout | providers too slow (total or first-token timeout) |

## Check

1. Grafana, **LLM Gateway / Service health**: "Requests / s by status" shows
   which 5xx and since when. **LLM Gateway / Providers**: provider error rate,
   breaker states.
2. Which status and alias:
   ```promql
   sum by (status, alias) (rate(llm_gateway_requests_total{status=~"5.."}[5m]))
   ```
3. Which provider fails, including failures that failover hid:
   ```promql
   sum by (provider, result) (rate(llm_gateway_upstream_requests_total{result!="ok"}[5m]))
   ```
4. Logs of one failing request (no prompt text is logged):
   `kubectl -n llm-gateway logs -l app.kubernetes.io/name=llm-gateway --since=10m | grep '"status":50'`
   Each line has a `trace_id`: open it in Grafana (Explore, Tempo) to see every
   attempt, retry and breaker skip.
5. Did a release just happen? `kubectl argo rollouts get rollout llm-gateway -n llm-gateway`

## Fix

- **One provider down, others fine:** failover should already cover it. If an
  alias has only that provider, add a second target to the alias (config change
  = a release) or wait for the provider. Check the provider's status page.
- **All targets of an alias down (503 providers_unavailable):** add a target from
  another provider to the alias; breakers retry every `breaker_cooldown`.
- **After a release:** if the canary did not catch it, roll back:
  `git revert` the release commit (Argo CD syncs it), or
  `kubectl argo rollouts abort llm-gateway -n llm-gateway` to stop a rollout in
  progress.
- **limit_store_unavailable:** see `LimitStoreDown.md`; switching to
  `fail_open` restores traffic at once (limits are skipped while Redis is down).

## After

Write down the start, end and cause; if the budget is used up, freeze risky
releases until it recovers (see `docs/SLOs.md`).
