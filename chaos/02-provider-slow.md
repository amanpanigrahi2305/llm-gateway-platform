# Chaos 2: slow primary provider

Script: `chaos/02-provider-slow.sh`, run twice on 2026-11-26 (kind, Argo CD
release, 10 gateway pods, mock providers only): first on `gitops-1` (code of
886c4ee), then on `gitops-4` with the fix (b88d767).

## Hypothesis

mock-a starts sending its answer only after 8 s; its `ttft_timeout` is 5 s
(`deploy/kind/values.yaml`). Each try on mock-a is cancelled after 5 s and
the request fails over to mock-b, so **no request fails** and the slow ones
take about 5–10 s. After 5 timeouts in a row each pod's breaker opens, and
from then on requests skip mock-a and are fast again. `ProviderCircuitOpen`
fires.

## Method

- k6 `loadtest/steady.js`, 100 normal (non-streaming) requests/s from the host
  through the NodePort, for 330 s.
- At t=32 s: `PATCH /admin/settings {"ttft_ms": 8000}` on mock-a. Back to
  normal (`POST /admin/reset`) about 190 s later.
- Alerts, breaker changes and counters as in chaos 1.

## Result, first run (before the fix): the hypothesis was wrong

| | before | during | after |
|---|---|---|---|
| requests | 2,690 | 17,015 | 12,516 |
| failed | 0 | 0 | 0 |
| p50 / p95 / p99 | 106 ms / 143 ms / 719 ms | **8.06 s / 10.29 s / 10.29 s** | 106 / 108 / 139 ms |

- **Every request during the fault waited for mock-a** (8.06 s, or 10.26 s
  when it also hit the laptop's periodic ~2.3 s delay; see chaos 1). Nothing
  timed out: `upstream_requests_total` shows 33,220 ok calls to mock-a, 0
  timeouts, 0 calls to mock-b.
- **No breaker opened and no alert fired.** The latency SLO measures gateway
  overhead only (p95 2.5 ms here), and `ProviderCircuitOpen` needs a breaker
  to open. Users waited 80 times longer for 3 minutes and nothing said so.
- **Why:** the first-token timer ran only for streaming requests. A normal
  request had just the provider's total timeout, 5 minutes by default. A
  provider that hangs would have held every normal request for 5 minutes.

## Fix

b88d767 `fix(router): first-token timeout for normal requests too`:

- The router now calls the provider in streaming mode for normal requests
  too and joins the chunks into one answer. The same first-token timer covers
  every request. The client still gets one JSON answer; it has seen nothing
  before the answer is complete, so a failed try can always be retried or
  failed over.
- A first-token timeout now moves to the next target at once, instead of a
  second 5 s wait on the same slow provider. It still counts as a breaker
  failure.
- Unit tests: a hanging provider gives up after the timeout and the backup
  answers in one try; chunks are joined; a try that fails after some chunks
  is retried.

Released to kind as `gitops-4` (932ef2b) through Argo CD: canary 10% → check →
50% → check → 100% in 98 s, both checks passed.

## Result, second run (with the fix)

| | before | during | after |
|---|---|---|---|
| requests | 2,794 | 17,598 | 12,397 |
| failed | 0 | 0 | 0 |
| p50 / p95 / p99 | 99 ms / 107 ms / 208 ms | **99 ms / 130 ms / 5.10 s** | 99 / 103 / 115 ms |

- **Requests over 1 s: 497** (17,083 in the first run). They are the requests
  in flight during the first 5 s (they wait for the timeout, then mock-b
  answers: ~5.1 s), plus one probe per pod every ~32 s.
- **All 10 breakers opened at fault+5.2 s to fault+5.9 s**, right after the
  first timeouts. 79 mock-a calls timed out in total; 20,560 requests were
  served by mock-b.
- **Recovery:** mock-a was back at fault+191 s; the breakers closed at
  fault+226.2 s to fault+226.8 s, on the next probe (35 s later).
- **Alert:** `ProviderCircuitOpen{provider=mock-a}` pending at fault+25 s,
  **firing at fault+94 s**, gone at fault+272 s.
- No failed request in either run; the availability SLO did not move.
- Normal requests were also ~6 ms faster at p50 outside the fault (99 ms;
  105–106 ms in every run on `gitops-1`). Not investigated; the capacity test
  is run again on the new code (`docs/evidence/phase5-capacity.md`).

The Prometheus counter `circuit_breaker_transitions_total` shows 50 opens and
0 closes over the run, while the logs show 60 and 10: `increase()` cannot see
the first increment of a series that did not exist before (each pod's
`to="closed"` series was created by its first close). The log lines are the
count to trust here.

## What is still not covered

A provider that is slow but under `ttft_timeout` (say a 4 s first token
against a 5 s limit) still makes every request slow without an alert: the
latency SLO measures the gateway's own overhead on purpose
(`docs/SLOs.md`). The dashboards show provider latency. A ticket alert on
provider time to first token is an open item.

<details><summary>Raw output, first run (gitops-1, before the fix)</summary>

```
## Chaos 2: slow primary provider (100 req/s for 330 s)
  [t=32s] fault: mock-a first token after 8 s (timeout 5 s)
  [t=221s] recover: mock-a back to normal speed
## Result (32,221 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 32 | 2,690 | 0 (0.00%) | - | 106 ms | 143 ms | 719 ms | 8.06 s |
| during | 189 | 17,015 | 0 (0.00%) | - | 8.06 s | 10.29 s | 10.29 s | 10.49 s |
| after | 136 | 12,516 | 0 (0.00%) | - | 106 ms | 108 ms | 139 ms | 2.34 s |

no failed requests after the fault started
requests over 1 s: 17,083, started from fault+0.0s to fault+320.3s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 180 | 0 | 371 ms | 713 ms | 828 ms |  |
| 5 | 500 | 0 | 107 ms | 113 ms | 130 ms |  |
| 10 | 500 | 0 | 106 ms | 118 ms | 141 ms |  |
| 15 | 500 | 0 | 106 ms | 108 ms | 160 ms |  |
| 20 | 500 | 0 | 106 ms | 108 ms | 185 ms |  |
| 25 | 443 | 0 | 106 ms | 112 ms | 2.32 s |  |
| 30 | 250 | 0 | 8.06 s | 8.09 s | 8.14 s | fault: mock-a first token after 8 s (timeout 5 s) |
| 35 | 227 | 0 | 8.06 s | 8.08 s | 8.20 s |  |
| 40 | 388 | 0 | 8.06 s | 8.06 s | 8.12 s |  |
| 45 | 395 | 0 | 8.06 s | 8.06 s | 8.10 s |  |
| 50 | 430 | 0 | 8.06 s | 10.26 s | 10.29 s |  |
| 55 | 464 | 0 | 10.26 s | 10.26 s | 10.34 s |  |
| 60 | 260 | 0 | 10.26 s | 10.26 s | 10.29 s |  |
| 65 | 481 | 0 | 8.06 s | 8.06 s | 8.09 s |  |
| 70 | 482 | 0 | 8.06 s | 8.06 s | 8.10 s |  |
| 75 | 493 | 0 | 8.06 s | 8.06 s | 8.08 s |  |
| 80 | 494 | 0 | 8.06 s | 8.06 s | 8.31 s |  |
| 85 | 495 | 0 | 10.25 s | 10.30 s | 10.48 s |  |
| 90 | 394 | 0 | 10.25 s | 10.26 s | 10.26 s |  |
| 95 | 372 | 0 | 8.06 s | 8.07 s | 8.13 s |  |
| 100 | 500 | 0 | 8.06 s | 8.06 s | 8.10 s |  |
| 105 | 500 | 0 | 8.06 s | 8.06 s | 8.07 s |  |
| 110 | 500 | 0 | 8.06 s | 8.06 s | 8.08 s |  |
| 115 | 500 | 0 | 8.06 s | 10.29 s | 10.30 s |  |
| 120 | 500 | 0 | 10.29 s | 10.29 s | 10.31 s |  |
| 125 | 276 | 0 | 8.06 s | 10.29 s | 10.29 s |  |
| 130 | 500 | 0 | 8.06 s | 8.06 s | 8.07 s |  |
| 135 | 500 | 0 | 8.06 s | 8.06 s | 8.07 s |  |
| 140 | 500 | 0 | 8.06 s | 8.09 s | 8.34 s |  |
| 145 | 500 | 0 | 8.06 s | 8.06 s | 8.09 s |  |
| 150 | 493 | 0 | 10.27 s | 10.30 s | 10.49 s |  |
| 155 | 350 | 0 | 10.27 s | 10.28 s | 10.30 s |  |
| 160 | 427 | 0 | 8.06 s | 8.07 s | 8.11 s |  |
| 165 | 500 | 0 | 8.06 s | 8.06 s | 8.12 s |  |
| 170 | 500 | 0 | 8.06 s | 8.07 s | 8.12 s |  |
| 175 | 500 | 0 | 8.06 s | 8.06 s | 8.10 s |  |
| 180 | 500 | 0 | 8.09 s | 10.25 s | 10.25 s |  |
| 185 | 500 | 0 | 10.25 s | 10.25 s | 10.26 s |  |
| 190 | 281 | 0 | 8.06 s | 10.25 s | 10.25 s |  |
| 195 | 500 | 0 | 8.06 s | 8.06 s | 8.07 s |  |
| 200 | 500 | 0 | 8.06 s | 8.06 s | 8.07 s |  |
| 205 | 500 | 0 | 8.06 s | 8.06 s | 8.08 s |  |
| 210 | 500 | 0 | 8.06 s | 8.07 s | 10.24 s |  |
| 215 | 500 | 0 | 10.24 s | 10.24 s | 10.26 s |  |
| 220 | 289 | 0 | 978 ms | 10.24 s | 10.24 s | recover: mock-a back to normal speed |
| 225 | 493 | 0 | 105 ms | 107 ms | 123 ms |  |
| 230 | 500 | 0 | 106 ms | 112 ms | 172 ms |  |
| 235 | 500 | 0 | 106 ms | 108 ms | 145 ms |  |
| 240 | 500 | 0 | 106 ms | 107 ms | 125 ms |  |
| 245 | 500 | 0 | 105 ms | 107 ms | 114 ms |  |
| 250 | 499 | 0 | 106 ms | 109 ms | 2.34 s |  |
| 255 | 278 | 0 | 106 ms | 108 ms | 1.42 s |  |
| 260 | 499 | 0 | 106 ms | 108 ms | 149 ms |  |
| 265 | 500 | 0 | 105 ms | 107 ms | 113 ms |  |
| 270 | 500 | 0 | 106 ms | 107 ms | 119 ms |  |
| 275 | 500 | 0 | 105 ms | 107 ms | 112 ms |  |
| 280 | 500 | 0 | 105 ms | 107 ms | 119 ms |  |
| 285 | 280 | 0 | 105 ms | 1.00 s | 2.31 s |  |
| 290 | 500 | 0 | 105 ms | 108 ms | 118 ms |  |
| 295 | 500 | 0 | 106 ms | 107 ms | 114 ms |  |
| 300 | 500 | 0 | 106 ms | 129 ms | 210 ms |  |
| 305 | 500 | 0 | 106 ms | 108 ms | 120 ms |  |
| 310 | 500 | 0 | 106 ms | 110 ms | 150 ms |  |
| 315 | 445 | 0 | 106 ms | 109 ms | 2.29 s |  |
| 320 | 336 | 0 | 105 ms | 112 ms | 1.42 s |  |
| 325 | 500 | 0 | 106 ms | 108 ms | 126 ms |  |
| 330 | 500 | 0 | 105 ms | 107 ms | 130 ms |  |
| 335 | 500 | 0 | 106 ms | 114 ms | 133 ms |  |
| 340 | 500 | 0 | 106 ms | 108 ms | 119 ms |  |
| 345 | 500 | 0 | 106 ms | 108 ms | 127 ms |  |
| 350 | 283 | 0 | 106 ms | 974 ms | 2.28 s |  |
| 355 | 244 | 0 | 106 ms | 107 ms | 109 ms |  |

### Alerts (polled every 10 s)

no gateway alert went pending or fired

### Breaker changes in the gateway logs

### Gateway metrics over the test (Prometheus)
  sum by (provider, result) (round(increase(llm_gateway_upstream_requests_total[508s])))
    = {provider=mock-a,result=ok} 3.322e+04; {provider=mock-a,result=timeout} 0; {provider=mock-a,result=temporary} 0; {provider=mock-b,result=ok} 0
  sum by (provider, to) (round(increase(llm_gateway_circuit_breaker_transitions_total[508s])))
    = {provider=mock-a,to=open} 0; {provider=mock-a,to=closed} 0; {provider=mock-a,to=half_open} 0
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[508s])))
    = {} 0.002489
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[508s])
    = {} 0.02107
```
</details>

<details><summary>Raw output, second run (gitops-4, with the fix)</summary>

```
## Chaos 2: slow primary provider (100 req/s for 330 s)
  [t=32s] fault: mock-a first token after 8 s (timeout 5 s)
  [t=223s] recover: mock-a back to normal speed
## Result (32,789 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 32 | 2,794 | 0 (0.00%) | - | 99 ms | 107 ms | 208 ms | 2.33 s |
| during | 191 | 17,598 | 0 (0.00%) | - | 99 ms | 130 ms | 5.10 s | 7.26 s |
| after | 133 | 12,397 | 0 (0.00%) | - | 99 ms | 103 ms | 115 ms | 2.26 s |

no failed requests after the fault started
requests over 1 s: 497, started from fault+0.0s to fault+315.7s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 285 | 0 | 100 ms | 185 ms | 271 ms |  |
| 5 | 500 | 0 | 99 ms | 105 ms | 142 ms |  |
| 10 | 500 | 0 | 99 ms | 104 ms | 159 ms |  |
| 15 | 500 | 0 | 99 ms | 102 ms | 110 ms |  |
| 20 | 500 | 0 | 99 ms | 102 ms | 1.05 s |  |
| 25 | 277 | 0 | 98 ms | 101 ms | 2.33 s |  |
| 30 | 416 | 0 | 100 ms | 5.11 s | 5.18 s | fault: mock-a first token after 8 s (timeout 5 s) |
| 35 | 372 | 0 | 102 ms | 5.10 s | 5.11 s |  |
| 40 | 500 | 0 | 98 ms | 102 ms | 108 ms |  |
| 45 | 500 | 0 | 98 ms | 100 ms | 111 ms |  |
| 50 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 55 | 283 | 0 | 99 ms | 987 ms | 2.27 s |  |
| 60 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 65 | 500 | 0 | 99 ms | 101 ms | 5.10 s |  |
| 70 | 500 | 0 | 99 ms | 107 ms | 5.10 s |  |
| 75 | 500 | 0 | 99 ms | 107 ms | 120 ms |  |
| 80 | 500 | 0 | 98 ms | 102 ms | 124 ms |  |
| 85 | 442 | 0 | 98 ms | 101 ms | 997 ms |  |
| 90 | 340 | 0 | 99 ms | 109 ms | 1.38 s |  |
| 95 | 500 | 0 | 98 ms | 101 ms | 115 ms |  |
| 100 | 500 | 0 | 99 ms | 134 ms | 292 ms |  |
| 105 | 500 | 0 | 119 ms | 327 ms | 5.24 s |  |
| 110 | 500 | 0 | 104 ms | 135 ms | 195 ms |  |
| 115 | 500 | 0 | 103 ms | 137 ms | 182 ms |  |
| 120 | 278 | 0 | 101 ms | 1.06 s | 1.43 s |  |
| 125 | 500 | 0 | 100 ms | 107 ms | 126 ms |  |
| 130 | 500 | 0 | 99 ms | 105 ms | 168 ms |  |
| 135 | 500 | 0 | 99 ms | 103 ms | 109 ms |  |
| 140 | 500 | 0 | 99 ms | 103 ms | 5.10 s |  |
| 145 | 500 | 0 | 99 ms | 103 ms | 5.10 s |  |
| 150 | 399 | 0 | 99 ms | 104 ms | 2.26 s |  |
| 155 | 385 | 0 | 99 ms | 101 ms | 106 ms |  |
| 160 | 499 | 0 | 98 ms | 101 ms | 103 ms |  |
| 165 | 500 | 0 | 98 ms | 101 ms | 108 ms |  |
| 170 | 500 | 0 | 98 ms | 101 ms | 106 ms |  |
| 175 | 500 | 0 | 98 ms | 100 ms | 104 ms |  |
| 180 | 500 | 0 | 99 ms | 102 ms | 7.26 s |  |
| 185 | 285 | 0 | 99 ms | 981 ms | 2.26 s |  |
| 190 | 500 | 0 | 99 ms | 102 ms | 109 ms |  |
| 195 | 500 | 0 | 100 ms | 125 ms | 169 ms |  |
| 200 | 500 | 0 | 99 ms | 104 ms | 113 ms |  |
| 205 | 500 | 0 | 100 ms | 108 ms | 144 ms |  |
| 210 | 500 | 0 | 99 ms | 109 ms | 150 ms |  |
| 215 | 340 | 0 | 99 ms | 985 ms | 1.36 s |  |
| 220 | 445 | 0 | 99 ms | 103 ms | 5.10 s | recover: mock-a back to normal speed |
| 225 | 500 | 0 | 99 ms | 101 ms | 114 ms |  |
| 230 | 500 | 0 | 99 ms | 102 ms | 105 ms |  |
| 235 | 500 | 0 | 98 ms | 101 ms | 108 ms |  |
| 240 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 245 | 500 | 0 | 99 ms | 102 ms | 110 ms |  |
| 250 | 277 | 0 | 99 ms | 1.04 s | 1.39 s |  |
| 255 | 500 | 0 | 99 ms | 107 ms | 136 ms |  |
| 260 | 500 | 0 | 99 ms | 107 ms | 175 ms |  |
| 265 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 270 | 500 | 0 | 99 ms | 103 ms | 123 ms |  |
| 275 | 500 | 0 | 99 ms | 105 ms | 125 ms |  |
| 280 | 284 | 0 | 99 ms | 985 ms | 1.38 s |  |
| 285 | 500 | 0 | 99 ms | 103 ms | 116 ms |  |
| 290 | 500 | 0 | 99 ms | 102 ms | 105 ms |  |
| 295 | 500 | 0 | 99 ms | 103 ms | 107 ms |  |
| 300 | 500 | 0 | 99 ms | 103 ms | 123 ms |  |
| 305 | 500 | 0 | 99 ms | 101 ms | 110 ms |  |
| 310 | 485 | 0 | 99 ms | 102 ms | 2.26 s |  |
| 315 | 299 | 0 | 100 ms | 110 ms | 1.38 s |  |
| 320 | 500 | 0 | 100 ms | 107 ms | 123 ms |  |
| 325 | 500 | 0 | 99 ms | 102 ms | 116 ms |  |
| 330 | 500 | 0 | 99 ms | 103 ms | 124 ms |  |
| 335 | 500 | 0 | 99 ms | 102 ms | 113 ms |  |
| 340 | 500 | 0 | 99 ms | 102 ms | 112 ms |  |
| 345 | 285 | 0 | 99 ms | 973 ms | 2.25 s |  |
| 350 | 500 | 0 | 98 ms | 101 ms | 105 ms |  |
| 355 | 113 | 0 | 99 ms | 101 ms | 104 ms |  |

### Alerts (polled every 10 s)

- ProviderCircuitOpen{provider=mock-a}: pending at fault+25s, firing at fault+94s, gone at fault+272s

### Breaker changes in the gateway logs
  fault+5.2s txkkz circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.2s f5r5r circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.4s 84cwx circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.4s nfjxc circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.5s fqp7f circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.5s s8x9d circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.6s 8k72b circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.6s vjhf4 circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.6s rntv4 circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.9s kjpvp circuit breaker state changed provider=mock-a from=closed to=open
  fault+37.4s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.5s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.6s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.7s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.7s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.8s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.8s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.9s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+37.9s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+38.0s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+42.4s f5r5r circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.5s txkkz circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.6s 84cwx circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.7s 8k72b circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.7s fqp7f circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.8s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.8s rntv4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.9s s8x9d circuit breaker state changed provider=mock-a from=half_open to=open
  fault+42.9s nfjxc circuit breaker state changed provider=mock-a from=half_open to=open
  fault+43.0s kjpvp circuit breaker state changed provider=mock-a from=half_open to=open
  fault+74.6s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+74.8s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+74.9s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.0s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.0s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.1s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.2s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.2s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.3s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+75.4s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+79.6s f5r5r circuit breaker state changed provider=mock-a from=half_open to=open
  fault+79.8s 84cwx circuit breaker state changed provider=mock-a from=half_open to=open
  fault+79.9s fqp7f circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.0s 8k72b circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.0s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.1s rntv4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.2s s8x9d circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.2s nfjxc circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.3s txkkz circuit breaker state changed provider=mock-a from=half_open to=open
  fault+80.4s kjpvp circuit breaker state changed provider=mock-a from=half_open to=open
  fault+111.9s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.2s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.3s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.3s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.4s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.5s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.5s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.6s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.6s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+112.8s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+116.9s f5r5r circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.2s fqp7f circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.3s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.3s 8k72b circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.4s rntv4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.5s s8x9d circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.5s txkkz circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.6s 84cwx circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.6s nfjxc circuit breaker state changed provider=mock-a from=half_open to=open
  fault+117.8s kjpvp circuit breaker state changed provider=mock-a from=half_open to=open
  fault+149.3s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.4s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.5s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.5s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.7s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.7s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.8s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.8s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+149.9s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+150.1s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+156.4s f5r5r circuit breaker state changed provider=mock-a from=half_open to=open
  fault+156.5s fqp7f circuit breaker state changed provider=mock-a from=half_open to=open
  fault+156.6s 8k72b circuit breaker state changed provider=mock-a from=half_open to=open
  fault+156.7s rntv4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+156.9s txkkz circuit breaker state changed provider=mock-a from=half_open to=open
  fault+156.9s s8x9d circuit breaker state changed provider=mock-a from=half_open to=open
  fault+157.0s nfjxc circuit breaker state changed provider=mock-a from=half_open to=open
  fault+157.0s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+157.0s 84cwx circuit breaker state changed provider=mock-a from=half_open to=open
  fault+157.3s kjpvp circuit breaker state changed provider=mock-a from=half_open to=open
  fault+188.7s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+188.8s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.0s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.1s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.1s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.1s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.2s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.2s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.2s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+189.5s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+193.7s f5r5r circuit breaker state changed provider=mock-a from=half_open to=open
  fault+193.8s 8k72b circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.0s rntv4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.1s fqp7f circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.1s txkkz circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.1s nfjxc circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.2s s8x9d circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.2s 84cwx circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.2s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+194.5s kjpvp circuit breaker state changed provider=mock-a from=half_open to=open
  fault+226.0s f5r5r circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.1s 8k72b circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.2s f5r5r circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.2s 8k72b circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.3s txkkz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.3s fqp7f circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.4s rntv4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.4s nfjxc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.4s txkkz circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.4s fqp7f circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.5s rntv4 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.5s s8x9d circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.5s nfjxc circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.5s 84cwx circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.6s vjhf4 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.6s s8x9d circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.6s 84cwx circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.7s vjhf4 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+226.7s kjpvp circuit breaker state changed provider=mock-a from=open to=half_open
  fault+226.8s kjpvp circuit breaker state changed provider=mock-a from=half_open to=closed
  circuit breaker state changed -> open: 60 times, first fault+5.2s, median fault+116.9s, last fault+194.5s
  circuit breaker state changed -> half_open: 60 times, first fault+37.4s, median fault+149.3s, last fault+226.7s
  circuit breaker state changed -> closed: 10 times, first fault+226.2s, median fault+226.5s, last fault+226.8s

### Gateway metrics over the test (Prometheus)
  sum by (provider, result) (round(increase(llm_gateway_upstream_requests_total[502s])))
    = {provider=mock-a,result=ok} 1.197e+04; {provider=mock-a,result=timeout} 79; {provider=mock-b,result=ok} 2.056e+04
  sum by (provider, to) (round(increase(llm_gateway_circuit_breaker_transitions_total[502s])))
    = {provider=mock-a,to=open} 50; {provider=mock-a,to=half_open} 50; {provider=mock-a,to=closed} 0
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[502s])))
    = {} 0.002488
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[502s])
    = {} 0.003642
```
</details>
