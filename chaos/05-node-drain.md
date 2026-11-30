# Chaos 5: drain a worker node under load

Script: `chaos/05-node-drain.sh`, run on 2026-11-30 at 01:02 UTC on `gitops-5`
and again at 02:03 UTC on `gitops-6` with the fix (kind, Argo CD release, 10
gateway pods, mock providers only). The node is uncordoned at the end.

## Hypothesis

Written before the run.

`kubectl drain llm-gateway-worker2` cordons the node and evicts its pods, as
a node upgrade would. worker2 runs half of the 10 gateway pods and the dev
dependencies, each a single replica without a PDB: mock-a, mock-b and Redis
(and Grafana, Tempo, the OTel Collector, kube-state-metrics and most of
Argo CD). The only PDB in the cluster is the gateway's.

- **Gateway pods:** the PDB lets the drain evict them one at a time; each
  replacement starts on `llm-gateway-worker` (the cordoned node no longer
  counts for the topology spread, because its taint is honored). No request
  fails because of the gateway pods themselves.
- **mock-a and mock-b:** both are evicted at once, so for a few seconds
  **every provider is down**. Requests fail with 502 (all targets failed);
  after 5 failures in a row each pod's breakers open, and requests get 503
  at once. When the mocks are back, the breakers close only on the next
  probe, up to 30 s later (`breaker_cooldown`). Expected: **failed requests
  for the mock restart time plus up to 30 s**.
- **Redis:** evicted and started again empty. Limits fail open for a few
  seconds, and the day's spend counters restart from zero.
- The drain finishes well within its 180 s timeout.

This tests the dev setup as much as the gateway: in production the providers
are external services and Redis is ElastiCache with a replica, so a node
drain would only touch the gateway pods.

## Method

- k6 `loadtest/steady.js`, 100 normal requests/s from the host through the
  NodePort, for 240 s.
- At t=30 s: `kubectl drain llm-gateway-worker2 --ignore-daemonsets
  --delete-emptydir-data --timeout=180s`.
- Ready gateway pods every second; alerts every 10 s; the drain log; breaker
  and limit-store log lines of the gateway pods that were still running at
  the end (the 5 evicted pods' logs are gone).

## Result, first run: the dev dependencies made it an outage, as expected

| | before | during the drain (71 s) | after |
|---|---|---|---|
| requests | 2,890 | 7,659 | 13,452 |
| failed | 0 | **3,080 (40%)**: 66 × 502, 3,010 × 503, 4 × 504 | 0 |
| p50 / p95 / p99 | 101 / 125 / 171 ms | 103 / 449 / 956 ms | 102 / 137 / 186 ms |

Timeline (seconds from the start of the drain):

| When | What |
|---|---|
| +3.7 s, +5.7 s | the new mock-b and mock-a pods are created on `llm-gateway-worker` |
| +4.1 s | first failed request (502: every target failed) |
| +4.6 s to +5.3 s | the breakers of both mocks open on every pod; from now on requests get 503 at once (5–16 ms p50) |
| +24.7 s | both new mock pods are ready (they needed ~20 s to start while the drain moved ~20 pods at once) |
| +29.7 s | the new Redis pod is ready |
| +32.7 s to +33.4 s | the cool-downs end; each pod's probe succeeds and its breakers close |
| +33.9 s | last failed request |
| +70 s | the drain finishes (exit 0) after 26 PDB refusals for gateway pods |

- **Every failure came from the providers**, none from the gateway pods: the
  PDB let the drain move them one at a time (26 refusals, retried), and the
  replacements started on `llm-gateway-worker`.
- Of the ~30 s of failures, ~20 s was "no provider at all" and **~8 s was the
  breaker cool-down**: the mocks were ready at +24.7 s, but the breakers
  refused calls until their 30 s cool-down ended at about +33 s.
- Redis moved too: fail open worked (no request failed because of it), but
  the pods logged "limit store is down/back" 45 times between +4.8 s and
  +66 s: besides the move, there were bursts of Redis read, dial and DNS
  lookup timeouts at about +38 s and +63 s, the same short network stalls as
  in chaos 3, now with every pod on one node. The slow buckets at t=65–70 s
  and t=90 s (p95 up to 951 ms) line up with them.
- **Alerts:** `ProviderCircuitOpen` pending for both mocks at +28 s (mock-b
  firing at +84 s); `GatewayAvailabilityBudgetBurnFast` (page) pending at
  +63 s and **firing at +189 s**; `LimitStoreDown` pending at +28 s, gone at
  +73 s. The page is right: 40% errors for half a minute. It was still active
  27 minutes later, as designed: the second page condition (6x over 6 h and
  30 min) keeps the outage in its 30-minute window, and no traffic came after
  the test to dilute it.

## Found: a breaker of an idle backup stays "open" for good

On the 5 pods whose logs survived, 10 breakers opened (2 mocks each), but
only 9 closed. On pod `c28rs`,
mock-a's probe succeeded first; from then on every request went to mock-a,
nothing ever called mock-b, and mock-b's breaker stayed "open". **About 25
minutes later it still was** (`llm_gateway_circuit_breaker_state{pod=~".*c28rs",
provider="mock-b"} = 2`, no calls to mock-b from that pod in the last 40
minutes), and `ProviderCircuitOpen{provider="mock-b"}` was still firing,
for a provider that had been healthy since fault+25 s. Nothing would have
cleared it except a failover on that pod. A warning that never clears teaches
people to ignore it. (The commit message of the fix says "40 minutes"; that
was the query's look-back window, not the age of the alert.)

**Why:** the breaker moved from open to half-open only inside `Allow()`, that
is, when a request wanted that provider. The state metric follows the state,
so it stayed at 2.

## Fix

2794150 `fix(router): leave the open state when the cool-down ends, even
without traffic`: when a breaker opens it starts a timer; when the cool-down
ends, an open breaker moves to half-open by itself (the metric follows, so the
alert clears), and the next request is the probe as before. A timer from an
earlier opening does nothing. Unit tests cover both. chaos 1 had already
noted that "a probe on a timer" would be worth it.

Released to kind as `gitops-6` (60bb52e) through Argo CD in 81 s, both canary
checks passed.

## Result with the fix

Run on 2026-11-30 at 02:03 UTC. Before the run the dev mocks and Redis were
put back on worker2 (the first drain had moved them), so the drain hit the
same pods as the first time.

| | before | during the drain (39 s) | after |
|---|---|---|---|
| requests | 2,763 | 4,076 | 17,161 |
| failed | 0 | 3,057: 59 × 502, 2,998 × 503 | 0 |
| p50 / p95 / p99 | 100 / 106 / 203 ms | 5 / 282 / 658 ms | 101 / 169 / 441 ms |

- **The alert clears now.** All 10 breakers that opened (fault+1.8 s to
  +2.1 s) moved to half-open on their timers at fault+29.7 s to +30.0 s.
  7 closed on their first probe; the other 3 were mock-b breakers on pods that
  did not need the backup again, and they wait in half-open (state 1).
  `ProviderCircuitOpen` for both mocks was pending at fault+15 s and **gone at
  fault+64 s** (in the first run mock-b's alert was still firing about 25
  minutes later). A few minutes after the run: no breaker in state 2, no
  `ProviderCircuitOpen`.
- **The cool-down cost more this time.** The new mock pods were ready at
  fault+7.2 s (24.7 s in the first run), but requests got 503 until the
  cool-downs ended at about fault+30 s: **23 of the 29 seconds of failures
  came from the breakers, not from the providers.**
- The same short Redis/DNS stalls showed up at fault+120 s and fault+144 s
  (all pods at once, 1–3 s each); fail open handled them.

## What is still not covered

- **The 30 s cool-down is too long next to dependencies that come back in
  seconds**: ~8 s of extra 503 in the first run, ~23 s in the second. A short
  first cool-down that grows on repeated failures (for example 5 s, 10 s,
  20 s, 30 s) would cut that, at the price of more probes against a provider
  that is really down. Not done.
- The dev mocks and Redis are single replicas without a PDB, so a drain of
  their node is an outage on kind. In production the providers are external
  and Redis is ElastiCache with a replica; the gateway pods themselves
  survived the drain without a failed request.

<details><summary>Raw output, first run (gitops-5)</summary>

```
## Chaos 5: drain llm-gateway-worker2 (100 req/s for 240 s)
before (node, workload, pods):
  3d6h llm-gateway-mock-a x1
  3d6h llm-gateway-mock-b x1
  3d6h llm-gateway-mock-flaky x1
  3d6h llm-gateway-postgres x1
  llm-gateway-worker llm-gateway x5
  llm-gateway-worker2 llm-gateway x5
  llm-gateway-worker2 llm-gateway-redis x1
  [t=28s] fault: kubectl drain llm-gateway-worker2
  [t=98s] recover: drain finished (exit 0)
## Result (24,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 28 | 2,890 | 0 (0.00%) | - | 101 ms | 125 ms | 171 ms | 323 ms |
| during | 71 | 7,659 | 3,080 (40.21%) | http_502=66, http_503=3010, http_504=4 | 103 ms | 449 ms | 956 ms | 3.99 s |
| after | 127 | 13,452 | 0 (0.00%) | - | 102 ms | 137 ms | 186 ms | 448 ms |

failed requests started from fault+4.1s to fault+33.9s
requests over 1 s: 60, started from fault+4.2s to fault+63.9s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 378 | 0 | 103 ms | 194 ms | 323 ms |  |
| 5 | 692 | 0 | 100 ms | 106 ms | 163 ms |  |
| 10 | 500 | 0 | 100 ms | 103 ms | 150 ms |  |
| 15 | 500 | 0 | 99 ms | 103 ms | 111 ms |  |
| 20 | 500 | 0 | 101 ms | 110 ms | 124 ms |  |
| 25 | 500 | 0 | 115 ms | 154 ms | 216 ms | fault: kubectl drain llm-gateway-worker2 |
| 30 | 571 | http_502=66, http_503=270, http_504=4 | 126 ms | 849 ms | 3.99 s |  |
| 35 | 627 | http_503=627 | 5 ms | 217 ms | 495 ms |  |
| 40 | 500 | http_503=500 | 16 ms | 248 ms | 675 ms |  |
| 45 | 500 | http_503=500 | 10 ms | 213 ms | 362 ms |  |
| 50 | 501 | http_503=501 | 10 ms | 216 ms | 315 ms |  |
| 55 | 499 | http_503=497 | 8 ms | 65 ms | 767 ms |  |
| 60 | 694 | http_503=115 | 110 ms | 267 ms | 721 ms |  |
| 65 | 500 | 0 | 309 ms | 735 ms | 1.60 s |  |
| 70 | 499 | 0 | 138 ms | 951 ms | 1.72 s |  |
| 75 | 501 | 0 | 105 ms | 126 ms | 163 ms |  |
| 80 | 500 | 0 | 102 ms | 124 ms | 160 ms |  |
| 85 | 500 | 0 | 101 ms | 108 ms | 122 ms |  |
| 90 | 699 | 0 | 167 ms | 652 ms | 1.51 s |  |
| 95 | 500 | 0 | 145 ms | 341 ms | 544 ms | recover: drain finished (exit 0) |
| 100 | 500 | 0 | 105 ms | 120 ms | 143 ms |  |
| 105 | 499 | 0 | 109 ms | 155 ms | 319 ms |  |
| 110 | 501 | 0 | 124 ms | 175 ms | 250 ms |  |
| 115 | 661 | 0 | 104 ms | 124 ms | 183 ms |  |
| 120 | 531 | 0 | 107 ms | 171 ms | 336 ms |  |
| 125 | 500 | 0 | 105 ms | 146 ms | 219 ms |  |
| 130 | 500 | 0 | 100 ms | 108 ms | 134 ms |  |
| 135 | 500 | 0 | 101 ms | 109 ms | 128 ms |  |
| 140 | 500 | 0 | 101 ms | 111 ms | 161 ms |  |
| 145 | 702 | 0 | 100 ms | 112 ms | 142 ms |  |
| 150 | 500 | 0 | 101 ms | 113 ms | 165 ms |  |
| 155 | 500 | 0 | 102 ms | 110 ms | 132 ms |  |
| 160 | 500 | 0 | 101 ms | 109 ms | 186 ms |  |
| 165 | 500 | 0 | 101 ms | 108 ms | 116 ms |  |
| 170 | 527 | 0 | 102 ms | 111 ms | 136 ms |  |
| 175 | 659 | 0 | 102 ms | 109 ms | 124 ms |  |
| 180 | 500 | 0 | 101 ms | 110 ms | 186 ms |  |
| 185 | 500 | 0 | 115 ms | 182 ms | 274 ms |  |
| 190 | 500 | 0 | 104 ms | 118 ms | 133 ms |  |
| 195 | 500 | 0 | 101 ms | 108 ms | 128 ms |  |
| 200 | 701 | 0 | 102 ms | 119 ms | 215 ms |  |
| 205 | 500 | 0 | 103 ms | 121 ms | 160 ms |  |
| 210 | 499 | 0 | 103 ms | 123 ms | 203 ms |  |
| 215 | 500 | 0 | 107 ms | 170 ms | 290 ms |  |
| 220 | 501 | 0 | 102 ms | 152 ms | 241 ms |  |
| 225 | 59 | 0 | 101 ms | 106 ms | 133 ms |  |

### Alerts (polled every 10 s)

- GatewayAvailabilityBudgetBurnFast{slo=availability}: pending at fault+63s, firing at fault+189s, still active at the end
- GatewayAvailabilityBudgetBurnSlow{slo=availability}: pending at fault+63s, still active at the end
- LimitStoreDown{}: pending at fault+28s, gone at fault+73s
- ProviderCircuitOpen{provider=mock-a}: pending at fault+28s, gone at fault+63s
- ProviderCircuitOpen{provider=mock-b}: pending at fault+28s, firing at fault+84s, still active at the end

after (node, workload, pods):
  3d6h llm-gateway-mock-flaky x1
  3d6h llm-gateway-postgres x1
  llm-gateway-worker llm-gateway x10
  llm-gateway-worker llm-gateway-mock-a x1
  llm-gateway-worker llm-gateway-mock-b x1
  llm-gateway-worker llm-gateway-redis x1
pods not running after the drain:
  argocd argocd-dex-server-7b55757689-j9kjx PodInitializing
  observability monitoring-grafana-655b6b758c-hq2gg ContainerCreating
drain log (evictions refused by a PDB, then retried):
  refusals: 26
  evicting pod observability/tempo-0
  evicting pod argocd/argocd-server-bd9cf57b4-ndxfr
  evicting pod argocd/argocd-notifications-controller-8f9db4548-vhh6f
  evicting pod llm-gateway/llm-gateway-9f6c7797d-tqs5r
  evicting pod argocd/argocd-dex-server-7b55757689-2rg2j
  evicting pod llm-gateway/077f21e6-a4c1-4f72-9153-c7799baff54b.canary-requests.1-rf8zf
  evicting pod llm-gateway/llm-gateway-9f6c7797d-nh77g
  evicting pod observability/monitoring-grafana-655b6b758c-xgvpf
  evicting pod llm-gateway/llm-gateway-9f6c7797d-n9hxk
  evicting pod argocd/argocd-repo-server-7597984f5d-bzqfc
  evicting pod llm-gateway/llm-gateway-mock-a-c75df6d89-xkgg9
  evicting pod llm-gateway/llm-gateway-9f6c7797d-5wbfg
  evicting pod llm-gateway/llm-gateway-mock-b-698c785cd8-bchbk
  evicting pod llm-gateway/llm-gateway-9f6c7797d-r8f9l
  evicting pod observability/otel-collector-84fd544db8-wnrrl
  evicting pod llm-gateway/dda1f4fa-cc13-4f5e-8006-49b6db23ea81.canary-requests.1-nx754
  evicting pod observability/monitoring-kube-prometheus-operator-7465fdcc58-wkf84
  evicting pod llm-gateway/llm-gateway-redis-79969dc88-2dftd
  evicting pod llm-gateway/de979513-2f63-4599-827c-baee98ad7602.canary-requests.1-qhzrj
  evicting pod observability/monitoring-kube-state-metrics-599b97c458-shv7f
  pod/dda1f4fa-cc13-4f5e-8006-49b6db23ea81.canary-requests.1-nx754 evicted
  pod/de979513-2f63-4599-827c-baee98ad7602.canary-requests.1-qhzrj evicted
  pod/077f21e6-a4c1-4f72-9153-c7799baff54b.canary-requests.1-rf8zf evicted
  evicting pod llm-gateway/llm-gateway-9f6c7797d-5wbfg
  evicting pod llm-gateway/llm-gateway-9f6c7797d-nh77g
  evicting pod llm-gateway/llm-gateway-9f6c7797d-r8f9l
  evicting pod llm-gateway/llm-gateway-9f6c7797d-tqs5r
  pod/llm-gateway-mock-a-c75df6d89-xkgg9 evicted
  pod/llm-gateway-mock-b-698c785cd8-bchbk evicted
  pod/argocd-dex-server-7b55757689-2rg2j evicted
  evicting pod llm-gateway/llm-gateway-9f6c7797d-5wbfg
  evicting pod llm-gateway/llm-gateway-9f6c7797d-nh77g
  pod/argocd-notifications-controller-8f9db4548-vhh6f evicted
  pod/monitoring-kube-prometheus-operator-7465fdcc58-wkf84 evicted
  evicting pod llm-gateway/llm-gateway-9f6c7797d-r8f9l
  evicting pod llm-gateway/llm-gateway-9f6c7797d-tqs5r
  pod/argocd-repo-server-7597984f5d-bzqfc evicted
  pod/llm-gateway-redis-79969dc88-2dftd evicted
  pod/llm-gateway-9f6c7797d-n9hxk evicted
  pod/argocd-server-bd9cf57b4-ndxfr evicted

### Limit store and breaker messages in the gateway logs
  fault+4.6s x5kq5 circuit breaker state changed provider=mock-a from=closed to=open
  fault+4.6s x5kq5 circuit breaker state changed provider=mock-b from=closed to=open
  fault+4.6s c28rs circuit breaker state changed provider=mock-a from=closed to=open
  fault+4.8s c28rs circuit breaker state changed provider=mock-b from=closed to=open
  fault+4.8s d8fcm limit store is down fail_open=True error=read tcp 10.244.1.34:55072->10.96.157.135:6379: i/o timeout
  fault+4.8s scxxv circuit breaker state changed provider=mock-a from=closed to=open
  fault+4.9s d8fcm circuit breaker state changed provider=mock-a from=closed to=open
  fault+4.9s scxxv circuit breaker state changed provider=mock-b from=closed to=open
  fault+4.9s x5kq5 limit store is down fail_open=True error=read tcp 10.244.1.28:49700->10.96.157.135:6379: i/o timeout
  fault+4.9s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:33072->10.96.157.135:6379: i/o timeout
  fault+5.0s d8fcm limit store is back 
  fault+5.0s x5kq5 limit store is back 
  fault+5.0s c28rs limit store is back 
  fault+5.0s d8fcm circuit breaker state changed provider=mock-b from=closed to=open
  fault+5.1s njxxz circuit breaker state changed provider=mock-a from=closed to=open
  fault+5.3s njxxz circuit breaker state changed provider=mock-b from=closed to=open
  fault+5.3s njxxz limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+6.6s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:33104->10.96.157.135:6379: i/o timeout
  fault+6.6s scxxv limit store is down fail_open=True error=read tcp 10.244.1.29:37304->10.96.157.135:6379: i/o timeout
  fault+6.6s d8fcm limit store is down fail_open=True error=read tcp 10.244.1.34:35500->10.96.157.135:6379: i/o timeout
  fault+6.7s x5kq5 limit store is down fail_open=True error=read tcp 10.244.1.28:49712->10.96.157.135:6379: i/o timeout
  fault+31.3s 7wpcf limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+32.6s x5kq5 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.7s c28rs circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.7s x5kq5 circuit breaker state changed provider=mock-b from=open to=half_open
  fault+32.7s x5kq5 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+32.8s c28rs circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+32.8s njxxz limit store is back 
  fault+32.8s x5kq5 circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+33.0s scxxv circuit breaker state changed provider=mock-a from=open to=half_open
  fault+33.0s scxxv circuit breaker state changed provider=mock-b from=open to=half_open
  fault+33.1s d8fcm circuit breaker state changed provider=mock-a from=open to=half_open
  fault+33.1s scxxv circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+33.1s d8fcm circuit breaker state changed provider=mock-b from=open to=half_open
  fault+33.1s scxxv circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+33.2s d8fcm circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+33.2s d8fcm circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+33.3s njxxz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+33.3s njxxz circuit breaker state changed provider=mock-b from=open to=half_open
  fault+33.4s njxxz circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+33.4s njxxz circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+33.4s d8fcm limit store is back 
  fault+33.6s 7wpcf limit store is back 
  fault+33.9s c28rs limit store is back 
  fault+34.2s x5kq5 limit store is back 
  fault+34.2s scxxv limit store is back 
  fault+38.0s njxxz limit store is down fail_open=True error=read tcp 10.244.1.32:44432->10.96.157.135:6379: i/o timeout
  fault+38.1s scxxv limit store is down fail_open=True error=read tcp 10.244.1.29:47530->10.96.157.135:6379: i/o timeout
  fault+38.1s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:56614->10.96.157.135:6379: i/o timeout
  fault+38.1s c28rs limit store is back 
  fault+38.1s njxxz limit store is back 
  fault+38.1s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:52022->10.96.157.135:6379: i/o timeout
  fault+38.2s njxxz limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+38.2s d8fcm limit store is down fail_open=True error=read tcp 10.244.1.34:56260->10.96.157.135:6379: i/o timeout
  fault+38.2s c28rs limit store is back 
  fault+38.2s d8fcm limit store is back 
  fault+38.2s njxxz limit store is back 
  fault+38.4s d8fcm limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+38.5s x5kq5 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+38.6s njxxz limit store is down fail_open=True error=read tcp 10.244.1.32:49808->10.96.157.135:6379: i/o timeout
  fault+38.6s 7wpcf limit store is down fail_open=True error=read tcp 10.244.1.42:60756->10.96.157.135:6379: i/o timeout
  fault+38.6s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:52028->10.96.157.135:6379: i/o timeout
  fault+38.7s 7wpcf limit store is back 
  fault+38.7s scxxv limit store is back 
  fault+38.7s x5kq5 limit store is back 
  fault+38.7s x5kq5 limit store is down fail_open=True error=i/o timeout
  fault+38.7s scxxv limit store is down fail_open=True error=read tcp 10.244.1.29:47548->10.96.157.135:6379: i/o timeout
  fault+38.9s 7wpcf limit store is down fail_open=True error=read tcp 10.244.1.42:37364->10.96.157.135:6379: i/o timeout
  fault+38.9s 84czt limit store is down fail_open=True error=read tcp 10.244.1.48:50566->10.96.157.135:6379: i/o timeout
  fault+40.5s njxxz limit store is back 
  fault+40.8s njxxz limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+41.1s njxxz limit store is back 
  fault+41.1s 84czt limit store is back 
  fault+41.2s scxxv limit store is back 
  fault+41.5s x5kq5 limit store is back 
  fault+41.5s 7wpcf limit store is back 
  fault+42.1s c28rs limit store is back 
  fault+42.2s d8fcm limit store is back 
  fault+62.4s 84czt limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+62.4s 84czt limit store is back 
  fault+62.4s x5kq5 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+62.5s x5kq5 limit store is back 
  fault+62.7s q2tlw limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+63.5s d8fcm limit store is down fail_open=True error=read tcp 10.244.1.34:53572->10.96.157.135:6379: i/o timeout
  fault+63.5s x5kq5 limit store is down fail_open=True error=read tcp 10.244.1.28:40688->10.96.157.135:6379: i/o timeout
  fault+63.5s tjctp limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+63.5s 7wpcf limit store is down fail_open=True error=read tcp 10.244.1.42:59742->10.96.157.135:6379: i/o timeout
  fault+63.5s scxxv limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+63.5s scxxv limit store is back 
  fault+63.5s d8fcm limit store is back 
  fault+63.6s 84czt limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+63.7s njxxz limit store is down fail_open=True error=read tcp 10.244.1.32:50058->10.96.157.135:6379: i/o timeout
  fault+63.7s scxxv limit store is down fail_open=True error=read tcp 10.244.1.29:47858->10.96.157.135:6379: i/o timeout
  fault+63.7s 2j7sm limit store is down fail_open=True error=read tcp 10.244.1.50:53144->10.96.157.135:6379: i/o timeout
  fault+63.7s c28rs limit store is down fail_open=True error=read tcp 10.244.1.33:52262->10.96.157.135:6379: i/o timeout
  fault+63.7s d8fcm limit store is down fail_open=True error=read tcp 10.244.1.34:53502->10.96.157.135:6379: i/o timeout
  fault+63.8s 2j7sm limit store is back 
  fault+63.8s njxxz limit store is back 
  fault+63.9s c28rs limit store is back 
  fault+63.9s 7wpcf limit store is back 
  fault+64.0s 7wpcf limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+64.1s 7wpcf limit store is back 
  fault+64.1s 2j7sm limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+64.1s tjctp limit store is back 
  fault+64.2s 7wpcf limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+64.2s c28rs limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+64.2s 7wpcf limit store is back 
  fault+64.2s 7wpcf limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+64.2s 7wpcf limit store is back 
  fault+64.3s 7wpcf limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+65.2s c28rs limit store is back 
  fault+65.5s 7wpcf limit store is back 
  fault+65.6s 2j7sm limit store is back 
  fault+65.7s d8fcm limit store is back 
  fault+65.8s scxxv limit store is back 
  fault+65.9s x5kq5 limit store is back 
  fault+66.0s q2tlw limit store is back 
  fault+66.3s 84czt limit store is back 
  circuit breaker state changed -> open: 10 times, first fault+4.6s, median fault+4.9s, last fault+5.3s
  limit store is down: 45 times, first fault+4.8s, median fault+38.9s, last fault+64.3s
  limit store is back: 45 times, first fault+5.0s, median fault+41.5s, last fault+66.3s
  circuit breaker state changed -> half_open: 9 times, first fault+32.6s, median fault+33.0s, last fault+33.3s
  circuit breaker state changed -> closed: 9 times, first fault+32.7s, median fault+33.1s, last fault+33.4s
```
</details>

<details><summary>First run: mock and Redis pod start times, breaker state and alerts about 25 minutes after the drain</summary>

```
fault at 01:03:09 UTC
mock-a: pod llm-gateway-mock-a-c75df6d89-mhc4m created fault+5.7s, ready fault+24.7s
mock-b: pod llm-gateway-mock-b-698c785cd8-grfwb created fault+3.7s, ready fault+24.7s
redis: pod llm-gateway-redis-79969dc88-k49z8 created fault+6.7s, ready fault+29.7s
breaker state now (2 = open):
   llm-gateway-9f6c7797d-c28rs mock-b 2
alerts firing now:
   GatewayAvailabilityBudgetBurnFast  firing 2026-11-30T01:04:00.007249127Z
   GatewayAvailabilityBudgetBurnSlow  firing 2026-11-30T01:04:00.007249127Z
   AlertmanagerClusterCrashlooping  firing 2026-11-30T00:31:05.004291794Z
   NodeSystemSaturation  pending 2026-11-30T01:26:56.025353028Z
   NodeSystemSaturation  pending 2026-11-30T01:27:11.025353028Z
   ProviderCircuitOpen mock-b firing 2026-11-30T01:03:27.003407238Z
   KubeAPIErrorBudgetBurn  pending 2026-11-30T01:19:16.793588167Z
mock-b calls by that pod since the run (any traffic to the backup?):
   llm-gateway-9f6c7797d-njxxz ok 1
   llm-gateway-9f6c7797d-x5kq5 ok 133
```
</details>

<details><summary>First run: Prometheus profile (breaker state of mock-b stays 2)</summary>

```
window: fault-30s .. recover+60s (160 s); fault at t=28s
provider calls by result over the window (lower bound):
  mock-a ok: 13892
  mock-a timeout: 0
  mock-b ok: 2
  mock-a temporary: 0
  mock-b temporary: 0
15-second profile (time = seconds from the fault; rates over the 30 s before):
    -30s  overhead p95=-  upstream p95[mock-a]=-  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    -15s  overhead p95=5ms  upstream p95[mock-a]=204ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
     +0s  overhead p95=3ms  upstream p95[mock-a]=99ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +15s  overhead p95=21ms  upstream p95[mock-a]=238ms  upstream p95[mock-b]=94ms  limit store up (min)=0  breaker open (max)[mock-a]=2  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
    +30s  overhead p95=97ms  upstream p95[mock-a]=4.05s  upstream p95[mock-b]=546ms  limit store up (min)=0  breaker open (max)[mock-a]=2  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
    +45s  overhead p95=71ms  upstream p95[mock-a]=369ms  upstream p95[mock-b]=242ms  limit store up (min)=0  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
    +60s  overhead p95=85ms  upstream p95[mock-a]=688ms  upstream p95[mock-b]=242ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
    +75s  overhead p95=81ms  upstream p95[mock-a]=348ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
    +90s  overhead p95=81ms  upstream p95[mock-a]=330ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
   +105s  overhead p95=18ms  upstream p95[mock-a]=234ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
   +120s  overhead p95=7ms  upstream p95[mock-a]=208ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=2  breaker open (max)[mock-flaky]=0
```
</details>

<details><summary>Raw output, run with the fix (gitops-6)</summary>

```
## Chaos 5: drain llm-gateway-worker2 (100 req/s for 240 s)
before (node, workload, pods):
  3d7h llm-gateway-mock-flaky x1
  3d7h llm-gateway-postgres x1
  llm-gateway-worker llm-gateway x5
  llm-gateway-worker2 llm-gateway x5
  llm-gateway-worker2 llm-gateway-mock-a x1
  llm-gateway-worker2 llm-gateway-mock-b x1
  llm-gateway-worker2 llm-gateway-redis x1
  [t=27s] fault: kubectl drain llm-gateway-worker2
  [t=66s] recover: drain finished (exit 0)
## Result (24,000 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 28 | 2,763 | 0 (0.00%) | - | 100 ms | 106 ms | 203 ms | 436 ms |
| during | 39 | 4,076 | 3,057 (75.00%) | http_502=59, http_503=2998 | 5 ms | 282 ms | 658 ms | 1.84 s |
| after | 159 | 17,161 | 0 (0.00%) | - | 101 ms | 169 ms | 441 ms | 1.27 s |

failed requests started from fault+1.5s to fault+30.2s
requests over 1 s: 50, started from fault+26.9s to fault+142.7s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 261 | 0 | 101 ms | 284 ms | 436 ms |  |
| 5 | 500 | 0 | 101 ms | 105 ms | 138 ms |  |
| 10 | 500 | 0 | 100 ms | 103 ms | 110 ms |  |
| 15 | 665 | 0 | 100 ms | 104 ms | 130 ms |  |
| 20 | 547 | 0 | 100 ms | 102 ms | 107 ms |  |
| 25 | 499 | http_502=55, http_503=8 | 100 ms | 394 ms | 626 ms | fault: kubectl drain llm-gateway-worker2 |
| 30 | 501 | http_502=4, http_503=497 | 4 ms | 212 ms | 462 ms |  |
| 35 | 500 | http_503=500 | 4 ms | 88 ms | 414 ms |  |
| 40 | 500 | http_503=500 | 6 ms | 63 ms | 451 ms |  |
| 45 | 709 | http_503=709 | 4 ms | 7 ms | 56 ms |  |
| 50 | 500 | http_503=498 | 4 ms | 9 ms | 1.07 s |  |
| 55 | 500 | http_503=286 | 6 ms | 490 ms | 1.49 s |  |
| 60 | 500 | 0 | 103 ms | 771 ms | 1.84 s |  |
| 65 | 500 | 0 | 100 ms | 105 ms | 121 ms | recover: drain finished (exit 0) |
| 70 | 566 | 0 | 100 ms | 102 ms | 112 ms |  |
| 75 | 646 | 0 | 99 ms | 103 ms | 111 ms |  |
| 80 | 501 | 0 | 100 ms | 102 ms | 106 ms |  |
| 85 | 500 | 0 | 100 ms | 102 ms | 107 ms |  |
| 90 | 499 | 0 | 100 ms | 104 ms | 122 ms |  |
| 95 | 501 | 0 | 100 ms | 128 ms | 219 ms |  |
| 100 | 709 | 0 | 104 ms | 143 ms | 186 ms |  |
| 105 | 500 | 0 | 100 ms | 105 ms | 120 ms |  |
| 110 | 500 | 0 | 100 ms | 103 ms | 110 ms |  |
| 115 | 500 | 0 | 101 ms | 131 ms | 151 ms |  |
| 120 | 499 | 0 | 100 ms | 111 ms | 139 ms |  |
| 125 | 501 | 0 | 102 ms | 116 ms | 153 ms |  |
| 130 | 715 | 0 | 100 ms | 106 ms | 141 ms |  |
| 135 | 500 | 0 | 100 ms | 111 ms | 157 ms |  |
| 140 | 500 | 0 | 101 ms | 234 ms | 487 ms |  |
| 145 | 500 | 0 | 112 ms | 229 ms | 402 ms |  |
| 150 | 500 | 0 | 110 ms | 323 ms | 582 ms |  |
| 155 | 690 | 0 | 155 ms | 435 ms | 972 ms |  |
| 160 | 517 | 0 | 117 ms | 169 ms | 230 ms |  |
| 165 | 498 | 0 | 111 ms | 398 ms | 1.01 s |  |
| 170 | 502 | 0 | 152 ms | 925 ms | 1.27 s |  |
| 175 | 500 | 0 | 100 ms | 108 ms | 122 ms |  |
| 180 | 500 | 0 | 100 ms | 115 ms | 166 ms |  |
| 185 | 712 | 0 | 101 ms | 120 ms | 148 ms |  |
| 190 | 500 | 0 | 101 ms | 110 ms | 128 ms |  |
| 195 | 500 | 0 | 100 ms | 103 ms | 115 ms |  |
| 200 | 500 | 0 | 100 ms | 104 ms | 113 ms |  |
| 205 | 500 | 0 | 100 ms | 106 ms | 122 ms |  |
| 210 | 584 | 0 | 100 ms | 108 ms | 132 ms |  |
| 215 | 626 | 0 | 100 ms | 120 ms | 176 ms |  |
| 220 | 500 | 0 | 100 ms | 109 ms | 116 ms |  |
| 225 | 52 | 0 | 100 ms | 103 ms | 104 ms |  |

### Alerts (polled every 10 s)

- GatewayAvailabilityBudgetBurnFast{slo=availability}: pending at fault+53s, firing at fault+166s, still active at the end
- GatewayAvailabilityBudgetBurnSlow{slo=availability}: firing at fault+-26s, still active at the end
- LimitStoreDown{}: pending at fault+15s, gone at fault+176s
- ProviderCircuitOpen{provider=mock-a}: pending at fault+15s, gone at fault+64s
- ProviderCircuitOpen{provider=mock-b}: pending at fault+15s, gone at fault+64s

after (node, workload, pods):
  3d7h llm-gateway-mock-flaky x1
  3d7h llm-gateway-postgres x1
  llm-gateway-worker llm-gateway x10
  llm-gateway-worker llm-gateway-mock-a x1
  llm-gateway-worker llm-gateway-mock-b x1
  llm-gateway-worker llm-gateway-redis x1
pods not running after the drain:
drain log (evictions refused by a PDB, then retried):
  refusals: 17
  evicting pod llm-gateway/llm-gateway-redis-79969dc88-84qwb
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  evicting pod llm-gateway/llm-gateway-64887b7565-knqlq
  evicting pod llm-gateway/llm-gateway-mock-a-c75df6d89-z4sxl
  evicting pod llm-gateway/llm-gateway-mock-b-698c785cd8-rrphh
  evicting pod llm-gateway/5f41b95b-9e8d-415a-9552-bacea3160faa.canary-requests.1-6ldbw
  evicting pod llm-gateway/llm-gateway-64887b7565-2kl6b
  evicting pod llm-gateway/30bfe2d4-5634-42b4-acd5-ae207b71f8e5.canary-requests.1-2kz6w
  evicting pod llm-gateway/llm-gateway-64887b7565-4dj6g
  pod/30bfe2d4-5634-42b4-acd5-ae207b71f8e5.canary-requests.1-2kz6w evicted
  pod/5f41b95b-9e8d-415a-9552-bacea3160faa.canary-requests.1-6ldbw evicted
  pod/llm-gateway-redis-79969dc88-84qwb evicted
  pod/llm-gateway-mock-b-698c785cd8-rrphh evicted
  pod/llm-gateway-mock-a-c75df6d89-z4sxl evicted
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  evicting pod llm-gateway/llm-gateway-64887b7565-4dj6g
  evicting pod llm-gateway/llm-gateway-64887b7565-2kl6b
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  pod/llm-gateway-64887b7565-knqlq evicted
  evicting pod llm-gateway/llm-gateway-64887b7565-4dj6g
  evicting pod llm-gateway/llm-gateway-64887b7565-2kl6b
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  evicting pod llm-gateway/llm-gateway-64887b7565-4dj6g
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  pod/llm-gateway-64887b7565-2kl6b evicted
  evicting pod llm-gateway/llm-gateway-64887b7565-4dj6g
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  evicting pod llm-gateway/llm-gateway-64887b7565-stcsm
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  pod/llm-gateway-64887b7565-4dj6g evicted
  evicting pod llm-gateway/llm-gateway-64887b7565-gmmkz
  pod/llm-gateway-64887b7565-stcsm evicted
  pod/llm-gateway-64887b7565-gmmkz evicted

### Limit store and breaker messages in the gateway logs
  fault+1.7s tmpxn limit store is down fail_open=True error=read tcp 10.244.1.56:45780->10.96.157.135:6379: i/o timeout
  fault+1.7s 9dvs7 limit store is down fail_open=True error=read tcp 10.244.1.58:37296->10.96.157.135:6379: i/o timeout
  fault+1.7s mvkrz limit store is down fail_open=True error=read tcp 10.244.1.54:57008->10.96.157.135:6379: i/o timeout
  fault+1.7s x2tfc limit store is down fail_open=True error=read tcp 10.244.1.55:43834->10.96.157.135:6379: i/o timeout
  fault+1.7s lc7kr limit store is down fail_open=True error=read tcp 10.244.1.57:54032->10.96.157.135:6379: i/o timeout
  fault+1.8s 9dvs7 circuit breaker state changed provider=mock-a from=closed to=open
  fault+2.0s lc7kr circuit breaker state changed provider=mock-a from=closed to=open
  fault+2.0s 9dvs7 circuit breaker state changed provider=mock-b from=closed to=open
  fault+2.0s x2tfc circuit breaker state changed provider=mock-a from=closed to=open
  fault+2.0s mvkrz circuit breaker state changed provider=mock-a from=closed to=open
  fault+2.0s tmpxn circuit breaker state changed provider=mock-a from=closed to=open
  fault+2.0s lc7kr circuit breaker state changed provider=mock-b from=closed to=open
  fault+2.1s x2tfc circuit breaker state changed provider=mock-b from=closed to=open
  fault+2.1s tmpxn circuit breaker state changed provider=mock-b from=closed to=open
  fault+2.1s mvkrz circuit breaker state changed provider=mock-b from=closed to=open
  fault+10.2s x2tfc limit store is back 
  fault+10.7s lc7kr limit store is back 
  fault+11.4s 9dvs7 limit store is back 
  fault+11.4s tmpxn limit store is back 
  fault+11.5s mvkrz limit store is back 
  fault+13.8s lc7kr limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+13.9s lc7kr limit store is back 
  fault+29.7s 9dvs7 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+29.9s 9dvs7 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+29.9s lc7kr circuit breaker state changed provider=mock-a from=open to=half_open
  fault+29.9s 9dvs7 circuit breaker state changed provider=mock-b from=open to=half_open
  fault+29.9s x2tfc circuit breaker state changed provider=mock-a from=open to=half_open
  fault+29.9s mvkrz circuit breaker state changed provider=mock-a from=open to=half_open
  fault+29.9s tmpxn circuit breaker state changed provider=mock-a from=open to=half_open
  fault+29.9s lc7kr circuit breaker state changed provider=mock-b from=open to=half_open
  fault+30.0s x2tfc circuit breaker state changed provider=mock-b from=open to=half_open
  fault+30.0s x2tfc circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+30.0s mvkrz circuit breaker state changed provider=mock-b from=open to=half_open
  fault+30.0s tmpxn circuit breaker state changed provider=mock-b from=open to=half_open
  fault+30.0s tmpxn circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+30.1s mvkrz circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+30.1s lc7kr circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+30.1s lc7kr circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+30.1s mvkrz circuit breaker state changed provider=mock-b from=half_open to=closed
  fault+31.8s 9dvs7 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+32.1s 2zpgw limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+32.9s 9dvs7 limit store is back 
  fault+33.3s 2zpgw limit store is back 
  fault+34.6s 2zpgw limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+35.6s 2zpgw limit store is back 
  fault+116.7s 6grbr limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+117.8s 6grbr limit store is back 
  fault+120.1s 2zpgw limit store is down fail_open=True error=read tcp 10.244.1.65:48098->10.96.157.135:6379: i/o timeout
  fault+120.1s n7qqc limit store is down fail_open=True error=read tcp 10.244.1.61:34398->10.96.157.135:6379: i/o timeout
  fault+120.1s 6grbr limit store is down fail_open=True error=read tcp 10.244.1.63:55826->10.96.157.135:6379: i/o timeout
  fault+120.1s cc5jh limit store is down fail_open=True error=read tcp 10.244.1.64:55090->10.96.157.135:6379: i/o timeout
  fault+120.1s 9dvs7 limit store is down fail_open=True error=read tcp 10.244.1.58:32994->10.96.157.135:6379: i/o timeout
  fault+120.1s x2tfc limit store is down fail_open=True error=read tcp 10.244.1.55:45286->10.96.157.135:6379: i/o timeout
  fault+120.1s tmpxn limit store is down fail_open=True error=read tcp 10.244.1.56:53116->10.96.157.135:6379: i/o timeout
  fault+120.1s 2zpgw limit store is back 
  fault+120.1s x2tfc limit store is back 
  fault+120.1s mvkrz limit store is down fail_open=True error=read tcp 10.244.1.54:58592->10.96.157.135:6379: i/o timeout
  fault+120.1s mvkrz limit store is back 
  fault+120.1s 9dvs7 limit store is back 
  fault+120.1s tmpxn limit store is back 
  fault+120.1s 8k49t limit store is down fail_open=True error=read tcp 10.244.1.66:49912->10.96.157.135:6379: i/o timeout
  fault+120.2s cc5jh limit store is back 
  fault+121.2s n7qqc limit store is back 
  fault+121.2s 6grbr limit store is back 
  fault+121.2s 8k49t limit store is back 
  fault+126.7s cc5jh limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+126.7s cc5jh limit store is back 
  fault+131.8s cc5jh limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+131.8s cc5jh limit store is back 
  fault+143.4s cc5jh limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+143.5s cc5jh limit store is back 
  fault+143.5s cc5jh limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+143.5s cc5jh limit store is back 
  fault+143.5s cc5jh limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+143.7s n7qqc limit store is down fail_open=True error=read tcp 10.244.1.61:58526->10.96.157.135:6379: i/o timeout
  fault+143.7s mvkrz limit store is down fail_open=True error=read tcp 10.244.1.54:44864->10.96.157.135:6379: i/o timeout
  fault+143.7s 8k49t limit store is down fail_open=True error=read tcp 10.244.1.66:44254->10.96.157.135:6379: i/o timeout
  fault+143.7s mvkrz limit store is back 
  fault+143.7s 8k49t limit store is back 
  fault+143.7s n7qqc limit store is back 
  fault+143.7s x2tfc limit store is down fail_open=True error=read tcp 10.244.1.55:38508->10.96.157.135:6379: i/o timeout
  fault+143.7s mvkrz limit store is down fail_open=True error=read tcp 10.244.1.54:58626->10.96.157.135:6379: i/o timeout
  fault+143.7s cc5jh limit store is back 
  fault+143.7s tmpxn limit store is down fail_open=True error=read tcp 10.244.1.56:53136->10.96.157.135:6379: i/o timeout
  fault+143.7s 6grbr limit store is down fail_open=True error=read tcp 10.244.1.63:40316->10.96.157.135:6379: i/o timeout
  fault+143.7s cc5jh limit store is down fail_open=True error=i/o timeout
  fault+143.7s n7qqc limit store is down fail_open=True error=read tcp 10.244.1.61:58498->10.96.157.135:6379: i/o timeout
  fault+143.8s 9dvs7 limit store is down fail_open=True error=read tcp 10.244.1.58:45442->10.96.157.135:6379: i/o timeout
  fault+143.8s 2zpgw limit store is down fail_open=True error=read tcp 10.244.1.65:48082->10.96.157.135:6379: i/o timeout
  fault+143.8s 8k49t limit store is down fail_open=True error=read tcp 10.244.1.66:44266->10.96.157.135:6379: i/o timeout
  fault+144.0s lc7kr limit store is down fail_open=True error=read tcp 10.244.1.57:60170->10.96.157.135:6379: i/o timeout
  fault+144.1s lc7kr limit store is back 
  fault+144.2s 2zpgw limit store is back 
  fault+144.2s 2zpgw limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+145.3s cc5jh limit store is back 
  fault+145.4s x2tfc limit store is back 
  fault+145.4s 6grbr limit store is back 
  fault+145.5s tmpxn limit store is back 
  fault+145.5s 8k49t limit store is back 
  fault+145.5s 9dvs7 limit store is back 
  fault+145.6s n7qqc limit store is back 
  fault+145.6s 2zpgw limit store is back 
  fault+146.6s mvkrz limit store is back 
  limit store is down: 38 times, first fault+1.7s, median fault+126.7s, last fault+144.2s
  circuit breaker state changed -> open: 10 times, first fault+1.8s, median fault+2.0s, last fault+2.1s
  limit store is back: 38 times, first fault+10.2s, median fault+126.7s, last fault+146.6s
  circuit breaker state changed -> half_open: 10 times, first fault+29.7s, median fault+29.9s, last fault+30.0s
  circuit breaker state changed -> closed: 7 times, first fault+29.9s, median fault+30.1s, last fault+30.1s
```
</details>

<details><summary>Run with the fix: pod start times, breaker state and alerts a few minutes after the drain</summary>

```
fault at 02:03:51 UTC
mock-a: pod llm-gateway-mock-a-c75df6d89-gqmtn created fault+1.2s, ready fault+7.2s
mock-b: pod llm-gateway-mock-b-698c785cd8-v5q4s created fault+1.2s, ready fault+7.2s
redis: pod llm-gateway-redis-79969dc88-9j8n2 created fault+1.2s, ready fault+8.2s
breaker state now (2 = open):
   llm-gateway-64887b7565-x2tfc mock-b 1
   llm-gateway-64887b7565-tmpxn mock-b 1
   llm-gateway-64887b7565-9dvs7 mock-b 1
alerts firing now:
   GatewayAvailabilityBudgetBurnFast  firing 2026-11-30T02:04:30.007249127Z
   GatewayAvailabilityBudgetBurnSlow  firing 2026-11-30T01:04:00.007249127Z
   AlertmanagerClusterCrashlooping  firing 2026-11-30T00:31:05.004291794Z
mock-b calls by that pod since the run (any traffic to the backup?):
   none
```
</details>
