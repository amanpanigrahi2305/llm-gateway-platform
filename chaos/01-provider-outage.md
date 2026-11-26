# Chaos 1: primary provider outage

Script: `chaos/01-provider-outage.sh` (run on 2026-11-26, kind, Argo CD release
`gitops-1` = code of 886c4ee, 10 gateway pods, mock providers only). The fix
found by chaos 2 (b88d767) does not change this path: a 503 is retried and
failed over the same way.

## Hypothesis

When mock-a (the first target of alias `fast`) answers every call with 503,
each request fails over to mock-b inside the gateway, so **clients see no
errors**. Each pod's circuit breaker for mock-a opens after 5 failures in a
row; after that, requests skip mock-a and pay no extra latency. Every 30 s one
probe tries mock-a and fails. `ProviderCircuitOpen` fires about 1 minute after
the breakers open. When mock-a recovers, the next probe closes the breaker
(within 30 s).

## Method

- k6 `loadtest/steady.js`, 100 requests/s (open model) from the host through
  the NodePort, for 330 s; every request recorded.
- At t=32 s: `PATCH /admin/settings {"outage": true}` on mock-a. At t=223 s:
  outage off. The outage lasted 191 s.
- Gateway alerts polled from Prometheus every 10 s; breaker changes from the
  gateway logs; counters from Prometheus.

## Result

| | before | during the outage | after |
|---|---|---|---|
| requests | 2,819 | 17,809 | 12,315 |
| failed | 0 | **0** | 0 |
| p50 / p95 / p99 | 107 ms / 933 ms / 2.35 s | 106 / 111 / 152 ms | 105 / 108 / 120 ms |

- **0 of 32,943 requests failed.** The only failed calls were the 102 mock-a
  calls that opened the breakers and the probes (`upstream_requests_total`
  result=temporary); clients never saw them. 18,750 requests were served by
  mock-b after a failover.
- **All 10 breakers opened within 0.9 s** of the outage start. Each pod then
  probed mock-a every ~32.3 s (30 s cool-down plus the time to the next
  request): 6 probes per pod, all failed, each reopening the breaker.
- **Recovery:** mock-a came back at fault+191 s; the breakers closed at
  fault+194.0 s to fault+195.4 s, on their next probe. That was lucky timing:
  the probe cycle means up to ~32 s of traffic can stay on the fallback after a
  recovery.
- **Alert:** `ProviderCircuitOpen{provider=mock-a}` pending at fault+15 s,
  **firing at fault+72 s** (it has `for: 1m`), gone at fault+239 s (44 s after
  the last breaker closed: scrape interval plus rule evaluation).
- The availability SLO did not move: nothing failed.

The hypothesis held.

**Latency spikes not caused by the fault.** In every phase, including before
the fault, a few requests took 1–2.4 s, in bursts about every 32 s (the p95 of
the "before" phase also includes the first 10 s of load, when the pods' idle
connections were opened). The gateway's own request logs show no request over
1 s after the first 11 s of load, so this time is spent outside the gateway
process, in the network path on this laptop. Checked and ruled out: a pause of
the whole VM (a 10 ms timer loop saw 0 stalls over 200 ms in 100 s), new
connections (k6 connect time ~0 ms for the slow requests), and kube-proxy rule
syncs (0.1–1 s, only when endpoints change). The same ~2.3 s maximum shows up in
the in-cluster capacity runs (`docs/evidence/phase5-capacity.md`). Not found
yet; it is the same before, during and after every fault, so it does not change
the results here.

## Fix

None needed. Two notes for later:

- The breaker's fixed 30 s cool-down keeps traffic on the fallback for up to
  ~32 s after a recovery. With a fallback at the same price that is fine; with
  a more expensive fallback, a shorter cool-down or a probe on a timer (not on
  the next request) would be worth it.
- `ProviderCircuitOpen` needs about 70 s to fire and 45 s to clear. That is a
  ticket-level signal, as intended (users were not affected).

<details><summary>Raw output of the run</summary>

```
## Chaos 1: primary provider outage (100 req/s for 330 s)
  [t=32s] fault: mock-a outage on (every call gets 503)
  [t=223s] recover: mock-a outage off
## Result (32,943 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 32 | 2,819 | 0 (0.00%) | - | 107 ms | 933 ms | 2.35 s | 3.87 s |
| during | 191 | 17,809 | 0 (0.00%) | - | 106 ms | 111 ms | 152 ms | 2.35 s |
| after | 132 | 12,315 | 0 (0.00%) | - | 105 ms | 108 ms | 120 ms | 2.36 s |

no failed requests after the fault started
requests over 1 s: 168, started from fault+22.7s to fault+313.9s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 355 | 0 | 109 ms | 321 ms | 462 ms |  |
| 5 | 493 | 0 | 114 ms | 2.40 s | 3.87 s |  |
| 10 | 450 | 0 | 137 ms | 1.03 s | 2.64 s |  |
| 15 | 500 | 0 | 106 ms | 112 ms | 139 ms |  |
| 20 | 305 | 0 | 107 ms | 965 ms | 2.30 s |  |
| 25 | 476 | 0 | 106 ms | 110 ms | 139 ms |  |
| 30 | 500 | 0 | 106 ms | 127 ms | 205 ms | fault: mock-a outage on (every call gets 503) |
| 35 | 500 | 0 | 106 ms | 124 ms | 272 ms |  |
| 40 | 500 | 0 | 107 ms | 117 ms | 150 ms |  |
| 45 | 500 | 0 | 106 ms | 107 ms | 117 ms |  |
| 50 | 500 | 0 | 106 ms | 118 ms | 152 ms |  |
| 55 | 276 | 0 | 106 ms | 1.01 s | 2.34 s |  |
| 60 | 500 | 0 | 106 ms | 108 ms | 208 ms |  |
| 65 | 500 | 0 | 106 ms | 108 ms | 204 ms |  |
| 70 | 500 | 0 | 106 ms | 107 ms | 118 ms |  |
| 75 | 500 | 0 | 106 ms | 108 ms | 125 ms |  |
| 80 | 500 | 0 | 106 ms | 107 ms | 114 ms |  |
| 85 | 278 | 0 | 105 ms | 1.01 s | 2.33 s |  |
| 90 | 499 | 0 | 105 ms | 107 ms | 110 ms |  |
| 95 | 500 | 0 | 106 ms | 110 ms | 195 ms |  |
| 100 | 501 | 0 | 105 ms | 108 ms | 129 ms |  |
| 105 | 500 | 0 | 106 ms | 108 ms | 114 ms |  |
| 110 | 499 | 0 | 107 ms | 121 ms | 150 ms |  |
| 115 | 465 | 0 | 106 ms | 111 ms | 2.34 s |  |
| 120 | 312 | 0 | 105 ms | 107 ms | 1.43 s |  |
| 125 | 500 | 0 | 105 ms | 107 ms | 189 ms |  |
| 130 | 500 | 0 | 105 ms | 107 ms | 181 ms |  |
| 135 | 500 | 0 | 105 ms | 107 ms | 111 ms |  |
| 140 | 500 | 0 | 105 ms | 108 ms | 122 ms |  |
| 145 | 500 | 0 | 105 ms | 107 ms | 113 ms |  |
| 150 | 275 | 0 | 106 ms | 948 ms | 1.52 s |  |
| 155 | 500 | 0 | 106 ms | 111 ms | 137 ms |  |
| 160 | 500 | 0 | 106 ms | 107 ms | 201 ms |  |
| 165 | 500 | 0 | 106 ms | 107 ms | 124 ms |  |
| 170 | 500 | 0 | 106 ms | 111 ms | 184 ms |  |
| 175 | 500 | 0 | 106 ms | 110 ms | 137 ms |  |
| 180 | 417 | 0 | 105 ms | 107 ms | 2.26 s |  |
| 185 | 368 | 0 | 106 ms | 111 ms | 1.43 s |  |
| 190 | 500 | 0 | 106 ms | 121 ms | 203 ms |  |
| 195 | 500 | 0 | 106 ms | 115 ms | 245 ms |  |
| 200 | 500 | 0 | 106 ms | 109 ms | 118 ms |  |
| 205 | 500 | 0 | 105 ms | 108 ms | 119 ms |  |
| 210 | 500 | 0 | 105 ms | 109 ms | 136 ms |  |
| 215 | 276 | 0 | 105 ms | 1.02 s | 2.35 s |  |
| 220 | 500 | 0 | 105 ms | 106 ms | 116 ms | recover: mock-a outage off |
| 225 | 500 | 0 | 105 ms | 110 ms | 131 ms |  |
| 230 | 500 | 0 | 105 ms | 110 ms | 147 ms |  |
| 235 | 500 | 0 | 105 ms | 108 ms | 113 ms |  |
| 240 | 500 | 0 | 105 ms | 107 ms | 123 ms |  |
| 245 | 363 | 0 | 105 ms | 1.04 s | 2.36 s |  |
| 250 | 411 | 0 | 105 ms | 107 ms | 112 ms |  |
| 255 | 500 | 0 | 105 ms | 106 ms | 134 ms |  |
| 260 | 500 | 0 | 105 ms | 106 ms | 135 ms |  |
| 265 | 500 | 0 | 105 ms | 106 ms | 114 ms |  |
| 270 | 500 | 0 | 105 ms | 107 ms | 111 ms |  |
| 275 | 500 | 0 | 106 ms | 107 ms | 113 ms |  |
| 280 | 276 | 0 | 106 ms | 1.04 s | 1.41 s |  |
| 285 | 500 | 0 | 106 ms | 107 ms | 125 ms |  |
| 290 | 500 | 0 | 105 ms | 107 ms | 111 ms |  |
| 295 | 500 | 0 | 105 ms | 108 ms | 126 ms |  |
| 300 | 500 | 0 | 105 ms | 107 ms | 110 ms |  |
| 305 | 500 | 0 | 105 ms | 107 ms | 109 ms |  |
| 310 | 315 | 0 | 105 ms | 1.01 s | 2.33 s |  |
| 315 | 462 | 0 | 105 ms | 108 ms | 129 ms |  |
| 320 | 500 | 0 | 106 ms | 110 ms | 148 ms |  |
| 325 | 500 | 0 | 105 ms | 107 ms | 132 ms |  |
| 330 | 500 | 0 | 105 ms | 107 ms | 116 ms |  |
| 335 | 500 | 0 | 105 ms | 107 ms | 117 ms |  |
| 340 | 500 | 0 | 105 ms | 107 ms | 116 ms |  |
| 345 | 278 | 0 | 105 ms | 997 ms | 1.44 s |  |
| 350 | 500 | 0 | 106 ms | 109 ms | 129 ms |  |
| 355 | 93 | 0 | 105 ms | 107 ms | 112 ms |  |

### Alerts (polled every 10 s)

- ProviderCircuitOpen{provider=mock-a}: pending at fault+15s, firing at fault+72s, gone at fault+239s

### Breaker changes in the gateway logs (10 pods, one breaker per provider each)
  fault+0.0s wvvdj circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.1s nx85g circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.2s dmc67 circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.2s wbkfq circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.2s szbdt circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.4s cprq9 circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.4s hkt58 circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.5s zjpbg circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.6s lmphl circuit breaker state changed provider=mock-a from=closed to=open
  fault+0.9s w7q8x circuit breaker state changed provider=mock-a from=closed to=open
  fault+32.4s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.4s nx85g circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.4s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.4s dmc67 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.5s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.5s wvvdj circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.6s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.6s wbkfq circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.7s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.7s cprq9 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.7s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.7s szbdt circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.8s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.8s lmphl circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.8s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.8s zjpbg circuit breaker state changed provider=mock-a from=half_open to=open
  fault+32.9s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+32.9s hkt58 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+33.5s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+33.5s w7q8x circuit breaker state changed provider=mock-a from=half_open to=open
  fault+64.7s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+64.7s nx85g circuit breaker state changed provider=mock-a from=half_open to=open
  fault+64.8s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+64.8s dmc67 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+64.8s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+64.8s wvvdj circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.0s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.0s wbkfq circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.0s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.0s szbdt circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.0s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.0s cprq9 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.1s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.1s lmphl circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.1s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.1s zjpbg circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.7s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.7s hkt58 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+65.7s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+65.7s w7q8x circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.0s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.0s dmc67 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.1s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.1s nx85g circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.3s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.3s wbkfq circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.3s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.4s cprq9 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.4s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.4s zjpbg circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.4s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.4s wvvdj circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.5s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.5s szbdt circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.6s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.6s lmphl circuit breaker state changed provider=mock-a from=half_open to=open
  fault+97.9s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+97.9s hkt58 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+98.0s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+98.0s w7q8x circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.3s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.3s dmc67 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.5s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.5s nx85g circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.5s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.5s wbkfq circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.7s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.7s zjpbg circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.7s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.8s cprq9 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+129.8s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+129.8s szbdt circuit breaker state changed provider=mock-a from=half_open to=open
  fault+130.0s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+130.0s lmphl circuit breaker state changed provider=mock-a from=half_open to=open
  fault+130.0s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+130.1s wvvdj circuit breaker state changed provider=mock-a from=half_open to=open
  fault+130.3s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+130.3s hkt58 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+130.3s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+130.3s w7q8x circuit breaker state changed provider=mock-a from=half_open to=open
  fault+161.6s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+161.6s dmc67 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+161.7s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+161.7s nx85g circuit breaker state changed provider=mock-a from=half_open to=open
  fault+161.8s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+161.9s wbkfq circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.0s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.0s zjpbg circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.0s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.0s cprq9 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.1s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.1s szbdt circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.2s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.2s wvvdj circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.5s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.5s lmphl circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.6s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.6s w7q8x circuit breaker state changed provider=mock-a from=half_open to=open
  fault+162.9s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+162.9s hkt58 circuit breaker state changed provider=mock-a from=half_open to=open
  fault+193.9s dmc67 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.0s dmc67 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.1s nx85g circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.2s wbkfq circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.2s nx85g circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.3s wbkfq circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.3s zjpbg circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.3s szbdt circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.4s zjpbg circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.4s szbdt circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.5s wvvdj circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.5s cprq9 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.6s wvvdj circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.6s cprq9 circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+194.8s lmphl circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.9s w7q8x circuit breaker state changed provider=mock-a from=open to=half_open
  fault+194.9s lmphl circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+195.0s w7q8x circuit breaker state changed provider=mock-a from=half_open to=closed
  fault+195.3s hkt58 circuit breaker state changed provider=mock-a from=open to=half_open
  fault+195.4s hkt58 circuit breaker state changed provider=mock-a from=half_open to=closed
  circuit breaker state changed -> open: 60 times, first fault+0.0s, median fault+97.0s, last fault+162.9s
  circuit breaker state changed -> half_open: 60 times, first fault+32.4s, median fault+129.3s, last fault+195.3s
  circuit breaker state changed -> closed: 10 times, first fault+194.0s, median fault+194.6s, last fault+195.4s

### Gateway counters over the test (Prometheus)
  sum by (provider, result) (round(increase(llm_gateway_upstream_requests_total[502s])))
    = {provider=mock-a,result=ok} 1.539e+04; {provider=mock-a,result=timeout} 0; {provider=mock-a,result=temporary} 102; {provider=mock-b,result=ok} 1.882e+04
  sum by (alias) (round(increase(llm_gateway_failovers_total[502s])))
    = {alias=fast} 1.875e+04
  sum by (provider, to) (round(increase(llm_gateway_circuit_breaker_transitions_total[502s])))
    = {provider=mock-a,to=open} 60; {provider=mock-a,to=closed} 10; {provider=mock-a,to=half_open} 60
```
</details>
