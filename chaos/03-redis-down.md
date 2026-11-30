# Chaos 3: limit store (Redis) down

Script: `chaos/03-redis-down.sh` (kind, Argo CD release, 10 gateway pods,
mock providers only). The kind release uses `limits.on_store_error:
fail_open`. Two modes:

- `MODE=hang`: Redis keeps its connections but answers nothing for 180 s
  (`CLIENT PAUSE 180000 ALL`), like a stuck or cut-off server. Run on
  `gitops-4` (code of b88d767), again on `gitops-5` with the backoff
  (f8130a1), and on `gitops-7` with the budget rebuild (1fc0b0d).
- `MODE=kill`: the Redis pod is deleted. Kubernetes starts a new, empty one
  (the dev Redis runs with persistence off: `--save "" --appendonly no`).

## Hypothesis

With fail open, **no request fails** while Redis is down. Each Redis call has
a 200 ms timeout and no retry, so a request pays at most about 200 ms extra,
and the gateway logs "limit store is down" once per pod, not once per
request. `LimitStoreDown` fires. Rate limits and budgets are not enforced
during the outage (that is the documented price of fail open). When Redis is
back, every pod logs "limit store is back" and limits work again.

## Method

- k6 `loadtest/steady.js`, 100 normal requests/s from the host through the
  NodePort, for 330 s, with the demo key (`sk-gw-local-demo-only`).
- At t=30 s the fault; in hang mode it ends by itself 180 s later.
- The demo key's spend counter for the day (`gw:usd:day:demo:<date>`, in
  nano-USD) is read before and after, and compared with the usage ledger in
  Postgres for the same time.
- Alerts, gateway log lines with "limit store is (down|back)", and gateway
  metrics as in chaos 1.

## Result, hang mode before the fix: no failures, but slow bursts

| | before | during (188 s) | after |
|---|---|---|---|
| requests | 3,073 | 17,555 | 12,373 |
| failed | 0 | 0 | 0 |
| p50 / p95 / p99 | 102 / 152 / 378 ms | 98 / **239** / **727 ms** | 99 / 107 / 157 ms |
| max | 2.30 s | **2.76 s** | 2.28 s |

- **No request failed**, as expected. `LimitStoreDown` was pending at
  fault+26 s, **firing at fault+86 s**, gone at fault+219 s.
- **The latency part of the hypothesis was wrong.** In the first ~15 s of the
  fault, requests paid much more than one 200 ms timeout: the 5-second bucket
  right after the fault had p50 554 ms and **p95 2.67 s** (max 2.76 s), the
  next one p95 598 ms. Around t=95–110 s there was a second slow stretch (p50
  133–140 ms, p95 up to 1.04 s, max 2.37 s).
- **Why:** every request still called Redis, waited for the read timeout, and
  then needed a new connection, which waited for the dial timeout. It got
  better only because the Redis client stops dialing for a while after 20
  failed dials in a row (a detail of the go-redis pool), and it came back when
  the pool tried again. That protects the gateway by luck, and not at all
  from a Redis that accepts connections but answers slowly.
- When the pause ended (fault+180.7 s to fault+182.0 s), the pods logged
  "limit store is back" / "is down" 47 times in about a second: the first
  dials after the pause still timed out while Redis worked through its
  backlog.
- The other slow buckets (t=5, 70, 135, 165, 200, 230 s: p95 about 1 s, max
  1.4–2.3 s) are the laptop's periodic ~2.3 s delay, also seen before the
  fault and in every other run (see chaos 1), not Redis.

### Fail open does not delay spend, it loses it

The demo key's day counter in Redis grew by **$0.210288** during the run.
The usage ledger (Postgres) has 33,001 rows for the demo key in the same run,
**$0.429013**, of which 17,554 rows and **$0.228202** fall inside the pause.
Spend during the outage was never added to the budget counter, not even after
Redis came back: the counter records about half of what the key really spent
in this run. A key could go past its daily budget by whatever it spends while
Redis is down, and the budget does not catch up later.

## Fix

f8130a1 `fix(limits): leave a failed limit store alone for a second`:

- After a store error, `Admit` applies the fail-open or fail-closed rule at
  once for `StoreBackoff` (1 s) without calling Redis. A stuck Redis now costs
  one timeout per pod per second instead of one per request.
- `Record` (in the background, off the request path) still tries every time.
- The first call after the backoff probes Redis; success logs "limit store is
  back" as before.
- Unit tests: inside the backoff the store is called once for three requests,
  in both modes; after it, once more.

The lost spend is not fixed: see "What is still not covered".

Released to kind as `gitops-5` (bd58fd5) through Argo CD: canary 10% → check
→ 50% → check → 100% in 95 s, both checks passed.

## Result, hang mode with the fix

Run on 2026-11-30 at 00:36 UTC, after the laptop's Docker Desktop had been
restarted.

| | before | during | after |
|---|---|---|---|
| requests | 3,249 | 17,842 | 11,899 |
| failed | 0 | 0 | 0 |
| p50 / p95 / p99 | 100 / 133 / 310 ms | 98 / **105** / **136 ms** | 100 / 129 / 501 ms |
| max | 671 ms | **563 ms** | 1.99 s |

- **The slow bursts are gone.** The worst 5-second bucket after the fault
  had p95 305 ms (2.67 s before the fix), the next one 219 ms, and from then
  on p95 stayed at 100–122 ms for the whole pause. Gateway overhead p95 over
  the test: 3.0 ms (4.2 ms before the fix).
- Each pod logged "limit store is down" once at fault+0.2 s and "is back"
  once at fault+181.7 s to fault+182.6 s: no flapping when the pause ended
  (47 down/back lines in about a second before the fix).
- `LimitStoreDown` pending at fault+22 s, **firing at fault+80 s**, gone at
  fault+216 s. 0 failed requests.
- **Still seen:** 36 requests took over 1 s (max 1.99 s), all started within
  0.7 s around fault+272 s, long after the pause. At that moment several pods
  logged `dial tcp: lookup llm-gateway-redis: i/o timeout` and dial timeouts:
  a short DNS and network stall inside kind, also seen 10 s before the fault
  in the first run and at fault+110 s in kill mode. The backoff starts only
  when the first error comes back; requests that are already waiting for a
  Redis connection wait up to go-redis's pool timeout, which defaults to the
  read timeout + 1 s = 1.2 s. Setting `PoolTimeout` to 200 ms like the other
  timeouts would cap that wait; not done yet.
- The spend gap is the same as before the fix, as expected: the ledger has
  $0.428870 for the demo key in this run, the Redis counter grew $0.178412.
  The missing $0.250458 matches the spend while Redis was paused ($0.251212
  in the 182 s from the fault).

(The "recover" mark says t=198 s, but Redis came back at fault+181.7 s, about
t=213 s. The WSL clock that k6 and the script use steps back about 2 s every
~30 s; the 5-second buckets with ~690 requests instead of 500 come from the
same steps. Phase durations are a few seconds off; request counts and
latencies are not affected.)

## Result, kill mode

Run on `gitops-5` right after the hang run.

| | before | during (5 s) | after |
|---|---|---|---|
| requests | 2,968 | 526 | 29,507 |
| failed | 0 | 0 | 0 |
| p50 / p95 / p99 | 100 / 107 / 128 ms | 100 / 144 / 305 ms | 100 / 117 / 195 ms |

- **No request failed.** The new Redis pod answered PING 5.3 s after the
  delete; every pod logged "back" by fault+7.2 s. The errors seen by the pods
  were `connection refused`, `EOF` and read timeouts, all handled by fail
  open.
- `LimitStoreDown` went pending at fault+21 s and was gone at fault+40 s
  without firing (it needs 1 minute): right for a 6 s blip.
- **The day's spend counter restarted from zero.** Before the delete it held
  $0.181135 for the demo key; right after, $0.001079. At the end of the run
  it said **$0.383695**, while the ledger has **$0.860606** for that key
  today up to the same moment: the counter knows 45% of the real spend, and
  the key could go over its daily budget by everything that was forgotten
  ($0.48 here). From the delete on, the counter missed only the ~5 s outage
  (ledger $0.390429, counter $0.383695).
- The DNS/network stall happened again at fault+110 s (DNS lookup and read
  timeouts on 8 pods within 1.2 s); the worst bucket around it had p95
  431 ms, max 1.41 s.

## Second fix: rebuild the budgets from the ledger, 200 ms pool timeout

1fc0b0d `fix(limits): 200 ms Redis pool timeout; rebuild budget counters
from the ledger`:

- When the limit store comes back after an outage, each pod waits one
  ledger flush + 2 s (3 s on kind) and raises every key's day and month
  spend counters to the spend in the usage ledger (one `GROUP BY` per
  period). It never lowers a counter, so spend counted after Redis came back
  is not counted twice. The raise is a Lua script, atomic in Redis. Each pod
  also rebuilds once at startup.
- `PoolTimeout` is 200 ms like the other Redis timeouts (go-redis's default
  was 1.2 s).

Released to kind as `gitops-7` (1a890f5) in 60 s, both canary checks passed.

## Result with the rebuild (`gitops-7`)

Run on 2026-11-30 from 16:32 UTC. Redis had been empty since a restart of
Docker Desktop that morning: before the release the demo key's day counter
was **$0** while the ledger said **$1.98443** for today. After the rollout
(each new pod rebuilds at startup) both said **$1.98703**.

| | `gitops-5`: hang | `gitops-7`: hang | `gitops-5`: kill | `gitops-7`: kill |
|---|---|---|---|---|
| failed requests | 0 | 0 | 0 | 0 |
| p95 / max during the fault | 105 ms / 563 ms | 100 ms / 518 ms | 144 ms / 327 ms | 278 ms / 307 ms (249 requests in 2 s) |
| requests over 1 s in the run | 36 | 0 | 1 | 0 |
| counter right after the restart | - | - | $0.001079 | $0.000390 |
| counter at the end | grew $0.178412 in the run | $2.415536 | $0.383695 | $2.844471 |
| ledger, today, at the end | grew $0.428870 in the run | $2.416043 | $0.860606 | $2.845056 |
| **spend missing from the budget** | **$0.250458** | **$0.000507 (0.02%)** | **$0.476911 (55%)** | **$0.000585 (0.02%)** |

- **The budgets now follow the ledger.** After the hang the pods rebuilt at
  16:35:47, about 3 s after the pause ended; after the kill at 16:40:30, when
  the new Redis answered. In each case one or more pods raised the counters
  and the others found nothing to raise (log lines below).
- What is still missing, about $0.0005 per outage, is probably spend from
  the last moments of the outage that was still in a pod's ledger buffer when
  the rebuild read the ledger.
- No network stall happened during these two runs, so the 200 ms pool
  timeout was not exercised here; the unit test checks the setting.

## Second fix: rebuild the budgets from the ledger, 200 ms pool timeout

1fc0b0d `fix(limits): 200 ms Redis pool timeout; rebuild budget counters
from the ledger`:

- When the limit store comes back after an outage, each pod waits one
  ledger flush + 2 s (3 s on kind) and raises every key's day and month
  spend counters to the spend in the usage ledger (one `GROUP BY` per
  period). It never lowers a counter, so spend counted after Redis came back
  is not counted twice. The raise is a Lua script, atomic in Redis. Each pod
  also rebuilds once at startup.
- `PoolTimeout` is 200 ms like the other Redis timeouts (go-redis's default
  was 1.2 s).

Released to kind as `gitops-7` (1a890f5) in 60 s, both canary checks passed.

## Result with the rebuild (`gitops-7`)

Run on 2026-11-30 from 16:32 UTC. Redis had been empty since a restart of
Docker Desktop that morning: before the release the demo key's day counter
was **$0** while the ledger said **$1.98443** for today. After the rollout
(each new pod rebuilds at startup) both said **$1.98703**.

| | `gitops-5`: hang | `gitops-7`: hang | `gitops-5`: kill | `gitops-7`: kill |
|---|---|---|---|---|
| failed requests | 0 | 0 | 0 | 0 |
| p95 / max during the fault | 105 ms / 563 ms | 100 ms / 518 ms | 144 ms / 327 ms | 278 ms / 307 ms (249 requests in 2 s) |
| requests over 1 s in the run | 36 | 0 | 1 | 0 |
| counter right after the restart | - | - | $0.001079 | $0.000390 |
| counter at the end | grew $0.178412 in the run | $2.415536 | $0.383695 | $2.844471 |
| ledger, today, at the end | grew $0.428870 in the run | $2.416043 | $0.860606 | $2.845056 |
| **spend missing from the budget** | **$0.250458** | **$0.000507 (0.02%)** | **$0.476911 (55%)** | **$0.000585 (0.02%)** |

- **The budgets now follow the ledger.** After the hang the pods rebuilt at
  16:35:47, about 3 s after the pause ended; after the kill at 16:40:30, when
  the new Redis answered. In each case one or more pods raised the counters
  and the others found nothing to raise (log lines below).
- What is still missing, about $0.0005 per outage, is probably spend from
  the last moments of the outage that was still in a pod's ledger buffer when
  the rebuild read the ledger.
- No network stall happened during these two runs, so the 200 ms pool
  timeout was not exercised here; the unit test checks the setting.

## What is still not covered

- While Redis is down, budgets are still not enforced (fail open); the
  rebuild only makes them right again afterwards.
- The rebuild reads a month of ledger rows after each outage and at each pod
  start: cheap here, to watch on a large ledger (the `(key_id, ts)` index
  covers it).
- A Redis that is slow but answers within 200 ms adds that time to every
  request; the overhead SLO would show it.

<details><summary>Raw output, hang mode before the fix (gitops-4), as printed during the session; the full file was lost when a WSL restart cleared /tmp</summary>

```
## Chaos 3 (hang): limit store down (100 req/s for 330 s)
demo key's spend today before the test: 1384720000 nano-USD
  [t=34s] fault: Redis paused: no answers for 180 s
  [t=223s] recover: Redis pause over
## Result (33,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 35 | 3,073 | 0 (0.00%) | - | 102 ms | 152 ms | 378 ms | 2.30 s |
| during | 188 | 17,555 | 0 (0.00%) | - | 98 ms | 239 ms | 727 ms | 2.76 s |
| after | 132 | 12,373 | 0 (0.00%) | - | 99 ms | 107 ms | 157 ms | 2.28 s |

no failed requests after the fault started
requests over 1 s: 199, started from fault+3.9s to fault+295.1s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 338 | 0 | 102 ms | 324 ms | 453 ms |  |
| 5 | 280 | 0 | 101 ms | 1.03 s | 2.30 s |  |
| 10 | 500 | 0 | 101 ms | 119 ms | 159 ms |  |
| 15 | 500 | 0 | 100 ms | 112 ms | 136 ms |  |
| 20 | 500 | 0 | 111 ms | 177 ms | 424 ms |  |
| 25 | 500 | 0 | 104 ms | 146 ms | 183 ms |  |
| 30 | 500 | 0 | 101 ms | 509 ms | 646 ms | fault: Redis paused: no answers for 180 s |
| 35 | 415 | 0 | 554 ms | 2.67 s | 2.76 s |  |
| 40 | 371 | 0 | 306 ms | 598 ms | 680 ms |  |
| 45 | 500 | 0 | 99 ms | 118 ms | 302 ms |  |
| 50 | 500 | 0 | 98 ms | 103 ms | 114 ms |  |
| 55 | 500 | 0 | 98 ms | 105 ms | 117 ms |  |
| 60 | 500 | 0 | 98 ms | 106 ms | 149 ms |  |
| 65 | 500 | 0 | 98 ms | 100 ms | 109 ms |  |
| 70 | 283 | 0 | 98 ms | 989 ms | 1.38 s |  |
| 75 | 500 | 0 | 98 ms | 100 ms | 107 ms |  |
| 80 | 500 | 0 | 98 ms | 129 ms | 182 ms |  |
| 85 | 500 | 0 | 99 ms | 129 ms | 204 ms |  |
| 90 | 500 | 0 | 106 ms | 138 ms | 193 ms |  |
| 95 | 500 | 0 | 133 ms | 232 ms | 326 ms |  |
| 100 | 358 | 0 | 134 ms | 1.04 s | 2.37 s |  |
| 105 | 423 | 0 | 140 ms | 294 ms | 558 ms |  |
| 110 | 500 | 0 | 101 ms | 128 ms | 175 ms |  |
| 115 | 500 | 0 | 98 ms | 104 ms | 114 ms |  |
| 120 | 500 | 0 | 98 ms | 101 ms | 117 ms |  |
| 125 | 500 | 0 | 98 ms | 102 ms | 114 ms |  |
| 130 | 500 | 0 | 98 ms | 101 ms | 108 ms |  |
| 135 | 284 | 0 | 99 ms | 988 ms | 1.37 s |  |
| 140 | 500 | 0 | 98 ms | 101 ms | 111 ms |  |
| 145 | 500 | 0 | 98 ms | 101 ms | 108 ms |  |
| 150 | 500 | 0 | 98 ms | 108 ms | 153 ms |  |
| 155 | 500 | 0 | 99 ms | 108 ms | 118 ms |  |
| 160 | 500 | 0 | 99 ms | 122 ms | 155 ms |  |
| 165 | 300 | 0 | 98 ms | 935 ms | 1.40 s |  |
| 170 | 488 | 0 | 98 ms | 103 ms | 112 ms |  |
| 175 | 500 | 0 | 97 ms | 100 ms | 112 ms |  |
| 180 | 500 | 0 | 97 ms | 99 ms | 103 ms |  |
| 185 | 500 | 0 | 97 ms | 99 ms | 107 ms |  |
| 190 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 195 | 500 | 0 | 98 ms | 103 ms | 1.00 s |  |
| 200 | 283 | 0 | 98 ms | 100 ms | 2.27 s |  |
| 205 | 500 | 0 | 98 ms | 106 ms | 122 ms |  |
| 210 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 215 | 500 | 0 | 98 ms | 102 ms | 142 ms |  |
| 220 | 500 | 0 | 98 ms | 100 ms | 105 ms | recover: Redis pause over |
| 225 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 230 | 283 | 0 | 100 ms | 1.01 s | 2.27 s |  |
| 235 | 500 | 0 | 99 ms | 105 ms | 120 ms |  |
(timeline rows after t=235 s not kept)

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+26s, firing at fault+86s, gone at fault+219s
demo key's spend today at the end: 1595008000 nano-USD

### Limit store messages in the gateway logs
  fault-10.1s 8k72b limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault-10.1s 8k72b limit store is back 
  fault+0.2s 8k72b limit store is down fail_open=True error=read tcp 10.244.1.46:44484->10.96.157.135:6379: i/o timeout
  fault+0.2s fqp7f limit store is down fail_open=True error=read tcp 10.244.2.60:57782->10.96.157.135:6379: i/o timeout
  fault+0.2s s8x9d limit store is down fail_open=True error=read tcp 10.244.2.59:48112->10.96.157.135:6379: i/o timeout
  fault+0.2s 84cwx limit store is down fail_open=True error=read tcp 10.244.1.47:38472->10.96.157.135:6379: i/o timeout
  fault+0.2s kjpvp limit store is down fail_open=True error=read tcp 10.244.1.45:52630->10.96.157.135:6379: i/o timeout
  fault+0.2s nfjxc limit store is down fail_open=True error=read tcp 10.244.2.62:40310->10.96.157.135:6379: i/o timeout
  fault+0.2s vjhf4 limit store is down fail_open=True error=read tcp 10.244.2.64:59420->10.96.157.135:6379: i/o timeout
  fault+0.2s txkkz limit store is down fail_open=True error=read tcp 10.244.2.63:32924->10.96.157.135:6379: i/o timeout
  fault+0.2s f5r5r limit store is down fail_open=True error=read tcp 10.244.1.44:43410->10.96.157.135:6379: i/o timeout
  fault+0.2s rntv4 limit store is down fail_open=True error=read tcp 10.244.1.43:40332->10.96.157.135:6379: i/o timeout
  fault+180.7s s8x9d limit store is back 
  fault+180.7s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.7s fqp7f limit store is back 
  fault+180.7s fqp7f limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.8s 8k72b limit store is back 
  fault+180.8s 8k72b limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.8s nfjxc limit store is back 
  fault+180.8s s8x9d limit store is back 
  fault+180.8s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.8s fqp7f limit store is back 
  fault+180.8s fqp7f limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s fqp7f limit store is back 
  fault+180.9s fqp7f limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s fqp7f limit store is back 
  fault+180.9s fqp7f limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s vjhf4 limit store is back 
  fault+180.9s vjhf4 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s 8k72b limit store is back 
  fault+180.9s 8k72b limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s vjhf4 limit store is back 
  fault+180.9s vjhf4 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s 84cwx limit store is back 
  fault+180.9s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+180.9s fqp7f limit store is back 
  fault+181.0s 8k72b limit store is back 
  fault+181.0s 8k72b limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.0s 84cwx limit store is back 
  fault+181.0s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.0s 84cwx limit store is back 
  fault+181.0s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.0s vjhf4 limit store is back 
  fault+181.0s vjhf4 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.1s s8x9d limit store is back 
  fault+181.1s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.1s 84cwx limit store is back 
  fault+181.1s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.1s s8x9d limit store is back 
  fault+181.1s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.1s s8x9d limit store is back 
  fault+181.1s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s 84cwx limit store is back 
  fault+181.2s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s s8x9d limit store is back 
  fault+181.2s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s vjhf4 limit store is back 
  fault+181.2s vjhf4 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s vjhf4 limit store is back 
  fault+181.2s vjhf4 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s s8x9d limit store is back 
  fault+181.2s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.2s vjhf4 limit store is back 
  fault+181.3s s8x9d limit store is back 
  fault+181.3s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.3s 84cwx limit store is back 
  fault+181.3s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.3s s8x9d limit store is back 
  fault+181.3s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.4s 8k72b limit store is back 
  fault+181.4s 8k72b limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.4s 84cwx limit store is back 
  fault+181.4s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.4s 84cwx limit store is back 
  fault+181.4s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.6s 84cwx limit store is back 
  fault+181.6s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.6s 8k72b limit store is back 
  fault+181.6s 8k72b limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.6s s8x9d limit store is back 
  fault+181.6s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.6s 8k72b limit store is back 
  fault+181.7s 84cwx limit store is back 
  fault+181.7s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.7s s8x9d limit store is back 
  fault+181.7s s8x9d limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.8s f5r5r limit store is back 
  fault+181.8s s8x9d limit store is back 
  fault+181.8s 84cwx limit store is back 
  fault+181.8s 84cwx limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+181.9s rntv4 limit store is back 
  fault+181.9s kjpvp limit store is back 
  fault+181.9s 84cwx limit store is back 
  fault+182.0s txkkz limit store is back 
  limit store is down: 47 times, first fault-10.1s, median fault+181.0s, last fault+181.8s
  limit store is back: 47 times, first fault-10.1s, median fault+181.2s, last fault+182.0s

### Gateway metrics over the test (Prometheus)
  sum by (status) (round(increase(llm_gateway_requests_total[517s])))
    = {status=200} 3.42e+04
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[517s])))
    = {} 0.004223
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[517s])
    = {} 0.1098
  min_over_time(min(llm_gateway_limit_store_up)[517s:15s])
    = {} 0
```
</details>

<details><summary>Ledger vs Redis counter, hang mode before the fix</summary>

```
ledger, whole run (key demo):        33001|0.429013000
ledger, during the pause (key demo): 17554|0.228202000
Redis day counter grew by: 210288000 nano-USD (from the run output)
```
</details>

<details><summary>Raw output, hang mode with the backoff (gitops-5)</summary>

```
## Chaos 3 (hang): limit store down (100 req/s for 330 s)
demo key's spend today before the test: 2723000 nano-USD
  [t=31s] fault: Redis paused: no answers for 180 s
  [t=198s] recover: Redis pause over
## Result (32,990 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 32 | 3,249 | 0 (0.00%) | - | 100 ms | 133 ms | 310 ms | 671 ms |
| during | 167 | 17,842 | 0 (0.00%) | - | 98 ms | 105 ms | 136 ms | 563 ms |
| after | 112 | 11,899 | 0 (0.00%) | - | 100 ms | 129 ms | 501 ms | 1.99 s |

no failed requests after the fault started
requests over 1 s: 36, started from fault+272.2s to fault+272.9s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 395 | 0 | 102 ms | 374 ms | 671 ms |  |
| 5 | 500 | 0 | 100 ms | 105 ms | 154 ms |  |
| 10 | 500 | 0 | 101 ms | 115 ms | 155 ms |  |
| 15 | 500 | 0 | 100 ms | 103 ms | 108 ms |  |
| 20 | 569 | 0 | 100 ms | 102 ms | 115 ms |  |
| 25 | 619 | 0 | 100 ms | 146 ms | 202 ms |  |
| 30 | 499 | 0 | 108 ms | 305 ms | 563 ms | fault: Redis paused: no answers for 180 s |
| 35 | 501 | 0 | 105 ms | 219 ms | 407 ms |  |
| 40 | 500 | 0 | 98 ms | 105 ms | 192 ms |  |
| 45 | 500 | 0 | 98 ms | 103 ms | 127 ms |  |
| 50 | 691 | 0 | 98 ms | 101 ms | 123 ms |  |
| 55 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 60 | 500 | 0 | 99 ms | 101 ms | 111 ms |  |
| 65 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 70 | 500 | 0 | 98 ms | 100 ms | 102 ms |  |
| 75 | 500 | 0 | 98 ms | 115 ms | 151 ms |  |
| 80 | 688 | 0 | 99 ms | 102 ms | 110 ms |  |
| 85 | 499 | 0 | 98 ms | 102 ms | 114 ms |  |
| 90 | 500 | 0 | 98 ms | 101 ms | 110 ms |  |
| 95 | 500 | 0 | 98 ms | 104 ms | 131 ms |  |
| 100 | 500 | 0 | 98 ms | 108 ms | 142 ms |  |
| 105 | 526 | 0 | 98 ms | 101 ms | 109 ms |  |
| 110 | 545 | 0 | 98 ms | 100 ms | 105 ms |  |
| 115 | 500 | 0 | 98 ms | 100 ms | 104 ms |  |
| 120 | 711 | 0 | 98 ms | 101 ms | 118 ms |  |
| 125 | 500 | 0 | 98 ms | 100 ms | 111 ms |  |
| 130 | 500 | 0 | 98 ms | 100 ms | 104 ms |  |
| 135 | 588 | 0 | 98 ms | 101 ms | 433 ms |  |
| 140 | 500 | 0 | 98 ms | 100 ms | 136 ms |  |
| 145 | 500 | 0 | 98 ms | 100 ms | 107 ms |  |
| 150 | 500 | 0 | 98 ms | 102 ms | 117 ms |  |
| 155 | 500 | 0 | 99 ms | 109 ms | 127 ms |  |
| 160 | 500 | 0 | 98 ms | 103 ms | 113 ms |  |
| 165 | 688 | 0 | 98 ms | 101 ms | 110 ms |  |
| 170 | 500 | 0 | 98 ms | 101 ms | 118 ms |  |
| 175 | 500 | 0 | 99 ms | 106 ms | 120 ms |  |
| 180 | 500 | 0 | 98 ms | 101 ms | 112 ms |  |
| 185 | 500 | 0 | 98 ms | 102 ms | 132 ms |  |
| 190 | 687 | 0 | 99 ms | 122 ms | 187 ms |  |
| 195 | 500 | 0 | 99 ms | 103 ms | 124 ms | recover: Redis pause over |
| 200 | 500 | 0 | 98 ms | 100 ms | 107 ms |  |
| 205 | 500 | 0 | 98 ms | 119 ms | 153 ms |  |
| 210 | 500 | 0 | 100 ms | 112 ms | 144 ms |  |
| 215 | 500 | 0 | 100 ms | 110 ms | 126 ms |  |
| 220 | 692 | 0 | 99 ms | 101 ms | 121 ms |  |
| 225 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 230 | 500 | 0 | 99 ms | 102 ms | 110 ms |  |
| 235 | 500 | 0 | 99 ms | 103 ms | 109 ms |  |
| 240 | 500 | 0 | 100 ms | 102 ms | 109 ms |  |
| 245 | 556 | 0 | 99 ms | 102 ms | 110 ms |  |
| 250 | 630 | 0 | 99 ms | 104 ms | 128 ms |  |
| 255 | 500 | 0 | 101 ms | 398 ms | 560 ms |  |
| 260 | 500 | 0 | 100 ms | 102 ms | 106 ms |  |
| 265 | 500 | 0 | 101 ms | 109 ms | 133 ms |  |
| 270 | 500 | 0 | 100 ms | 103 ms | 115 ms |  |
| 275 | 688 | 0 | 102 ms | 126 ms | 150 ms |  |
| 280 | 499 | 0 | 105 ms | 122 ms | 202 ms |  |
| 285 | 501 | 0 | 101 ms | 121 ms | 162 ms |  |
| 290 | 496 | 0 | 109 ms | 219 ms | 553 ms |  |
| 295 | 504 | 0 | 109 ms | 212 ms | 511 ms |  |
| 300 | 492 | 0 | 108 ms | 1.08 s | 1.99 s |  |
| 305 | 689 | 0 | 103 ms | 266 ms | 673 ms |  |
| 310 | 37 | 0 | 103 ms | 109 ms | 113 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+22s, firing at fault+80s, gone at fault+216s
demo key's spend today at the end: 181135000 nano-USD

### Limit store messages in the gateway logs
  fault+0.2s kvxpc limit store is down fail_open=True error=read tcp 10.244.2.23:44158->10.96.157.135:6379: i/o timeout
  fault+0.2s fnpbd limit store is down fail_open=True error=read tcp 10.244.1.20:54814->10.96.157.135:6379: i/o timeout
  fault+0.2s tbm7d limit store is down fail_open=True error=read tcp 10.244.1.22:36432->10.96.157.135:6379: i/o timeout
  fault+0.2s xg7w6 limit store is down fail_open=True error=read tcp 10.244.1.19:40272->10.96.157.135:6379: i/o timeout
  fault+0.2s 92bxt limit store is down fail_open=True error=read tcp 10.244.1.21:56998->10.96.157.135:6379: i/o timeout
  fault+0.2s pqg8t limit store is down fail_open=True error=read tcp 10.244.2.22:32972->10.96.157.135:6379: i/o timeout
  fault+0.2s 6ftc6 limit store is down fail_open=True error=read tcp 10.244.2.20:35680->10.96.157.135:6379: i/o timeout
  fault+0.2s 68pbv limit store is down fail_open=True error=read tcp 10.244.1.18:37012->10.96.157.135:6379: i/o timeout
  fault+0.3s sdq97 limit store is down fail_open=True error=read tcp 10.244.2.24:56820->10.96.157.135:6379: i/o timeout
  fault+0.3s z5jcj limit store is down fail_open=True error=read tcp 10.244.2.19:46412->10.96.157.135:6379: i/o timeout
  fault+181.7s z5jcj limit store is back 
  fault+181.9s pqg8t limit store is back 
  fault+182.1s fnpbd limit store is back 
  fault+182.3s 6ftc6 limit store is back 
  fault+182.4s xg7w6 limit store is back 
  fault+182.5s 68pbv limit store is back 
  fault+182.5s kvxpc limit store is back 
  fault+182.6s sdq97 limit store is back 
  fault+182.6s tbm7d limit store is back 
  fault+182.6s 92bxt limit store is back 
  fault+263.5s z5jcj limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+264.7s z5jcj limit store is back 
  fault+273.3s xg7w6 limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+273.3s pqg8t limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+273.8s kvxpc limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+273.9s 92bxt limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+273.9s 6ftc6 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+273.9s 6ftc6 limit store is back 
  fault+273.9s 92bxt limit store is back 
  fault+274.0s kvxpc limit store is back 
  fault+274.1s z5jcj limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+274.5s pqg8t limit store is back 
  fault+275.3s xg7w6 limit store is back 
  fault+275.3s z5jcj limit store is back 
  limit store is down: 17 times, first fault+0.2s, median fault+0.3s, last fault+274.1s
  limit store is back: 17 times, first fault+181.7s, median fault+182.6s, last fault+275.3s

### Gateway metrics over the test (Prometheus)
  sum by (status) (round(increase(llm_gateway_requests_total[443s])))
    = {status=400} 0; {status=200} 3.329e+04
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[443s])))
    = {} 0.002967
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[443s])
    = {} 0.009583
  min_over_time(min(llm_gateway_limit_store_up)[443s:15s])
    = {} 0
```
</details>

<details><summary>Raw output, kill mode (gitops-5)</summary>

```
## Chaos 3 (kill): limit store down (100 req/s for 330 s)
demo key's spend today before the test: 181135000 nano-USD
  [t=28s] fault: Redis pod deleted
  [t=34s] recover: new Redis pod answers PING
demo key's spend today right after the restart: 1079000 nano-USD
## Result (33,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 29 | 2,968 | 0 (0.00%) | - | 100 ms | 107 ms | 128 ms | 305 ms |
| during | 5 | 526 | 0 (0.00%) | - | 100 ms | 144 ms | 305 ms | 327 ms |
| after | 275 | 29,507 | 0 (0.00%) | - | 100 ms | 117 ms | 195 ms | 1.41 s |

no failed requests after the fault started
requests over 1 s: 1, started from fault+109.7s to fault+109.7s

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 394 | 0 | 102 ms | 151 ms | 305 ms |  |
| 5 | 577 | 0 | 101 ms | 110 ms | 145 ms |  |
| 10 | 615 | 0 | 100 ms | 103 ms | 115 ms |  |
| 15 | 501 | 0 | 100 ms | 104 ms | 116 ms |  |
| 20 | 499 | 0 | 98 ms | 103 ms | 122 ms |  |
| 25 | 500 | 0 | 99 ms | 144 ms | 327 ms | fault: Redis pod deleted |
| 30 | 500 | 0 | 99 ms | 106 ms | 124 ms | recover: new Redis pod answers PING |
| 35 | 686 | 0 | 99 ms | 102 ms | 109 ms |  |
| 40 | 500 | 0 | 100 ms | 104 ms | 117 ms |  |
| 45 | 500 | 0 | 99 ms | 102 ms | 112 ms |  |
| 50 | 500 | 0 | 100 ms | 106 ms | 123 ms |  |
| 55 | 500 | 0 | 99 ms | 104 ms | 127 ms |  |
| 60 | 500 | 0 | 99 ms | 103 ms | 120 ms |  |
| 65 | 694 | 0 | 99 ms | 104 ms | 117 ms |  |
| 70 | 499 | 0 | 99 ms | 101 ms | 103 ms |  |
| 75 | 500 | 0 | 100 ms | 105 ms | 116 ms |  |
| 80 | 500 | 0 | 99 ms | 102 ms | 107 ms |  |
| 85 | 500 | 0 | 100 ms | 104 ms | 127 ms |  |
| 90 | 654 | 0 | 99 ms | 103 ms | 112 ms |  |
| 95 | 533 | 0 | 101 ms | 134 ms | 201 ms |  |
| 100 | 500 | 0 | 100 ms | 110 ms | 141 ms |  |
| 105 | 500 | 0 | 100 ms | 104 ms | 113 ms |  |
| 110 | 500 | 0 | 100 ms | 105 ms | 135 ms |  |
| 115 | 500 | 0 | 100 ms | 103 ms | 113 ms |  |
| 120 | 695 | 0 | 100 ms | 105 ms | 141 ms |  |
| 125 | 500 | 0 | 100 ms | 104 ms | 115 ms |  |
| 130 | 500 | 0 | 102 ms | 121 ms | 153 ms |  |
| 135 | 498 | 0 | 113 ms | 431 ms | 1.41 s |  |
| 140 | 502 | 0 | 123 ms | 350 ms | 747 ms |  |
| 145 | 514 | 0 | 102 ms | 111 ms | 128 ms |  |
| 150 | 673 | 0 | 102 ms | 234 ms | 388 ms |  |
| 155 | 501 | 0 | 116 ms | 233 ms | 416 ms |  |
| 160 | 500 | 0 | 102 ms | 130 ms | 198 ms |  |
| 165 | 500 | 0 | 105 ms | 142 ms | 212 ms |  |
| 170 | 500 | 0 | 101 ms | 109 ms | 143 ms |  |
| 175 | 696 | 0 | 100 ms | 103 ms | 115 ms |  |
| 180 | 500 | 0 | 99 ms | 103 ms | 108 ms |  |
| 185 | 500 | 0 | 99 ms | 102 ms | 108 ms |  |
| 190 | 500 | 0 | 99 ms | 103 ms | 112 ms |  |
| 195 | 500 | 0 | 100 ms | 104 ms | 118 ms |  |
| 200 | 500 | 0 | 102 ms | 186 ms | 272 ms |  |
| 205 | 684 | 0 | 100 ms | 107 ms | 162 ms |  |
| 210 | 500 | 0 | 100 ms | 102 ms | 107 ms |  |
| 215 | 500 | 0 | 100 ms | 109 ms | 134 ms |  |
| 220 | 500 | 0 | 99 ms | 103 ms | 134 ms |  |
| 225 | 500 | 0 | 99 ms | 102 ms | 107 ms |  |
| 230 | 583 | 0 | 100 ms | 103 ms | 109 ms |  |
| 235 | 609 | 0 | 100 ms | 104 ms | 113 ms |  |
| 240 | 500 | 0 | 102 ms | 116 ms | 151 ms |  |
| 245 | 500 | 0 | 102 ms | 119 ms | 139 ms |  |
| 250 | 500 | 0 | 100 ms | 103 ms | 115 ms |  |
| 255 | 500 | 0 | 100 ms | 103 ms | 113 ms |  |
| 260 | 688 | 0 | 100 ms | 107 ms | 121 ms |  |
| 265 | 500 | 0 | 100 ms | 107 ms | 119 ms |  |
| 270 | 500 | 0 | 100 ms | 103 ms | 112 ms |  |
| 275 | 500 | 0 | 101 ms | 106 ms | 125 ms |  |
| 280 | 500 | 0 | 101 ms | 116 ms | 140 ms |  |
| 285 | 500 | 0 | 100 ms | 103 ms | 111 ms |  |
| 290 | 573 | 0 | 100 ms | 104 ms | 119 ms |  |
| 295 | 500 | 0 | 100 ms | 107 ms | 123 ms |  |
| 300 | 541 | 0 | 100 ms | 105 ms | 134 ms |  |
| 305 | 592 | 0 | 99 ms | 102 ms | 106 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+21s, gone at fault+40s
demo key's spend today at the end: 383695000 nano-USD

### Limit store messages in the gateway logs
  fault+0.3s pqg8t limit store is down fail_open=True error=read tcp 10.244.2.22:60856->10.96.157.135:6379: i/o timeout
  fault+0.3s fnpbd limit store is down fail_open=True error=read tcp 10.244.1.20:60356->10.96.157.135:6379: i/o timeout
  fault+0.3s sdq97 limit store is down fail_open=True error=read tcp 10.244.2.24:45544->10.96.157.135:6379: i/o timeout
  fault+0.3s 92bxt limit store is down fail_open=True error=read tcp 10.244.1.21:32868->10.96.157.135:6379: i/o timeout
  fault+0.3s z5jcj limit store is down fail_open=True error=read tcp 10.244.2.19:34328->10.96.157.135:6379: i/o timeout
  fault+0.3s kvxpc limit store is down fail_open=True error=read tcp 10.244.2.23:53836->10.96.157.135:6379: i/o timeout
  fault+0.4s xg7w6 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.4s tbm7d limit store is down fail_open=True error=EOF
  fault+0.4s 6ftc6 limit store is down fail_open=True error=EOF
  fault+0.4s 68pbv limit store is down fail_open=True error=EOF
  fault+5.9s 6ftc6 limit store is back 
  fault+5.9s 6ftc6 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+6.0s pqg8t limit store is back 
  fault+6.0s z5jcj limit store is back 
  fault+6.0s kvxpc limit store is back 
  fault+6.1s 68pbv limit store is back 
  fault+6.2s tbm7d limit store is back 
  fault+6.3s fnpbd limit store is back 
  fault+6.8s sdq97 limit store is back 
  fault+6.9s 92bxt limit store is back 
  fault+7.2s 6ftc6 limit store is back 
  fault+7.2s xg7w6 limit store is back 
  fault+110.6s xg7w6 limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+110.6s xg7w6 limit store is back 
  fault+110.7s fnpbd limit store is down fail_open=True error=dial tcp: lookup llm-gateway-redis: i/o timeout
  fault+110.8s fnpbd limit store is back 
  fault+111.3s pqg8t limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+111.3s pqg8t limit store is back 
  fault+111.7s z5jcj limit store is down fail_open=True error=read tcp 10.244.2.19:44274->10.96.157.135:6379: i/o timeout
  fault+111.7s 6ftc6 limit store is down fail_open=True error=read tcp 10.244.2.20:42376->10.96.157.135:6379: i/o timeout
  fault+111.7s kvxpc limit store is down fail_open=True error=read tcp 10.244.2.23:51236->10.96.157.135:6379: i/o timeout
  fault+111.7s 68pbv limit store is down fail_open=True error=read tcp 10.244.1.18:54242->10.96.157.135:6379: i/o timeout
  fault+111.7s 6ftc6 limit store is back 
  fault+111.7s 6ftc6 limit store is down fail_open=True error=read tcp 10.244.2.20:45784->10.96.157.135:6379: i/o timeout
  fault+111.7s 68pbv limit store is back 
  fault+111.7s 6ftc6 limit store is back 
  fault+111.7s kvxpc limit store is back 
  fault+111.8s sdq97 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: i/o timeout
  fault+111.8s sdq97 limit store is back 
  fault+112.9s z5jcj limit store is back 
  limit store is down: 20 times, first fault+0.3s, median fault+5.9s, last fault+111.8s
  limit store is back: 20 times, first fault+5.9s, median fault+7.2s, last fault+112.9s

### Gateway metrics over the test (Prometheus)
  sum by (status) (round(increase(llm_gateway_requests_total[440s])))
    = {status=200} 3.364e+04
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[440s])))
    = {} 0.004414
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[440s])
    = {} 0.00889
  min_over_time(min(llm_gateway_limit_store_up)[440s:15s])
    = {} 0
```
</details>

<details><summary>Ledger vs Redis counter, gitops-5 runs</summary>

```
## hang (load start 2026-11-30T00:36:06.713Z, fault 2026-11-30T00:36:38.375Z, recover mark 2026-11-30T00:39:25.564Z)
ledger, whole run (key demo):  32990|0.428870000
ledger, fault..recover mark:   17843|0.231959000
ledger, fault..fault+182s:     19324|0.251212000
demo key's spend today before the test: 2723000 nano-USD
demo key's spend today at the end: 181135000 nano-USD
## kill (load start 2026-11-30T00:43:23.864Z, fault 2026-11-30T00:43:52.680Z, recover mark 2026-11-30T00:43:57.940Z)
ledger, whole run (key demo):  33001|0.429013000
ledger, fault..recover mark:   526|0.006838000
ledger, fault..fault+182s:     19529|0.253877000
demo key's spend today before the test: 181135000 nano-USD
demo key's spend today right after the restart: 1079000 nano-USD
demo key's spend today at the end: 383695000 nano-USD
## kill: the day's ledger total for key demo at the same points
ledger, today up to the kill fault:   36168|0.470177000
ledger, today up to the kill run end: 66201|0.860606000
ledger, kill run from the fault on:   30033|0.390429000
```
</details>

<details><summary>Raw output, hang mode with the rebuild (gitops-7)</summary>

```
## Chaos 3 (hang): limit store down (100 req/s for 330 s)
demo key's spend today before the test: 1987030000 nano-USD
  [t=30s] fault: Redis paused: no answers for 180 s
  [t=210s] recover: Redis pause over
## Result (33,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 31 | 3,031 | 0 (0.00%) | - | 99 ms | 107 ms | 128 ms | 301 ms |
| during | 179 | 17,919 | 0 (0.00%) | - | 98 ms | 100 ms | 105 ms | 518 ms |
| after | 121 | 12,051 | 0 (0.00%) | - | 99 ms | 101 ms | 105 ms | 155 ms |

no failed requests after the fault started

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 454 | 0 | 100 ms | 108 ms | 146 ms |  |
| 5 | 500 | 0 | 99 ms | 102 ms | 111 ms |  |
| 10 | 500 | 0 | 99 ms | 101 ms | 129 ms |  |
| 15 | 495 | 0 | 100 ms | 126 ms | 153 ms |  |
| 20 | 500 | 0 | 99 ms | 102 ms | 117 ms |  |
| 25 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 30 | 500 | 0 | 98 ms | 298 ms | 518 ms | fault: Redis paused: no answers for 180 s |
| 35 | 500 | 0 | 98 ms | 100 ms | 111 ms |  |
| 40 | 500 | 0 | 97 ms | 100 ms | 107 ms |  |
| 45 | 495 | 0 | 98 ms | 100 ms | 151 ms |  |
| 50 | 500 | 0 | 97 ms | 100 ms | 112 ms |  |
| 55 | 500 | 0 | 98 ms | 101 ms | 107 ms |  |
| 60 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 65 | 500 | 0 | 97 ms | 100 ms | 107 ms |  |
| 70 | 500 | 0 | 98 ms | 99 ms | 105 ms |  |
| 75 | 495 | 0 | 98 ms | 106 ms | 150 ms |  |
| 80 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 85 | 500 | 0 | 98 ms | 99 ms | 104 ms |  |
| 90 | 500 | 0 | 98 ms | 100 ms | 101 ms |  |
| 95 | 500 | 0 | 98 ms | 100 ms | 105 ms |  |
| 100 | 500 | 0 | 98 ms | 101 ms | 110 ms |  |
| 105 | 496 | 0 | 98 ms | 100 ms | 134 ms |  |
| 110 | 500 | 0 | 98 ms | 100 ms | 102 ms |  |
| 115 | 500 | 0 | 97 ms | 99 ms | 102 ms |  |
| 120 | 500 | 0 | 97 ms | 99 ms | 104 ms |  |
| 125 | 500 | 0 | 97 ms | 100 ms | 104 ms |  |
| 130 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 135 | 495 | 0 | 97 ms | 100 ms | 153 ms |  |
| 140 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 145 | 500 | 0 | 97 ms | 99 ms | 102 ms |  |
| 150 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 155 | 500 | 0 | 98 ms | 100 ms | 107 ms |  |
| 160 | 500 | 0 | 98 ms | 101 ms | 108 ms |  |
| 165 | 494 | 0 | 98 ms | 104 ms | 159 ms |  |
| 170 | 500 | 0 | 97 ms | 99 ms | 103 ms |  |
| 175 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 180 | 500 | 0 | 98 ms | 99 ms | 107 ms |  |
| 185 | 500 | 0 | 99 ms | 105 ms | 137 ms |  |
| 190 | 500 | 0 | 98 ms | 100 ms | 104 ms |  |
| 195 | 494 | 0 | 98 ms | 100 ms | 152 ms |  |
| 200 | 500 | 0 | 98 ms | 100 ms | 102 ms |  |
| 205 | 500 | 0 | 97 ms | 99 ms | 101 ms |  |
| 210 | 500 | 0 | 98 ms | 101 ms | 112 ms | recover: Redis pause over |
| 215 | 500 | 0 | 99 ms | 102 ms | 110 ms |  |
| 220 | 500 | 0 | 99 ms | 104 ms | 113 ms |  |
| 225 | 495 | 0 | 99 ms | 103 ms | 152 ms |  |
| 230 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 235 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 240 | 500 | 0 | 99 ms | 101 ms | 116 ms |  |
| 245 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 250 | 501 | 0 | 99 ms | 102 ms | 116 ms |  |
| 255 | 494 | 0 | 99 ms | 103 ms | 151 ms |  |
| 260 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 265 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 270 | 500 | 0 | 99 ms | 101 ms | 111 ms |  |
| 275 | 500 | 0 | 99 ms | 102 ms | 108 ms |  |
| 280 | 500 | 0 | 99 ms | 102 ms | 108 ms |  |
| 285 | 495 | 0 | 99 ms | 101 ms | 155 ms |  |
| 290 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 295 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 300 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 305 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 310 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 315 | 495 | 0 | 99 ms | 102 ms | 154 ms |  |
| 320 | 500 | 0 | 99 ms | 101 ms | 119 ms |  |
| 325 | 500 | 0 | 99 ms | 101 ms | 110 ms |  |
| 330 | 103 | 0 | 99 ms | 102 ms | 118 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+23s, firing at fault+85s, gone at fault+219s
demo key's spend today at the end: 2415536000 nano-USD

### Limit store messages in the gateway logs
  fault+0.2s wrqfb limit store is down fail_open=True error=read tcp 10.244.2.7:59238->10.96.157.135:6379: i/o timeout
  fault+0.2s z58g8 limit store is down fail_open=True error=read tcp 10.244.1.38:32880->10.96.157.135:6379: i/o timeout
  fault+0.2s w6wwf limit store is down fail_open=True error=read tcp 10.244.2.4:59150->10.96.157.135:6379: i/o timeout
  fault+0.2s cg5rx limit store is down fail_open=True error=read tcp 10.244.1.34:56590->10.96.157.135:6379: i/o timeout
  fault+0.2s rxf4n limit store is down fail_open=True error=read tcp 10.244.2.8:49266->10.96.157.135:6379: i/o timeout
  fault+0.2s 9shzr limit store is down fail_open=True error=read tcp 10.244.2.2:47620->10.96.157.135:6379: i/o timeout
  fault+0.3s tbqqg limit store is down fail_open=True error=read tcp 10.244.1.35:39044->10.96.157.135:6379: i/o timeout
  fault+0.3s 5t695 limit store is down fail_open=True error=read tcp 10.244.2.5:45264->10.96.157.135:6379: i/o timeout
  fault+0.3s 6dtqq limit store is down fail_open=True error=read tcp 10.244.1.36:41304->10.96.157.135:6379: i/o timeout
  fault+0.6s 6nnwb limit store is down fail_open=True error=read tcp 10.244.1.37:58960->10.96.157.135:6379: i/o timeout
  fault+181.3s w6wwf limit store is back 
  fault+181.4s rxf4n limit store is back 
  fault+181.4s 6nnwb limit store is back 
  fault+181.6s z58g8 limit store is back 
  fault+181.6s cg5rx limit store is back 
  fault+181.7s 9shzr limit store is back 
  fault+181.8s 5t695 limit store is back 
  fault+181.8s tbqqg limit store is back 
  fault+181.9s wrqfb limit store is back 
  fault+182.0s 6dtqq limit store is back 
  limit store is down: 10 times, first fault+0.2s, median fault+0.2s, last fault+0.6s
  limit store is back: 10 times, first fault+181.3s, median fault+181.7s, last fault+182.0s

### Gateway metrics over the test (Prometheus)
  sum by (status) (round(increase(llm_gateway_requests_total[461s])))
    = {status=200} 3.345e+04
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[461s])))
    = {} 0.002362
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[461s])
    = {} 0.006729
  min_over_time(min(llm_gateway_limit_store_up)[461s:15s])
    = {} 0
```
</details>

<details><summary>Raw output, kill mode with the rebuild (gitops-7)</summary>

```
## Chaos 3 (kill): limit store down (100 req/s for 330 s)
demo key's spend today before the test: 2415536000 nano-USD
  [t=30s] fault: Redis pod deleted
  [t=33s] recover: new Redis pod answers PING
demo key's spend today right after the restart: 390000 nano-USD
## Result (33,001 requests)

| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| before | 31 | 3,049 | 0 (0.00%) | - | 99 ms | 101 ms | 104 ms | 143 ms |
| during | 2 | 249 | 0 (0.00%) | - | 98 ms | 278 ms | 304 ms | 307 ms |
| after | 297 | 29,703 | 0 (0.00%) | - | 99 ms | 101 ms | 105 ms | 141 ms |

no failed requests after the fault started

### Timeline (5-second buckets by request start)

| t | requests | failed | p50 | p95 | max | event |
|---|---|---|---|---|---|---|
| 0 | 492 | 0 | 99 ms | 103 ms | 107 ms |  |
| 5 | 495 | 0 | 99 ms | 102 ms | 143 ms |  |
| 10 | 500 | 0 | 99 ms | 101 ms | 102 ms |  |
| 15 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 20 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 25 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 30 | 500 | 0 | 98 ms | 105 ms | 307 ms | fault: Redis pod deleted; recover: new Redis pod answers PING |
| 35 | 497 | 0 | 99 ms | 106 ms | 132 ms |  |
| 40 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 45 | 500 | 0 | 99 ms | 100 ms | 104 ms |  |
| 50 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 55 | 500 | 0 | 99 ms | 103 ms | 108 ms |  |
| 60 | 500 | 0 | 99 ms | 102 ms | 127 ms |  |
| 65 | 497 | 0 | 99 ms | 102 ms | 130 ms |  |
| 70 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 75 | 500 | 0 | 98 ms | 101 ms | 105 ms |  |
| 80 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 85 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 90 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 95 | 496 | 0 | 99 ms | 102 ms | 135 ms |  |
| 100 | 500 | 0 | 99 ms | 101 ms | 108 ms |  |
| 105 | 500 | 0 | 99 ms | 101 ms | 102 ms |  |
| 110 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 115 | 500 | 0 | 99 ms | 102 ms | 105 ms |  |
| 120 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 125 | 497 | 0 | 99 ms | 101 ms | 132 ms |  |
| 130 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 135 | 500 | 0 | 99 ms | 100 ms | 102 ms |  |
| 140 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 145 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 150 | 500 | 0 | 98 ms | 100 ms | 104 ms |  |
| 155 | 497 | 0 | 99 ms | 104 ms | 129 ms |  |
| 160 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 165 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 170 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 175 | 500 | 0 | 99 ms | 102 ms | 108 ms |  |
| 180 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 185 | 497 | 0 | 99 ms | 103 ms | 131 ms |  |
| 190 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 195 | 500 | 0 | 99 ms | 104 ms | 135 ms |  |
| 200 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 205 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 210 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 215 | 498 | 0 | 98 ms | 101 ms | 124 ms |  |
| 220 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 225 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 230 | 500 | 0 | 99 ms | 101 ms | 128 ms |  |
| 235 | 500 | 0 | 100 ms | 104 ms | 113 ms |  |
| 240 | 500 | 0 | 98 ms | 100 ms | 101 ms |  |
| 245 | 498 | 0 | 99 ms | 101 ms | 122 ms |  |
| 250 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 255 | 500 | 0 | 99 ms | 101 ms | 103 ms |  |
| 260 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 265 | 500 | 0 | 99 ms | 101 ms | 104 ms |  |
| 270 | 500 | 0 | 98 ms | 100 ms | 107 ms |  |
| 275 | 498 | 0 | 99 ms | 101 ms | 121 ms |  |
| 280 | 500 | 0 | 99 ms | 101 ms | 115 ms |  |
| 285 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 290 | 500 | 0 | 98 ms | 100 ms | 102 ms |  |
| 295 | 500 | 0 | 99 ms | 103 ms | 108 ms |  |
| 300 | 500 | 0 | 99 ms | 101 ms | 105 ms |  |
| 305 | 497 | 0 | 99 ms | 105 ms | 141 ms |  |
| 310 | 500 | 0 | 99 ms | 101 ms | 102 ms |  |
| 315 | 500 | 0 | 98 ms | 101 ms | 103 ms |  |
| 320 | 500 | 0 | 99 ms | 101 ms | 107 ms |  |
| 325 | 500 | 0 | 99 ms | 101 ms | 106 ms |  |
| 330 | 42 | 0 | 99 ms | 101 ms | 101 ms |  |

### Alerts (polled every 10 s)

- LimitStoreDown{}: pending at fault+12s, gone at fault+43s
demo key's spend today at the end: 2844471000 nano-USD

### Limit store messages in the gateway logs
  fault+0.2s 6nnwb limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.2s wrqfb limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.3s rxf4n limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.3s z58g8 limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.3s cg5rx limit store is down fail_open=True error=read tcp 10.244.1.34:34672->10.96.157.135:6379: i/o timeout
  fault+0.3s 5t695 limit store is down fail_open=True error=read tcp 10.244.2.5:37234->10.96.157.135:6379: i/o timeout
  fault+0.3s 6dtqq limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.4s tbqqg limit store is down fail_open=True error=read tcp 10.244.1.35:53100->10.96.157.135:6379: i/o timeout
  fault+0.4s w6wwf limit store is down fail_open=True error=dial tcp 10.96.157.135:6379: connect: connection refused
  fault+0.4s 9shzr limit store is down fail_open=True error=EOF
  fault+3.6s w6wwf limit store is back 
  fault+3.6s 6nnwb limit store is back 
  fault+3.7s wrqfb limit store is back 
  fault+3.7s z58g8 limit store is back 
  fault+3.8s rxf4n limit store is back 
  fault+3.9s 9shzr limit store is back 
  fault+4.0s cg5rx limit store is back 
  fault+4.1s 6dtqq limit store is back 
  fault+4.3s 5t695 limit store is back 
  fault+4.6s tbqqg limit store is back 
  limit store is down: 10 times, first fault+0.2s, median fault+0.3s, last fault+0.4s
  limit store is back: 10 times, first fault+3.6s, median fault+3.9s, last fault+4.6s

### Gateway metrics over the test (Prometheus)
  sum by (status) (round(increase(llm_gateway_requests_total[461s])))
    = {status=200} 3.412e+04
  histogram_quantile(0.95, sum by (le) (rate(llm_gateway_overhead_seconds_bucket[461s])))
    = {} 0.002439
  max_over_time(llm_gateway:overhead_slow:ratio_rate5m[461s])
    = {} 0.001241
  min_over_time(min(llm_gateway_limit_store_up)[461s:15s])
    = {} 0
```
</details>

<details><summary>Redis day counter vs ledger today (demo key), gitops-7: before and after the release and after each run</summary>

```
snapshot [before the release (Redis empty after the Docker restart)] 16:30:07: redis day counter=0 ledger today=1984430000 nano-USD
snapshot [after the release (each new pod rebuilds once at startup)] 16:32:10: redis day counter=1987030000 ledger today=1987030000 nano-USD
snapshot [after the hang run] 16:39:41: redis day counter=2415536000 ledger today=2416043000 nano-USD
snapshot [after the kill run] 16:47:22: redis day counter=2844471000 ledger today=2845056000 nano-USD
```
</details>

<details><summary>Gateway log lines of the budget rebuild (time UTC, pod, keys, counters raised)</summary>

```
16:31:00.775 9shzr budget counters rebuilt from the usage ledger keys=1 raised=2 
16:31:20.542 w6wwf budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:20.677 tbqqg budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:20.679 cg5rx budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:22.146 5t695 budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:42.551 wrqfb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:42.552 6dtqq budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:42.553 6nnwb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:44.626 rxf4n budget counters rebuilt from the usage ledger keys=1 raised=0 
16:31:45.460 z58g8 budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.473 w6wwf budget counters rebuilt from the usage ledger keys=1 raised=2 
16:35:47.481 rxf4n budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.503 6nnwb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.649 z58g8 budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.715 cg5rx budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.808 9shzr budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:47.923 5t695 budget counters rebuilt from the usage ledger keys=1 raised=1 
16:35:47.958 tbqqg budget counters rebuilt from the usage ledger keys=1 raised=2 
16:35:47.987 wrqfb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:35:48.086 6dtqq budget counters rebuilt from the usage ledger keys=1 raised=2 
16:40:30.482 z58g8 budget counters rebuilt from the usage ledger keys=1 raised=2 
16:40:30.492 w6wwf budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:30.514 6nnwb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:30.555 wrqfb budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:30.647 rxf4n budget counters rebuilt from the usage ledger keys=1 raised=1 
16:40:30.743 9shzr budget counters rebuilt from the usage ledger keys=1 raised=1 
16:40:30.782 cg5rx budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:30.815 6dtqq budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:30.987 5t695 budget counters rebuilt from the usage ledger keys=1 raised=0 
16:40:31.398 tbqqg budget counters rebuilt from the usage ledger keys=1 raised=0 
```
</details>
