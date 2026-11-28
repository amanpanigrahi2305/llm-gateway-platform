# LimitStoreDown

**What it means:** at least one gateway pod cannot reach Redis, the store for
rate limits and budgets (`llm_gateway_limit_store_up == 0`).

**Impact depends on `limits.on_store_error`:**
- `fail_open` (default): requests are served **without** rate limits and
  budgets. Spend can go over budget while Redis is down.
- `fail_closed`: requests get 503 `limit_store_unavailable`: an outage for
  clients (the availability alert follows).

After a failed call, each pod leaves Redis alone for 1 s and applies the rule
above without asking it, so only about one request per pod per second waits
for the Redis timeouts; overhead rises a little while Redis hangs (see
`GatewayLatencyBudgetBurn.md` and `chaos/03-redis-down.md`).

## Check

1. Grafana, **LLM Gateway / Providers**: "Limit store (Redis)".
2. Redis itself:
   - kind (dev Redis): `kubectl -n llm-gateway get pods -l app.kubernetes.io/name=llm-gateway-redis`
   - AWS: ElastiCache console, events and CPU/memory of the replication group.
3. From a gateway pod's point of view, the log says when it lost and regained
   Redis (once each, not per request):
   `kubectl -n llm-gateway logs -l app.kubernetes.io/name=llm-gateway | grep -E 'limit store is (down|back)'`
4. Network: a NetworkPolicy or security group change between the gateway and
   Redis (port 6379).

## Fix

- Restore Redis (restart the pod, fail over the ElastiCache group, undo the
  network change). The gateway reconnects by itself; nothing to restart.
- If you run `fail_closed` and Redis will be down for long, switch to
  `fail_open` (a config release) to restore traffic, and accept that limits
  are not enforced until Redis is back.
- After an outage, budgets restart from what Redis still holds; a Redis that
  lost its data restarts budgets from zero (the ledger has the true record).
- With `fail_open`, spend made while Redis was down is **not** added to the
  budgets later (in chaos 3, about half of the run's spend was missing from
  the counter). If a key's budget matters, compare its spend today in the
  ledger with the counter and add the difference by hand:

  ```
  -- Postgres: the key's true spend today (UTC), in USD
  select sum(cost_usd) from usage_records
   where key_id = '<key>' and ts >= date_trunc('day', now(), 'UTC');
  ```
  ```
  # Redis: the counter, in nano-USD (1e-9 USD); add the difference
  GET    gw:usd:day:<key>:<yyyy-mm-dd>
  INCRBY gw:usd:day:<key>:<yyyy-mm-dd> <difference in nano-USD>
  ```
  The monthly counter is `gw:usd:month:<key>:<yyyy-mm>`.
