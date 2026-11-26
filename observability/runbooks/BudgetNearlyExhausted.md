# BudgetNearlyExhausted

**What it means:** a client key has spent 80% of its daily or monthly USD
budget (estimated from the price table). At 100% its requests get 429
`budget_exceeded` until the budget resets (00:00 UTC, or the 1st of the month).

**Impact:** none yet. Soon: that key's app stops getting answers.

## Check

1. Grafana, **LLM Gateway / Cost**: "Budget used", "USD / hour by key",
   "Top spenders".
2. Spend rate of the key and when it will hit the budget:
   ```promql
   sum by (model) (rate(llm_gateway_cost_usd_total{key_id="<key>"}[1h])) * 3600
   ```
3. Is it expected? A batch job, a new feature, or a loop calling the model
   again and again (many identical requests: check the request rate).
   ```promql
   sum(rate(llm_gateway_requests_total{status="200"}[5m])) by (alias)
   ```

## Fix

- **Expected growth:** raise the key's policy (`daily_usd` / `monthly_usd`) in
  the config. This is a release (git commit); the new limit applies to the
  current window at once.
- **Runaway client:** tell the owner (`owner` and `team` are in the usage
  records); lower the key's request rate, or let the budget stop it.
- **Wrong cost:** check the price table (`prices`) for the models in use;
  prices are estimates and may be out of date.
