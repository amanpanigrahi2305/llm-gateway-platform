# Phase 5 evidence: capacity of one pod and HPA scale-out time

Raw output of `docs/evidence/phase5-capacity.sh` (below), run on 2026-11-26
against commit 886c4ee code (images `p5`). Load: k6 2.4.0 as a Job inside the
kind cluster (`scripts/loadtest/k6-job.sh`), constant arrival rate, mock
providers only (no LLM cost). The test release runs in its own namespace
(`deploy/kind/perf-values.yaml`): 1 gateway pod with a 1-CPU limit, its own
mocks, Redis and Postgres, not scraped by Prometheus.

**Where this ran matters.** kind runs inside Docker Desktop on WSL2 on a
laptop that was also running the main release (10 pods), monitoring, Argo CD,
and Windows programs that take CPU now and then (one is the Windows "System"
process at about 1.7 cores). Network calls are expensive here: Redis spent
93% of its CPU outside its own commands (3.23 s running 624,336 commands, 43.40 s
of CPU in total). These numbers are for comparing changes on this machine,
not for sizing production; Phase 6b re-measures on EKS.

## Results

| Rate (req/s) | Gateway CPU | Overhead p95 / p99 | Client p95 | Failed | Within SLOs |
|---|---|---|---|---|---|
| 100 | 0.36 cores | 2.3 / 2.5 ms | 105.7 ms | 0 | yes |
| 200 | 0.64 cores | 2.2 / 2.5 ms | 105.1 ms | 0 | yes |
| 300 | 0.89 cores | 2.2 / 5.2 ms | 107.0 ms | 0 | yes |
| **400** | **0.99 cores (the limit)** | **3.5 / 12.2 ms** | 126.8 ms | 0 | yes |
| 500, try 1 | 1.00 cores, throttled | 54.4 / 484 ms | 305.3 ms | 0 | **no** (p95 > 50 ms) |
| 500, try 2 | 1.00 cores, throttled | 9.2 / 45.9 ms | 148.3 ms | 0 | yes |
| 600 | 1.00 cores, throttled | 35.9 / 205 ms | 237.9 ms | 0 | yes (p95), with a bad p99 |

(Overhead = request time minus time inside provider calls, from the pod's
`llm_gateway_overhead_seconds` histogram. The mock answers in ~102 ms.)

- **Max requests per second per pod: about 400.** At 400 req/s the pod uses
  its whole CPU limit and still keeps overhead p99 at 12 ms. Above that it is
  throttled (22% of all CFS periods during the test, 100% in the worst minute):
  nothing fails, but requests queue, p99 overhead goes to 46–484 ms, and one
  of two 500 req/s runs broke the 50 ms p95 SLO. The script's "max rate that
  passed: 600" counts only the p95 rule; rates above 600 were not tested.
- **CPU per request: 3.6 ms at 100 req/s, 2.5 ms at 400 req/s.** It falls
  with load (fewer idle wake-ups per request). With the Redis numbers above,
  most of it is network I/O, which is costly on this laptop.
- **The dependencies were not the limit:** mock-a ≤ 473m, Redis ≤ 161m,
  Postgres ≤ 93m at every step; the ledger wrote every request (0 failed,
  0 dropped).
- **HPA scale-out (200 req/s on 1 pod, target 70% of the 250m request):**
  first scale-out decision at **t=30 s**, 4 pods wanted and **all 4 ready at
  t=45 s**, 0 failed requests, client p99 117 ms. The HPA doubles at most per
  15 s (1 → 2 → 4), as configured in the chart.
- **Planning number:** about 300 req/s per pod (0.89 cores, overhead p99
  5 ms) leaves 25% headroom on this machine.

### What this says about the HPA settings

The HPA target (70% of a 250m request = 175m) is reached at about 60 req/s
per pod, while one pod can serve about 400. So the HPA adds pods long before a
pod is full. That is on purpose: scale-out took 30–60 s to decide and 45–87 s
to have all pods ready (three runs, below), and during that time the existing
pods must take the extra load. Starting at ~15% of capacity means a pod can
absorb a ~6x jump in traffic while new pods start. The cost is more pods
than strictly needed. Revisit with EKS numbers.

### Earlier runs of the same HPA test

The script was run three times while it was being written (the capacity
part changed between runs; the HPA part did not). HPA results of all three:

| Run | First scale-out decision | All 4 pods ready | Failed | Client p99 | Client max |
|---|---|---|---|---|---|
| 1 | t=60 s | t=87 s | 0 | 259.1 ms | 1.97 s |
| 2 | t=44 s | t=65 s | 0 | 289.7 ms | 2.50 s |
| 3 (below) | t=30 s | t=45 s | 0 | 117.5 ms | 2.37 s |

The spread comes from metrics-server timing: it reports CPU over a 15 s
window, the HPA checks every 15 s, and in run 1 one reading did not change
for 30 s.

### Fixed while writing the test

- The first runs failed steps because k6 skipped 0.1–1.2% of the requests: it
  adds virtual users too slowly to cover a short latency spike. All users now
  exist from the start (enough for 1 s answers at the full rate).
- The laptop is noisy, so a failed step runs once more; both tries are in the
  table (500 req/s above).

## Raw output

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-bdnbp Running llm-gateway-worker
  llm-gateway-mock-a-5cd459d898-r56pg Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-ggtrb Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-tlqrb Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-vfcdg Running llm-gateway-worker2
  100 req/s, try 1: pass
  200 req/s, try 1: pass
  300 req/s, try 1: pass
  400 req/s, try 1: pass
  500 req/s, try 1: fail
  500 req/s, try 2: pass
  600 req/s, try 1: pass
Redis during the steps: 624336 commands, 3.23 s running them, 43.40 s of CPU in total (93% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 6,001 (100/s) | 0 | 104.08 / 105.66 / 111.81 | 0.91 / 2.33 / 2.49 | 0.36 cores | 3.60 ms | 102.0 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 103.76 / 105.14 / 111.83 | 0.82 / 2.2 / 2.47 | 0.64 cores | 3.20 ms | 101.9 ms | yes |
| 300 (1) | 18,001 (300/s) | 0 | 103.68 / 107.03 / 162.74 | 0.8 / 2.18 / 5.22 | 0.89 cores | 2.95 ms | 102.2 ms | yes |
| 400 (1) | 24,000 (400/s) | 0 | 103.73 / 126.75 / 157.98 | 0.82 / 3.47 / 12.22 | 0.99 cores | 2.49 ms | 102.7 ms | yes |
| 500 (1) | 30,001 (500/s) | 0 | 104.39 / 305.25 / 826.36 | 0.9 / 54.4 / 484.08 | 1.00 cores | 2.00 ms | 108.4 ms | no: overhead_ok |
| 500 (2) | 30,001 (500/s) | 0 | 104.13 / 148.33 / 267.87 | 0.88 / 9.21 / 45.91 | 1.00 cores | 2.00 ms | 104.5 ms | yes |
| 600 (1) | 36,000 (600/s) | 0 | 114.43 / 237.94 / 474.7 | 1.2 / 35.85 / 204.82 | 1.00 cores | 1.67 ms | 109.2 ms | yes |

max rate that passed: 600 req/s per pod
  100/s try 1: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1795732125=225m llm-gateway=336m llm-gateway-mock-a=124m llm-gateway-mock-b=1m llm-gateway-postgres=46m llm-gateway-redis=65m
  200/s try 1: status={'200': 12001} ledger={'written': 12001} dropped=0 max_vus=200
    top: k6-1795732203=435m llm-gateway=563m llm-gateway-mock-a=256m llm-gateway-mock-b=1m llm-gateway-postgres=93m llm-gateway-redis=115m
  300/s try 1: status={'200': 18001} ledger={'written': 18001} dropped=0 max_vus=300
    top: k6-1795732280=520m llm-gateway=784m llm-gateway-mock-a=409m llm-gateway-mock-b=2m llm-gateway-postgres=69m llm-gateway-redis=134m
  400/s try 1: status={'200': 24000} ledger={'written': 24000} dropped=0 max_vus=400
    top: k6-1795732358=714m llm-gateway=838m llm-gateway-mock-a=407m llm-gateway-mock-b=1m llm-gateway-postgres=55m llm-gateway-redis=120m
  500/s try 1: status={'200': 30001} ledger={'written': 30001} dropped=0 max_vus=500
    top: k6-1795732433=702m llm-gateway=1002m llm-gateway-mock-a=473m llm-gateway-mock-b=1m llm-gateway-postgres=56m llm-gateway-redis=161m
  500/s try 2: status={'200': 30001} ledger={'written': 30001} dropped=0 max_vus=500
    top: k6-1795732513=671m llm-gateway=902m llm-gateway-mock-a=449m llm-gateway-mock-b=1m llm-gateway-postgres=89m llm-gateway-redis=143m
  600/s try 1: status={'200': 36000} ledger={'written': 36000} dropped=0 max_vus=600
    top: k6-1795732589=795m llm-gateway=920m llm-gateway-mock-a=458m llm-gateway-mock-b=2m llm-gateway-postgres=55m llm-gateway-redis=158m

## B. HPA scale-out: 200 req/s for 180 s on 1 pod
HPA: 1 to 4 pods, target 70% of the 250m CPU request.
before: llm-gateway   Deployment/llm-gateway   cpu: 1%/70%   1     4     1     19s
k6: {"target_rps":200,"duration":"180s","requests":36001,"dropped":0,"ok":36001,"http_4xx":0,"http_5xx":0,"conn_error":0,"p50_ms":103.89,"p95_ms":105.69,"p99_ms":117.46,"max_ms":2366.46,"max_vus":200}
timeline (every 2 s, only when something changed; t = seconds since the load started):
  t=0 cpu=1% replicas=1 desired=1 ready=1
  t=13 cpu=71% replicas=1 desired=1 ready=1
  t=30 cpu=244% replicas=1 desired=2 ready=1
  t=33 cpu=244% replicas=1 desired=2 ready=2
  t=45 cpu=218% replicas=2 desired=4 ready=4
  t=58 cpu=136% replicas=4 desired=4 ready=4
  t=73 cpu=69% replicas=4 desired=4 ready=4
  t=89 cpu=59% replicas=4 desired=4 ready=4
  t=105 cpu=69% replicas=4 desired=4 ready=4
  t=117 cpu=64% replicas=4 desired=4 ready=4
  t=133 cpu=67% replicas=4 desired=4 ready=4
  t=148 cpu=63% replicas=4 desired=4 ready=4
  t=164 cpu=75% replicas=4 desired=4 ready=4
  t=180 cpu=63% replicas=4 desired=4 ready=4
first scale-out decision: t=30s; most pods wanted: 4; all 4 ready: t=45s
pods near the end of the load: llm-gateway-c98d57c59-bdnbp 179m; llm-gateway-c98d57c59-gchtp 183m; llm-gateway-c98d57c59-ghxnn 203m; llm-gateway-c98d57c59-x4cvz 187m; 
HPA events:
  SuccessfulRescale   New size: 2; reason: cpu resource utilization (percentage of request) above target
  SuccessfulRescale   New size: 4; reason: cpu resource utilization (percentage of request) above target

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[884s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[884s]))
    = {container=gateway} 0.2199; {container=mock} 0.0001476
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[884s:15s]))
    = {container=gateway} 1; {container=mock} 0.03226
```
