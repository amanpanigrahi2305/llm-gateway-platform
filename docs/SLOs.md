# Service level objectives

Two promises the gateway makes to the apps that use it, how they are measured,
and what happens when they are at risk. The alert rules are in
`deploy/helm/llm-gateway/rules/gateway.rules.yaml` (tested with promtool in
`observability/rules/tests/`); each alert links to a runbook in
`observability/runbooks/`.

## 1. Availability: 99.9% of requests succeed

**SLI:** the share of requests that do **not** end with a 5xx, over 30 days.

```
1 - sum(rate(llm_gateway_requests_total{status=~"5.."}[30d]))
    / sum(rate(llm_gateway_requests_total{status!~"4.."}[30d]))
```

**What counts:**
- **Good:** 2xx, including answers served by a fallback provider after a
  failover, and answers from the cache.
- **Bad:** 5xx: 502 (every target failed), 503 (every breaker open, or the
  limit store down with `fail_closed`), 504 (timeouts). These are the gateway's
  failures as the app sees them, even when the root cause is a provider:
  keeping the app running through provider outages is the gateway's job.
- **Not counted:** 4xx. Bad requests, wrong keys, models the key may not use,
  **rate limits and budget blocks (429)** and clients that hang up (499) are
  decisions about the client, not failures of the service. Counting them would
  let one misbehaving client use up everyone's error budget.

**Error budget:** 0.1% of counted requests, about **43 minutes** of full
outage in 30 days, or 1 failed request in 1,000.

## 2. Latency: the gateway adds at most 50 ms (p95)

**SLI:** the share of successful requests that spend at most 50 ms **in the
gateway itself**, over 30 days. Gateway time is the request duration minus the
time inside provider calls (`llm_gateway_overhead_seconds`): auth, limits
(Redis), routing, retry waits, serialization.

```
sum(rate(llm_gateway_overhead_seconds_bucket{le="0.05"}[30d]))
  / sum(rate(llm_gateway_overhead_seconds_count[30d]))
```

**Objective:** 95% of requests at or under 50 ms (the "p95 < 50 ms" goal,
written as a share of requests so it can have an error budget).

**Why overhead, not total latency:** an LLM answer takes from a few hundred
milliseconds to minutes, depending on the model and the answer length. The
gateway cannot promise that. It can promise not to make it noticeably slower.
Total latency and time to first token are still on the dashboards.

**What this SLO does not see: a slow provider.** Time inside provider calls is
left out on purpose, so a provider that takes 8 s to answer burns no latency
budget (`chaos/02-provider-slow.md`: overhead p95 stayed at 2.5 ms while users
waited 8–10 s). That case is handled by the first-token timeout (the request
fails over, and the breaker opens after 5 timeouts) and alerted by
`ProviderCircuitOpen`. A provider that is slow but still under its
`ttft_timeout` is not alerted yet (open item).

**Error budget:** 5% of successful requests may take longer than 50 ms.

**Measured on kind** (`docs/evidence/phase4-observability.md`, 50 requests/s
against the mock): p95 4.2 ms, p99 9.5 ms: well inside the objective. On the
final Phase 5 code one pod with a 1-CPU limit stays inside it up to about 200
requests/s (p95 9.5 ms, p99 40 ms); at 250 req/s it is CPU-throttled and the
p95 crosses 50 ms. Before the chaos 2 fix (every request streamed from the
provider) the same pod reached about 400 requests/s
(`docs/evidence/phase5-capacity.md`).

## Alerts: multi-window burn rates

A burn rate says how fast the budget is being used: 1x uses exactly the
30-day budget in 30 days; 14.4x uses 2% of it in one hour. Each alert needs a
**long window** (the burn is real, not a blip) and a **short window** (it is
still happening, so the alert stops soon after a fix). The thresholds follow
the Google SRE workbook:

| Alert | Burn rate | Long / short window | Budget used when it fires | Severity |
|---|---|---|---|---|
| ...BudgetBurnFast | 14.4x | 1 h / 5 min | 2% in 1 hour | critical (page) |
| ...BudgetBurnFast | 6x | 6 h / 30 min | 5% in 6 hours | critical (page) |
| ...BudgetBurnSlow | 3x | 1 day / 2 h | 10% in 1 day | warning (ticket) |
| ...BudgetBurnSlow | 1x | 3 days / 6 h | 10% in 3 days | warning (ticket) |

For availability (budget 0.1%) that means paging above 1.44% errors over an
hour; for latency (budget 5%), paging when 72% of requests are over 50 ms for an
hour.

**Why not "error rate > X% for 5 minutes":** a short blip pages someone for
nothing, and a slow steady leak never pages at all while it eats the budget.
The two windows avoid both.

**Tested:** promtool unit tests check that each page condition fires on its own
(a 40-minute burst through the 1 h window; a steady 1% through the 6 h window),
that 0.05% errors and 4xx do not alert, and that 20% slow requests open a ticket
but do not page. Weakening any threshold makes a test fail (checked by mutating
the rules: `docs/evidence/phase5-slo-rules.md`).

**Other alerts** (dependencies, not SLOs): `ProviderCircuitOpen`,
`BudgetNearlyExhausted` (a key at 80% of its budget), `LimitStoreDown`
(Redis), `LedgerWritesFailing` (added after the ledger incident in
`docs/postmortems/`).

## When the budget is used up

- **Availability budget gone:** only fixes and reliability work ship until the
  30-day window recovers; every release goes through the canary with analysis.
- **Latency budget gone:** look at overhead per pod and per release before
  adding features to the request path.
- A budget that is never used is a signal too: the objective may be looser than
  what the apps need, or releases could move faster.
