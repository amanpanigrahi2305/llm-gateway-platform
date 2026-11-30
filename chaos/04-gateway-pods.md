# Chaos 4: gateway pods go away under load

Script: `chaos/04-gateway-pods.sh`, three runs on 2026-11-30 from 00:51 UTC
(kind, Argo CD release `gitops-5`, 10 gateway pods managed by Argo Rollouts,
PDB `maxUnavailable: 1`, mock providers only).

## Hypothesis

Written before the runs.

- **Evict all 10 pods with the PDB** (`maxUnavailable: 1`), as a node drain
  or cluster upgrade would: the API server accepts one eviction at a time and
  refuses the rest (HTTP 429) until the replacement pod is ready. Each
  stopping pod turns `/readyz` to 503, keeps serving for 5 s, then finishes
  its open requests. **No request fails**, at least 9 pods are always ready,
  and the whole replacement takes roughly 10 × (time for a new pod to be
  ready).
- **The same without the PDB:** all 10 pods get SIGTERM at once and all turn
  unready within one readiness period (2 s). The new pods need a few seconds
  to start, so for a moment the Service has **no ready pod** and requests
  fail (connection refused or reset) for a few seconds. This is what the PDB
  is for.
- **Force-delete 5 pods** (no grace period, like a crash or a lost node; a PDB
  never applies): requests open on those pods fail at once (connection
  reset), and a few more fail until kube-proxy removes the dead pods.
  Expected: a short burst, **tens of failed requests in about 1–2 s**, then
  the other 5 pods carry the load until the replacements are ready.

## Method

- k6 `loadtest/steady.js`, 100 normal requests/s from the host through the
  NodePort, for 150 s; the fault at t=30 s. Ready gateway pods are counted
  every second.
- `MODE=evict-pdb`: all 10 pods are evicted at once through the Eviction API,
  each retried every second while the PDB refuses (HTTP 429), as `kubectl
  drain` does.
- `MODE=evict-nopdb`: the same with the PDB deleted. Argo CD's auto-sync is
  paused first (or it would put the PDB back) and both are restored at the
  end (`kubectl apply -f deploy/gitops/application.yaml`); the next run
  checked: auto-sync on, PDB `maxUnavailable=1`.
- `MODE=kill`: 5 pods force-deleted (`--grace-period=0 --force`).

## Result

| | evict, with PDB | evict, no PDB | force-delete 5 |
|---|---|---|---|
| requests in the run | 14,958 | 14,695 | 15,001 |
| **failed** | **0** | **247** (connection refused) | **12** (8 connection errors, 4 refused) |
| failures between | - | fault+5.3 s and +7.9 s | fault+0.6 s and +1.4 s |
| fewest ready pods | **9** | **0**, for about 2–3 s | 5 |
| all 10 new pods ready after | 103 s | 18 s | 11 s |
| PDB refusals per pod | 0 to 14 (78 in total) | - | - |
| client p95 / max during the change | 588 ms / 3.87 s | 5.18 s / 6.02 s | 231 ms / 520 ms |

- **The PDB did its job.** With it, the evictions went one by one (the API
  server answered 429 to the others until the replacement was ready), at
  least 9 pods were always ready, and no request failed. Without it, all 10
  pods turned unready within one readiness period, the Service had no ready
  pod from about fault+5 s to fault+8 s, and kube-proxy refused 247
  connections: 14% of the requests in that 18 s window. A crash (force
  delete, where no PDB applies) cost 12 requests in under a second: the ones
  open on the killed pods plus a few sent before kube-proxy dropped them.
- **Price of the PDB: time.** Replacing 10 pods one at a time took 94 s of
  evictions (about 9 s per pod: the new pod must be ready before the next
  eviction is allowed), against 3 s without it.

- **Not in the hypothesis: everything got slower while pods were replaced.**
  With the PDB, no request failed, but 211 took over 1 s (max 3.87 s), from
  fault+6.7 s to fault+39.9 s. Prometheus shows that it was not only the
  gateway: in 30-second windows the gateway's own time (overhead p95) went
  from 3–9 ms to 31–190 ms, and **the mock's answers** from about 100–240 ms
  to 410–834 ms (p95), and one pod briefly lost Redis (`LimitStoreDown`
  pending at fault+39 s). Pod starts, readiness checks and the kube-proxy rule
  updates that come with every endpoint change all share the laptop's CPU
  with the mocks and the gateway. The same pattern (gateway and mock slow
  together) shows in the force-delete run before its fault, while a `go
  build` ran on the laptop. To check again on EKS, where pods start on other
  machines' CPUs (Phase 6b).
- Without the PDB, besides the refused connections: the requests that
  started in the new pods' first seconds took about 5 s (p50 4.93 s in that
  5-second bucket). 5 s is the kind first-token timeout, so these were
  probably first tries on mock-a that timed out on brand-new pods; Prometheus
  cannot confirm it, because `increase()` does not see the first increments
  of a new pod's counters. A second slow stretch at fault+60–75 s
  (mock-a p95 4.28 s, Redis timeouts, `ProviderCircuitOpen{mock-a}` pending)
  matches the short network stalls seen in chaos 3 and 5.

- No gateway alert fired in any mode, which is right for these blips
  (`LimitStoreDown` and `ProviderCircuitOpen` went pending for a moment; see
  above). The slow stretch at t=0–15 s of the force-delete run is before the
  fault; a `go build` and `go test` on the same laptop ended 6 s into that
  run, so it is not a clean baseline.

## Fix

None needed for the gateway: the PDB, the 5 s drain delay and fast pod
start-up behave as designed. What the runs say for operations: never delete
the PDB to speed up a drain (247 failed requests in 3 s here), and expect a
10-pod drain to take about 1.5 minutes per node.

<details><summary>Raw output, evict with the PDB</summary>

```
## Chaos 4 (evict-pdb): 100 req/s for 150 s; 10 of 10 gateway pods ready
PDB: maxUnavailable=1
  [t=29s] fault: eviction of all 10 pods requested
  [t=123s] note: all 10 evictions accepted
  [t=132s] recover: 10 new pods ready, no old pod left
## Result (14,958 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 30 | 3,046 | 0 (0.00%) | - | 102 ms | 173 ms | 522 ms | 728 ms |
| during | 102 | 10,770 | 0 (0.00%) | - | 137 ms | 588 ms | 1.20 s | 3.87 s |
| after | 10 | 1,142 | 0 (0.00%) | - | 100 ms | 106 ms | 118 ms | 172 ms |

no failed requests after the fault started
requests over 1 s: 211, started from fault+6.7s to fault+39.9s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 380 | 0 | 112 ms | 570 ms | 728 ms |  |
| 5 | 500 | 0 | 99 ms | 103 ms | 167 ms |  |
| 10 | 500 | 0 | 102 ms | 135 ms | 222 ms |  |
| 15 | 500 | 0 | 105 ms | 142 ms | 186 ms |  |
| 20 | 601 | 0 | 103 ms | 144 ms | 307 ms |  |
| 25 | 586 | 0 | 103 ms | 141 ms | 236 ms | fault: eviction of all 10 pods requested |
| 30 | 500 | 0 | 139 ms | 259 ms | 416 ms |  |
| 35 | 477 | 0 | 616 ms | 1.49 s | 3.87 s |  |
| 40 | 492 | 0 | 368 ms | 878 ms | 1.43 s |  |
| 45 | 500 | 0 | 152 ms | 269 ms | 327 ms |  |
| 50 | 697 | 0 | 124 ms | 218 ms | 442 ms |  |
| 55 | 499 | 0 | 192 ms | 427 ms | 978 ms |  |
| 60 | 500 | 0 | 220 ms | 432 ms | 751 ms |  |
| 65 | 489 | 0 | 454 ms | 1.30 s | 1.99 s |  |
| 70 | 500 | 0 | 173 ms | 523 ms | 771 ms |  |
| 75 | 500 | 0 | 190 ms | 309 ms | 454 ms |  |
| 80 | 688 | 0 | 128 ms | 215 ms | 301 ms |  |
| 85 | 500 | 0 | 118 ms | 182 ms | 268 ms |  |
| 90 | 500 | 0 | 151 ms | 342 ms | 669 ms |  |
| 95 | 500 | 0 | 121 ms | 176 ms | 302 ms |  |
| 100 | 500 | 0 | 109 ms | 141 ms | 188 ms |  |
| 105 | 677 | 0 | 102 ms | 158 ms | 253 ms |  |
| 110 | 516 | 0 | 115 ms | 219 ms | 321 ms |  |
| 115 | 502 | 0 | 128 ms | 309 ms | 593 ms |  |
| 120 | 500 | 0 | 117 ms | 168 ms | 269 ms | note: all 10 evictions accepted |
| 125 | 499 | 0 | 103 ms | 125 ms | 160 ms |  |
| 130 | 500 | 0 | 101 ms | 113 ms | 139 ms | recover: 10 new pods ready, no old pod left |
| 135 | 691 | 0 | 100 ms | 107 ms | 172 ms |  |
| 140 | 164 | 0 | 100 ms | 102 ms | 105 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+39s, gone at fault+52s

ready gateway pods after the fault: lowest 9 (first at fault+10s)
eviction refusals (HTTP 429 from the PDB) per pod: 0 3 5 6 7 9 10 11 13 14 
```
</details>

<details><summary>Prometheus: where the time went, evict with the PDB</summary>

```
window: fault-30s .. recover+60s (192 s); fault at t=30s
provider calls by result over the window (lower bound):
  mock-a ok: 15191
15-second profile (time = seconds from the fault; rates over the 30 s before):
    -30s  overhead p95=-  upstream p95[mock-a]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    -15s  overhead p95=89ms  upstream p95[mock-a]=589ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
     +0s  overhead p95=9ms  upstream p95[mock-a]=220ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +15s  overhead p95=31ms  upstream p95[mock-a]=410ms  limit store up (min)=0  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +30s  overhead p95=118ms  upstream p95[mock-a]=834ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +45s  overhead p95=190ms  upstream p95[mock-a]=684ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +60s  overhead p95=97ms  upstream p95[mock-a]=343ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +75s  overhead p95=45ms  upstream p95[mock-a]=241ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +90s  overhead p95=26ms  upstream p95[mock-a]=236ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
   +105s  overhead p95=39ms  upstream p95[mock-a]=242ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
   +120s  overhead p95=6ms  upstream p95[mock-a]=202ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
   +135s  overhead p95=3ms  upstream p95[mock-a]=99ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
   +150s  overhead p95=-  upstream p95[mock-a]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
```
</details>

<details><summary>Raw output, evict without the PDB</summary>

```
Argo CD auto-sync paused, PDB deleted
## Chaos 4 (evict-nopdb): 100 req/s for 150 s; 10 of 10 gateway pods ready
PDB: none
  [t=28s] fault: eviction of all 10 pods requested
  [t=31s] note: all 10 evictions accepted
  [t=46s] recover: 10 new pods ready, no old pod left
## Result (14,695 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 29 | 2,927 | 0 (0.00%) | - | 101 ms | 248 ms | 401 ms | 690 ms |
| during | 18 | 1,728 | 247 (14.29%) | conn_refused=247 | 155 ms | 5.18 s | 5.63 s | 6.02 s |
| after | 95 | 10,040 | 0 (0.00%) | - | 102 ms | 2.51 s | 4.74 s | 9.97 s |

failed requests started from fault+5.3s to fault+7.9s
requests over 1 s: 1,427, started from fault+5.3s to fault+74.0s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 420 | 0 | 128 ms | 406 ms | 690 ms |  |
| 5 | 616 | 0 | 133 ms | 315 ms | 619 ms |  |
| 10 | 499 | 0 | 100 ms | 110 ms | 141 ms |  |
| 15 | 501 | 0 | 101 ms | 112 ms | 130 ms |  |
| 20 | 499 | 0 | 100 ms | 103 ms | 121 ms |  |
| 25 | 501 | 0 | 100 ms | 106 ms | 115 ms | fault: eviction of all 10 pods requested |
| 30 | 690 | conn_refused=80 | 146 ms | 1.09 s | 1.20 s | note: all 10 evictions accepted |
| 35 | 328 | conn_refused=167 | 4.93 s | 5.64 s | 6.02 s |  |
| 40 | 425 | 0 | 171 ms | 3.86 s | 4.21 s |  |
| 45 | 498 | 0 | 101 ms | 143 ms | 179 ms | recover: 10 new pods ready, no old pod left |
| 50 | 502 | 0 | 101 ms | 117 ms | 153 ms |  |
| 55 | 500 | 0 | 100 ms | 104 ms | 114 ms |  |
| 60 | 696 | 0 | 100 ms | 108 ms | 137 ms |  |
| 65 | 500 | 0 | 100 ms | 109 ms | 126 ms |  |
| 70 | 500 | 0 | 101 ms | 141 ms | 306 ms |  |
| 75 | 500 | 0 | 103 ms | 123 ms | 147 ms |  |
| 80 | 499 | 0 | 101 ms | 121 ms | 162 ms |  |
| 85 | 588 | 0 | 118 ms | 237 ms | 646 ms |  |
| 90 | 552 | 0 | 2.74 s | 5.67 s | 9.97 s |  |
| 95 | 494 | 0 | 1.98 s | 4.92 s | 7.48 s |  |
| 100 | 501 | 0 | 445 ms | 2.51 s | 3.29 s |  |
| 105 | 500 | 0 | 118 ms | 192 ms | 271 ms |  |
| 110 | 500 | 0 | 107 ms | 129 ms | 159 ms |  |
| 115 | 697 | 0 | 101 ms | 114 ms | 154 ms |  |
| 120 | 500 | 0 | 103 ms | 119 ms | 141 ms |  |
| 125 | 500 | 0 | 101 ms | 108 ms | 132 ms |  |
| 130 | 500 | 0 | 100 ms | 104 ms | 112 ms |  |
| 135 | 500 | 0 | 101 ms | 108 ms | 121 ms |  |
| 140 | 189 | 0 | 101 ms | 110 ms | 149 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+89s, gone at fault+97s
- ProviderCircuitOpen{provider=mock-a}: pending at fault+97s, gone at fault+127s

ready gateway pods after the fault: lowest 0 (first at fault+5s)
no ready pod for about 2 s (fault+5s to fault+8s)
eviction refusals (HTTP 429 from the PDB) per pod: 0 0 0 0 0 0 0 0 0 0 
restored: Argo CD auto-sync on, PDB 1 max unavailable
```
</details>

<details><summary>Prometheus: where the time went, evict without the PDB</summary>

```
window: fault-30s .. recover+60s (107 s); fault at t=29s
provider calls by result over the window (lower bound):
  mock-a ok: 9261
15-second profile (time = seconds from the fault; rates over the 30 s before):
    -30s  overhead p95=-  upstream p95[mock-a]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    -15s  overhead p95=134ms  upstream p95[mock-a]=249ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
     +0s  overhead p95=42ms  upstream p95[mock-a]=236ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +15s  overhead p95=4ms  upstream p95[mock-a]=153ms
    +30s  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +45s  overhead p95=4ms  upstream p95[mock-a]=178ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +60s  overhead p95=6ms  upstream p95[mock-a]=203ms  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +75s  overhead p95=93ms  upstream p95[mock-a]=4.28s  limit store up (min)=0  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
```
</details>

<details><summary>Raw output, force-delete 5 pods</summary>

```
## Chaos 4 (kill): 100 req/s for 150 s; 10 of 10 gateway pods ready
PDB: maxUnavailable=1
  [t=32s] fault: force-deleted 5 pods: llm-gateway-9f6c7797d-7x85p llm-gateway-9f6c7797d-8ljrk llm-gateway-9f6c7797d-cddvf llm-gateway-9f6c7797d-gg5wc llm-gateway-9f6c7797d-gg74j 
  [t=43s] recover: 10 new pods ready, no old pod left
## Result (15,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 33 | 3,305 | 0 (0.00%) | - | 106 ms | 467 ms | 956 ms | 1.25 s |
| during | 11 | 1,051 | 12 (1.14%) | conn_error=8, conn_refused=4 | 111 ms | 231 ms | 330 ms | 520 ms |
| after | 99 | 10,645 | 0 (0.00%) | - | 101 ms | 127 ms | 166 ms | 330 ms |

failed requests started from fault+0.6s to fault+1.4s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 330 | 0 | 143 ms | 467 ms | 691 ms |  |
| 5 | 499 | 0 | 281 ms | 993 ms | 1.25 s |  |
| 10 | 500 | 0 | 113 ms | 430 ms | 655 ms |  |
| 15 | 501 | 0 | 101 ms | 121 ms | 175 ms |  |
| 20 | 690 | 0 | 101 ms | 115 ms | 169 ms |  |
| 25 | 500 | 0 | 101 ms | 117 ms | 144 ms |  |
| 30 | 500 | conn_error=8, conn_refused=4 | 129 ms | 272 ms | 520 ms | fault: force-deleted 5 pods: llm-gateway-9f6c7797d-7x85p llm-gateway-9f6c7797d-8ljrk llm-gateway-9f6c7797d-cddvf llm-gateway-9f6c7797d-gg5wc llm-gateway-9f6c7797d-gg74j |
| 35 | 500 | 0 | 124 ms | 219 ms | 304 ms |  |
| 40 | 500 | 0 | 102 ms | 115 ms | 148 ms | recover: 10 new pods ready, no old pod left |
| 45 | 573 | 0 | 103 ms | 122 ms | 154 ms |  |
| 50 | 626 | 0 | 101 ms | 112 ms | 160 ms |  |
| 55 | 500 | 0 | 100 ms | 107 ms | 199 ms |  |
| 60 | 500 | 0 | 102 ms | 151 ms | 200 ms |  |
| 65 | 500 | 0 | 102 ms | 122 ms | 158 ms |  |
| 70 | 500 | 0 | 100 ms | 105 ms | 126 ms |  |
| 75 | 689 | 0 | 100 ms | 107 ms | 165 ms |  |
| 80 | 500 | 0 | 103 ms | 129 ms | 166 ms |  |
| 85 | 500 | 0 | 104 ms | 177 ms | 330 ms |  |
| 90 | 500 | 0 | 103 ms | 139 ms | 191 ms |  |
| 95 | 500 | 0 | 103 ms | 128 ms | 185 ms |  |
| 100 | 500 | 0 | 101 ms | 112 ms | 138 ms |  |
| 105 | 701 | 0 | 102 ms | 172 ms | 261 ms |  |
| 110 | 499 | 0 | 101 ms | 121 ms | 153 ms |  |
| 115 | 501 | 0 | 100 ms | 104 ms | 134 ms |  |
| 120 | 500 | 0 | 100 ms | 103 ms | 113 ms |  |
| 125 | 499 | 0 | 100 ms | 109 ms | 144 ms |  |
| 130 | 648 | 0 | 100 ms | 105 ms | 138 ms |  |
| 135 | 533 | 0 | 101 ms | 115 ms | 165 ms |  |
| 140 | 212 | 0 | 101 ms | 110 ms | 159 ms |  |

### Alerts (polled every 10 s)

no gateway alert went pending or fired

ready gateway pods after the fault: lowest 5 (first at fault+0s)
```
</details>

<details><summary>Prometheus: where the time went, force-delete</summary>

```
window: fault-30s .. recover+60s (100 s); fault at t=33s
provider calls by result over the window (lower bound):
  mock-a ok: 11213
  mock-a timeout: 0
  mock-b ok: 0
15-second profile (time = seconds from the fault; rates over the 30 s before):
    -30s  overhead p95=40ms  upstream p95[mock-a]=725ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    -15s  overhead p95=163ms  upstream p95[mock-a]=623ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
     +0s  overhead p95=35ms  upstream p95[mock-a]=295ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +15s  overhead p95=42ms  upstream p95[mock-a]=236ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +30s  overhead p95=13ms  upstream p95[mock-a]=227ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +45s  overhead p95=5ms  upstream p95[mock-a]=193ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
    +60s  overhead p95=6ms  upstream p95[mock-a]=205ms  upstream p95[mock-b]=-  limit store up (min)=1  breaker open (max)[mock-a]=0  breaker open (max)[mock-b]=0  breaker open (max)[mock-flaky]=0
```
</details>
