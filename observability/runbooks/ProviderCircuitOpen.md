# ProviderCircuitOpen

**What it means:** a provider failed 5 times in a row (temporary errors:
5xx, 429, timeouts, connection errors), so the gateway skips it for
`breaker_cooldown` (30 s) and then lets one probe request through. While open,
requests go to the next target of each alias.

**Impact:** usually none for clients when the alias has another target, only
different models answering and possibly different cost. If every target of an
alias is open, clients get 503 `providers_unavailable` (see
`GatewayAvailabilityBudgetBurn.md`).

## Check

1. Grafana, **LLM Gateway / Providers**: circuit breakers, provider error rate,
   failovers / s by alias.
2. What the provider returns:
   ```promql
   sum by (result) (rate(llm_gateway_upstream_requests_total{provider="<provider>"}[5m]))
   ```
   `temporary` = 5xx/429, `timeout` = too slow, `target_unusable` = 401/403/404
   (key or model name wrong: this does not open the breaker).
3. Is it flapping (open, half-open, closed again and again)?
   ```promql
   sum by (to) (increase(llm_gateway_circuit_breaker_transitions_total{provider="<provider>"}[15m]))
   ```
4. The provider's own status page; for a self-hosted model (Ollama), its pods.

## Fix

- **Provider outage:** nothing to do if failover serves; watch cost if the
  fallback model is more expensive. When the cool-down ends the breaker moves
  to half-open by itself (the alert clears) and closes after the next
  successful probe. A backup that gets no traffic can stay half-open (state 1)
  for a long time; that is normal: the next call to it is the probe.
- **429 rate limits from the provider:** the gateway is sending more than your
  provider quota. Raise the quota, lower client limits (`policies`), or add a
  second account or provider to the alias.
- **Timeouts:** check `ttft_timeout` and `timeout` for that provider; a model
  that thinks long needs a higher `ttft_timeout`.
- **Alias with a single target:** add a second target so an outage does not
  reach clients.
