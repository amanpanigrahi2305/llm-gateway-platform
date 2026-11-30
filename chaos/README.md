# Chaos experiments

Five planned failures on the kind cluster, with steady traffic flowing. Each
experiment has a hypothesis written before the run, a script that injects one
fault at a known time, the measured result, and the fix if one was needed.
Only the mock providers are used (no LLM cost).

How they work: `lib.sh` sends 100 requests/s with k6 (an open model: the rate
does not drop when answers slow down) through the NodePort, records every
request, polls Prometheus for alerts every 10 s, and `report.py` turns a run
into failures and latency before, during and after the fault, a 5-second
timeline, and when each alert was pending, firing and gone. Each write-up
keeps the raw output.

```
make gitops-up                          # kind + Argo CD release + monitoring
chaos/01-provider-outage.sh
chaos/02-provider-slow.sh
MODE=hang chaos/03-redis-down.sh        # or MODE=kill
MODE=evict-pdb chaos/04-gateway-pods.sh # or evict-nopdb, kill
chaos/05-node-drain.sh
```

## Results

| # | Fault | Failed requests | What it found | Fix |
|---|---|---|---|---|
| 1 | [primary provider returns 503](01-provider-outage.md) | 0 | Failover and the breaker work as designed | none needed |
| 2 | [primary provider slow (first token after 8 s, limit 5 s)](02-provider-slow.md) | 0 | **The first-token timeout only covered streams**: every normal request waited 8–10 s, no breaker, no alert | b88d767: normal requests are streamed upstream too; p50 back to 99 ms, breakers open in 6 s |
| 3 | [Redis hung or deleted](03-redis-down.md) | 0 | **A hung Redis cost a timeout per request** (p95 2.67 s bursts); **budgets forget spend** made while Redis is down, and a new Redis restarts them from zero | f8130a1: skip the store for 1 s after an error (p95 105 ms during the pause); 1fc0b0d: rebuild the budget counters from the ledger after an outage (missing spend $0.25–0.48 → $0.0005) |
| 4 | [gateway pods evicted / killed](04-gateway-pods.md) | 0 with the PDB, 247 without, 12 on a crash | The PDB works; without it no pod was ready for 2–3 s | none needed (keep the PDB) |
| 5 | [node drain](05-node-drain.md) | 3,080, and 3,057 with the fix (both dev mocks were on that node) | **A breaker of an idle backup provider stayed "open" for good**, so `ProviderCircuitOpen` never cleared; the 30 s cool-down added 8–23 s of 503 after the mocks were back | 2794150: the breaker leaves "open" on a timer; the alert now clears 64 s after the drain; cool-down length open |

### Experiment 3: budgets before and after the ledger rebuild

Demo key, 100 requests/s for 330 s, Redis down from t=30 s. "Before" is
`gitops-5` (store backoff only), "after" is `gitops-7` (1fc0b0d: budget
counters rebuilt from the usage ledger when Redis is back, and at startup).

| | Redis paused 180 s, before | Redis paused 180 s, after | Redis pod deleted, before | Redis pod deleted, after |
|---|---|---|---|---|
| failed requests | 0 | 0 | 0 | 0 |
| requests over 1 s | 36 | 0 | 1 | 0 |
| day counter at the end | grew $0.178412 | $2.415536 | $0.383695 | $2.844471 |
| ledger, the same moment | grew $0.428870 | $2.416043 | $0.860606 | $2.845056 |
| **spend missing from the budget** | **$0.250458** | **$0.000507 (0.02%)** | **$0.476911 (55%)** | **$0.000585 (0.02%)** |

The pods rebuilt about 3 s after the pause ended, and right after the new
Redis answered. Redis had also been empty after a Docker restart: before the
`gitops-7` rollout the counter was $0 against $1.98443 in the ledger, after
it both were $1.98703. Details and raw output: [03-redis-down.md](03-redis-down.md).

## What the experiments taught

- **Measure what the user feels, not only what the SLO measures.** In chaos 2
  the latency SLO (gateway overhead) stayed green while every user waited
  8–10 s. The fix was in the timeouts, and the gap is written down in
  `docs/SLOs.md`.
- **Library defaults decide behavior under failure.** A hung Redis was
  survivable only because go-redis stops dialing after 20 failures; its
  1.2 s pool timeout still shows in short network stalls (open).
- **Fail open has a cost that does not show in any error rate**: the spend
  made during the outage never reaches the budgets (chaos 3).
- **State that changes only on traffic goes stale where there is no
  traffic** (chaos 5): an idle backup's breaker, and its alert, stayed open.
- **The PDB is worth its 1.5 minutes per drain** (chaos 4).
- **A fix has a price; measure it.** The chaos 2 fix costs 20–43% more CPU
  per request, so one pod's limit on the laptop fell from about 400 to
  200 req/s. Found by running the capacity test again and an A/B of old and
  new code (`docs/evidence/phase5-capacity.md`); kept on purpose.

## Caveats

- The laptop is noisy: the WSL clock steps back about 2 s every ~30 s
  (5-second buckets with ~690 requests instead of 500), kind sometimes stalls
  DNS and network for a second, and pod starts slow down everything on the
  machine. Each write-up says where that shows.
- The dev mocks and Redis are single replicas; on AWS the providers are
  external and Redis is ElastiCache with a replica, so chaos 5 would only move
  gateway pods there.
- Not covered: network faults between pods (added latency, partitions),
  which need a tool such as Chaos Mesh; a provider that is slow but under its
  first-token timeout (no alert yet).
