# Phase 5 evidence: capacity of one pod and HPA scale-out time

`docs/evidence/phase5-capacity.sh` steps the request rate on one gateway pod
(1-CPU limit, its own mocks, Redis and Postgres in namespace `perf`, not
scraped by Prometheus), with k6 2.4.0 as a Job inside the kind cluster
(`scripts/loadtest/k6-job.sh`), constant arrival rate, mock providers only
(no LLM cost). A step passes with under 0.1% errors, gateway overhead p95 at
most 50 ms, and at least 99% of the planned requests sent; a failed step runs
once more because the laptop is noisy.

It was run twice:

- **Run 2 (2026-11-30, final code: 2a0c5a2, the code of `gitops-5`)**, below.
  The breaker fix released later as `gitops-6` (2794150) only adds a timer
  when a breaker opens; it does not touch the request path.
- **Run 1 (2026-11-26, code of 886c4ee)**, further down: before the two
  Phase 5 fixes found by the chaos tests.

**Where this ran matters.** kind runs inside Docker Desktop on WSL2 on a
laptop that also runs the main release (10 pods), monitoring, Argo CD and
Windows programs. These numbers are for comparing changes on this machine,
not for sizing production; Phase 6b re-measures on EKS.

## Run 2: final code

| Rate (req/s) | Sent | Failed | Gateway CPU | CPU per request | Overhead p95 / p99 | Client p95 | Within SLOs |
|---|---|---|---|---|---|---|---|
| 100 | 6,001 | 0 | 0.47 cores | 4.65 ms | 2.4 / 2.5 ms | 100 ms | yes |
| **200** | 12,001 | 0 | 0.86 cores | 4.30 ms | **9.5 / 40.1 ms** | 165 ms | **yes** |
| 300, try 1 | 17,452 (291/s) | 0 | 0.96 cores, throttled | 3.30 ms | 320 / 956 ms | 1.15 s | no |
| 300, try 2 | 10,449 (174/s) | 348 | 0.76 cores, throttled | 4.35 ms | 413 / 1,000 ms | 4.93 s | no |
| 250, try 1 | 14,151 (236/s) | 100 (503) | 0.93 cores, throttled | 3.95 ms | 54 / 509 ms | 938 ms | no |
| 250, try 2 | 14,883 (248/s) | 0 | 0.95 cores, throttled | 3.81 ms | 95 / 405 ms | 587 ms | no (p95 > 50 ms) |

(Steps in the order they ran: after 300 failed twice, the script tried 250.)

- **Max requests per second per pod: about 200** (run 1: about 400). At 250
  and 300 req/s the pod is CPU-throttled (18% of all CFS periods over the
  test, 74% in the worst minute): requests queue and the overhead p95 breaks
  the 50 ms SLO. The ledger wrote every successful request.
- **HPA scale-out (200 req/s on 1 pod):** first scale-out decision at
  **t=52 s**, 4 pods wanted and **all 4 ready at t=69 s**; 35,354 requests, 0
  failed, but k6 could not start 647 (1.8%) on time and the client p99 was
  1.35 s while the single pod was overloaded. Over the four runs so far:
  decision at 30–60 s, all pods ready at 45–87 s.
- **Planning number: 150 req/s per pod.** At 200 req/s the pod already used
  0.81–0.86 cores and its overhead p99 reached 40–66 ms (here and in the A/B
  below); 150 was not measured on its own.

## Why the capacity halved: an A/B of the streaming change

Between run 1 and run 2 the request path changed in one way that matters:
b88d767 (found by chaos 2) calls the provider in streaming mode for normal
requests too and joins the chunks, so the first-token timeout covers every
request. The only other code change, the limit-store backoff (f8130a1), is
one atomic read per request. To separate the code from the laptop's state,
an A/B built the old code (886c4ee, in a git worktree) and the new code
(2a0c5a2) as the same image tag, one after the other, and ran the capacity
steps at 100 and 200 req/s four times: old, new, old, new. Same script, same
cluster, 22 minutes in total. The script is `docs/evidence/phase5-capacity-ab.sh`
(this run used the same steps from a local copy).

| Run | CPU per request at 100 req/s | at 200 req/s | Gateway CPU at 200 req/s | Overhead p95 at 200 | Failed |
|---|---|---|---|---|---|
| old, 1 | 3.91 ms (second try; the first was noisy: 4.55 ms) | 3.61 ms | 0.72 cores | 4.5 ms | 0 |
| new, 1 | 5.50 ms | 4.11 ms | 0.81 cores | 3.6 ms | 0 |
| old, 2 | 3.51 ms | 3.17 ms | 0.64 cores | 4.3 ms | 0 |
| new, 2 | 5.07 ms | 4.04 ms | 0.81 cores | 3.0 ms | 0 |
| **change** | **+43%** (3.71 → 5.29 ms) | **+20%** (3.39 → 4.08 ms) | +19% | - | - |

- **The streaming change costs 20–43% more gateway CPU per request** against
  the mock: the gateway now parses one SSE chunk per word of the mock's
  answer instead of one JSON answer. That is most of the drop from ~400 to ~200 req/s per pod. The
  old code's numbers today (0.64–0.72 cores at 200 req/s) match run 1 (0.64
  cores), so the laptop was in a similar state.
- Client latency did not get worse: p50 was 97–99 ms with the new code
  against 104–105 ms with the old, probably because the mock finishes a
  streamed answer a few milliseconds sooner than a normal one (mean mock call
  at 100 req/s: 96.6–99.1 ms new, 102.4–102.9 ms old), a property of the mock.
- **The trade-off is kept on purpose.** Without it, a provider that hangs
  holds every normal request for up to 5 minutes, and nothing fails over
  (`chaos/02-provider-slow.md`). CPU is the cheaper problem: more pods, or a
  cheaper chunk parser later. With real providers an answer has more chunks
  than the mock's, so the cost per request grows with answer length; real
  answers also take seconds, so a pod is more likely limited by open
  connections than by CPU. Both are to be measured on EKS.

## Run 1: code of 886c4ee (2026-11-26), before the Phase 5 fixes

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

### Results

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

#### What this says about the HPA settings

The HPA target (70% of a 250m request = 175m) is reached at about 60 req/s
per pod, while one pod can serve about 400. So the HPA adds pods long before a
pod is full. That is on purpose: scale-out took 30–60 s to decide and 45–87 s
to have all pods ready (three runs, below), and during that time the existing
pods must take the extra load. Starting at ~15% of capacity means a pod can
absorb a ~6x jump in traffic while new pods start. The cost is more pods
than strictly needed. Revisit with EKS numbers.

#### Earlier runs of the same HPA test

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

#### Fixed while writing the test

- The first runs failed steps because k6 skipped 0.1–1.2% of the requests: it
  adds virtual users too slowly to cover a short latency spike. All users now
  exist from the start (enough for 1 s answers at the full rate).
- The laptop is noisy, so a failed step runs once more; both tries are in the
  table (500 req/s above).

### Raw output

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

## Raw output, run 2 (final code)

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-5ksq9 Running llm-gateway-worker2
  llm-gateway-mock-a-5cd459d898-jnmzg Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-sm4qj Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-4x4wp Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-zr9km Running llm-gateway-worker2
  100 req/s, try 1: pass
  200 req/s, try 1: pass
  300 req/s, try 1: fail
  300 req/s, try 2: fail
  250 req/s, try 1: fail
  250 req/s, try 2: fail
Redis during the steps: 272061 commands, 3.40 s running them, 25.55 s of CPU in total (87% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 6,001 (100/s) | 0 | 97.85 / 100.39 / 104.66 | 0.98 / 2.36 / 2.49 | 0.47 cores | 4.65 ms | 95.7 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 98.78 / 165.31 / 269.02 | 1.2 / 9.54 / 40.08 | 0.86 cores | 4.30 ms | 102.8 ms | yes |
| 250 (1) | 14,151 (236/s) | 100 | 104.21 / 937.64 / 2880.6 | 1.31 / 53.84 / 508.83 | 0.93 cores | 3.95 ms | 147.3 ms | no: errors_ok, overhead_ok, full_rate |
| 250 (2) | 14,883 (248/s) | 0 | 104.39 / 586.53 / 1128.57 | 1.61 / 94.52 / 404.74 | 0.95 cores | 3.81 ms | 130.7 ms | no: overhead_ok |
| 300 (1) | 17,452 (291/s) | 0 | 106.06 / 1150.4 / 1746.97 | 1.16 / 319.63 / 956.44 | 0.96 cores | 3.30 ms | 157.7 ms | no: overhead_ok, full_rate |
| 300 (2) | 10,449 (174/s) | 348 | 350.64 / 4925.84 / 10006 | 2.09 / 412.91 / 1000.0 | 0.76 cores | 4.35 ms | 833.6 ms | no: errors_ok, overhead_ok, full_rate |

max rate that passed: 200 req/s per pod
  100/s try 1: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1796001059=229m llm-gateway=485m llm-gateway-mock-a=299m llm-gateway-mock-b=2m llm-gateway-postgres=68m llm-gateway-redis=78m
  200/s try 1: status={'200': 12001} ledger={'written': 12001} dropped=0 max_vus=200
    top: k6-1796001130=580m llm-gateway=875m llm-gateway-mock-a=599m llm-gateway-mock-b=4m llm-gateway-postgres=174m llm-gateway-redis=194m
  250/s try 1: status={'200': 14051, '503': 100} ledger={'written': 14151} dropped=850 max_vus=250
    top: k6-1796001405=685m llm-gateway=971m llm-gateway-mock-a=639m llm-gateway-mock-b=5m llm-gateway-postgres=392m llm-gateway-redis=289m
  250/s try 2: status={'200': 14883} ledger={'written': 14883} dropped=118 max_vus=250
    top: k6-1796001485=733m llm-gateway=943m llm-gateway-mock-a=687m llm-gateway-mock-b=2m llm-gateway-postgres=109m llm-gateway-redis=137m
  300/s try 1: status={'200': 17452} ledger={'written': 17452} dropped=549 max_vus=300
    top: k6-1796001199=668m llm-gateway=1144m llm-gateway-mock-a=666m llm-gateway-mock-b=2m llm-gateway-postgres=200m llm-gateway-redis=194m
  300/s try 2: status={'200': 10138, '499': 109, '503': 66, '504': 136} ledger={'written': 10449} dropped=7508 max_vus=300
    top: k6-1796001287=804m llm-gateway=832m llm-gateway-mock-a=594m llm-gateway-mock-b=5m llm-gateway-postgres=283m llm-gateway-redis=237m

## B. HPA scale-out: 200 req/s for 180 s on 1 pod
HPA: 1 to 4 pods, target 70% of the 250m CPU request.
before: llm-gateway   Deployment/llm-gateway   cpu: 11%/70%   1     4     1     17s
k6: {"target_rps":200,"duration":"180s","requests":35354,"dropped":647,"ok":35354,"http_4xx":0,"http_5xx":0,"conn_error":0,"p50_ms":102.68,"p95_ms":742.62,"p99_ms":1348.34,"max_ms":2654.6,"max_vus":200}
timeline (every 2 s, only when something changed; t = seconds since the load started):
  t=1 cpu=11% replicas=1 desired=1 ready=1
  t=14 cpu=2% replicas=1 desired=1 ready=1
  t=52 cpu=253% replicas=1 desired=2 ready=1
  t=58 cpu=253% replicas=1 desired=2 ready=2
  t=63 cpu=378% replicas=2 desired=4 ready=2
  t=69 cpu=378% replicas=2 desired=4 ready=4
  t=78 cpu=357% replicas=4 desired=4 ready=4
  t=96 cpu=166% replicas=4 desired=4 ready=4
  t=110 cpu=159% replicas=4 desired=4 ready=4
  t=123 cpu=122% replicas=4 desired=4 ready=4
  t=142 cpu=149% replicas=4 desired=4 ready=4
  t=161 cpu=144% replicas=4 desired=4 ready=4
  t=183 cpu=150% replicas=4 desired=4 ready=4
  t=189 cpu=128% replicas=4 desired=4 ready=4
  t=202 cpu=101% replicas=4 desired=4 ready=4
first scale-out decision: t=52s; most pods wanted: 4; all 4 ready: t=69s
pods near the end of the load: llm-gateway-c98d57c59-2z9k6 351m; llm-gateway-c98d57c59-5ksq9 332m; llm-gateway-c98d57c59-87wsp 384m; llm-gateway-c98d57c59-9mpbt 436m; 
HPA events:
  SuccessfulRescale   New size: 2; reason: cpu resource utilization (percentage of request) above target
  SuccessfulRescale   New size: 4; reason: cpu resource utilization (percentage of request) above target

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[854s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[854s]))
    = {container=gateway} 0.179; {container=mock} 0.03392
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[854s:15s]))
    = {container=gateway} 0.7354; {container=mock} 0.1238
```

## Raw output, A/B (log)

```
old worktree at 886c4ee, new = 2a0c5a2
== old-1: build p5 from 886c4ee 01:25:20
make: warning:  Clock skew detected.  Your build may be incomplete.
   exit 0 01:32:11
| 100 (1) | 5,856 (98/s) | 0 | 105.24 / 200.33 / 1691.63 | 1.72 / 11.03 / 247.31 | 0.44 cores | 4.55 ms | 125.2 ms | no: full_rate |
| 100 (2) | 6,001 (100/s) | 0 | 104.86 / 110.97 / 139.62 | 1.5 / 2.47 / 8.6 | 0.39 cores | 3.91 ms | 102.9 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 104.88 / 126.12 / 329.58 | 1.46 / 4.53 / 30.69 | 0.72 cores | 3.61 ms | 104.8 ms | yes |
== new-1: build p5 from 2a0c5a2 01:32:29
Image: "llm-gateway-mock:p5" with ID "sha256:a4f6110306b64dd65ffb2c587951a846d8a44d16054bf20e3ee9ccbdce3168b5" not yet present on node "llm-gateway-control-plane", loading...
   exit 0 01:38:52
| 100 (1) | 6,001 (100/s) | 0 | 99.03 / 127 / 180.62 | 1.56 / 4.73 / 22.03 | 0.55 cores | 5.50 ms | 99.1 ms | yes |
| 200 (1) | 11,907 (198/s) | 0 | 97.94 / 150.93 / 1052.68 | 0.94 / 3.56 / 65.52 | 0.81 cores | 4.11 ms | 112.3 ms | yes |
== old-2: build p5 from 886c4ee 01:39:10
Image: "llm-gateway-mock:p5" with ID "sha256:77a88e44fd9c8dae41a3ddad892273ed5813b17e238b27df87c75dcaa2ba0fb6" not yet present on node "llm-gateway-control-plane", loading...
   exit 0 01:42:55
| 100 (1) | 6,001 (100/s) | 0 | 104.6 / 107.69 / 116.73 | 1.32 / 2.42 / 4.03 | 0.35 cores | 3.51 ms | 102.4 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 104.35 / 119.35 / 533.42 | 0.97 / 4.34 / 143.54 | 0.64 cores | 3.17 ms | 107.5 ms | yes |
== new-2: build p5 from 2a0c5a2 01:43:13
Image: "llm-gateway-mock:p5" with ID "sha256:3aa06ad6d4fe3a844bba7a9182471444479fcf69f22e97f4349f6e46215bed0a" not yet present on node "llm-gateway-control-plane", loading...
   exit 0 01:47:33
| 100 (1) | 6,001 (100/s) | 0 | 98.34 / 105.67 / 122.35 | 1.33 / 2.44 / 5.82 | 0.51 cores | 5.07 ms | 96.6 ms | yes |
| 200 (1) | 12,000 (200/s) | 0 | 97.81 / 115.51 / 295.71 | 0.94 / 2.96 / 44.81 | 0.81 cores | 4.04 ms | 98.2 ms | yes |
old worktree removed
a/b finished
```

## Raw output, A/B run old-1

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-rxh68 Running llm-gateway-worker2
  llm-gateway-mock-a-5cd459d898-jk2zr Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-jvvqh Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-5nfq4 Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-hcxf8 Running llm-gateway-worker2
  100 req/s, try 1: fail
  100 req/s, try 2: pass
  200 req/s, try 1: pass
Redis during the steps: 95526 commands, 1.20 s running them, 10.38 s of CPU in total (88% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 5,856 (98/s) | 0 | 105.24 / 200.33 / 1691.63 | 1.72 / 11.03 / 247.31 | 0.44 cores | 4.55 ms | 125.2 ms | no: full_rate |
| 100 (2) | 6,001 (100/s) | 0 | 104.86 / 110.97 / 139.62 | 1.5 / 2.47 / 8.6 | 0.39 cores | 3.91 ms | 102.9 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 104.88 / 126.12 / 329.58 | 1.46 / 4.53 / 30.69 | 0.72 cores | 3.61 ms | 104.8 ms | yes |

max rate that passed: 200 req/s per pod
  100/s try 1: status={'200': 5856} ledger={'written': 5856} dropped=136 max_vus=100
    top: k6-1796002092=328m llm-gateway=467m llm-gateway-mock-a=209m llm-gateway-mock-b=3m llm-gateway-postgres=93m llm-gateway-redis=111m
  100/s try 2: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1796002176=299m llm-gateway=414m llm-gateway-mock-a=189m llm-gateway-mock-b=2m llm-gateway-postgres=72m llm-gateway-redis=108m
  200/s try 1: status={'200': 12001} ledger={'written': 12001} dropped=0 max_vus=200
    top: k6-1796002252=453m llm-gateway=692m llm-gateway-mock-a=300m llm-gateway-mock-b=2m llm-gateway-postgres=103m llm-gateway-redis=140m

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[412s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[412s]))
    = {container=gateway} 0.03849; {container=mock} 0.01445
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[412s:15s]))
    = {container=mock} 0.09821; {container=gateway} 0.1422
```

## Raw output, A/B run new-1

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-b54tz Running llm-gateway-worker2
  llm-gateway-mock-a-5cd459d898-x88h8 Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-hmg8k Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-h5sgd Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-mkdpz Running llm-gateway-worker2
  100 req/s, try 1: pass
  200 req/s, try 1: pass
Redis during the steps: 69728 commands, 0.76 s running them, 6.96 s of CPU in total (89% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 6,001 (100/s) | 0 | 99.03 / 127 / 180.62 | 1.56 / 4.73 / 22.03 | 0.55 cores | 5.50 ms | 99.1 ms | yes |
| 200 (1) | 11,907 (198/s) | 0 | 97.94 / 150.93 / 1052.68 | 0.94 / 3.56 / 65.52 | 0.81 cores | 4.11 ms | 112.3 ms | yes |

max rate that passed: 200 req/s per pod
  100/s try 1: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1796002581=375m llm-gateway=637m llm-gateway-mock-a=378m llm-gateway-mock-b=2m llm-gateway-postgres=114m llm-gateway-redis=121m
  200/s try 1: status={'200': 11907} ledger={'written': 11907} dropped=93 max_vus=200
    top: k6-1796002654=523m llm-gateway=1017m llm-gateway-mock-a=614m llm-gateway-mock-b=2m llm-gateway-postgres=114m llm-gateway-redis=169m

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[281s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[281s]))
    = {container=gateway} 0.04577; {container=mock} 0.006209
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[281s:15s]))
    = {container=gateway} 0.1138; {container=mock} 0.02565
```

## Raw output, A/B run old-2

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-ch2bc Running llm-gateway-worker2
  llm-gateway-mock-a-5cd459d898-llbcw Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-fq6j4 Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-lfdml Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-dmncj Running llm-gateway-worker2
  100 req/s, try 1: pass
  200 req/s, try 1: pass
Redis during the steps: 72017 commands, 0.63 s running them, 6.49 s of CPU in total (90% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 6,001 (100/s) | 0 | 104.6 / 107.69 / 116.73 | 1.32 / 2.42 / 4.03 | 0.35 cores | 3.51 ms | 102.4 ms | yes |
| 200 (1) | 12,001 (200/s) | 0 | 104.35 / 119.35 / 533.42 | 0.97 / 4.34 / 143.54 | 0.64 cores | 3.17 ms | 107.5 ms | yes |

max rate that passed: 200 req/s per pod
  100/s try 1: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1796002832=263m llm-gateway=340m llm-gateway-mock-a=144m llm-gateway-mock-b=1m llm-gateway-postgres=78m llm-gateway-redis=93m
  200/s try 1: status={'200': 12001} ledger={'written': 12001} dropped=0 max_vus=200
    top: k6-1796002903=545m llm-gateway=665m llm-gateway-mock-a=287m llm-gateway-mock-b=3m llm-gateway-postgres=112m llm-gateway-redis=142m

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[241s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[241s]))
    = {container=gateway} 0.007494; {container=mock} 0
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[241s:15s]))
    = {container=gateway} 0.05736; {container=mock} 0
```

## Raw output, A/B run new-2

```
## A. Capacity of one gateway pod (CPU limit 1), 60 s per step
  llm-gateway-c98d57c59-rssfz Running llm-gateway-worker2
  llm-gateway-mock-a-5cd459d898-9lxdg Running llm-gateway-worker2
  llm-gateway-mock-b-54d689bcc9-9fdx9 Running llm-gateway-worker2
  llm-gateway-postgres-5d86996d58-48kx9 Running llm-gateway-worker2
  llm-gateway-redis-79969dc88-8hxrq Running llm-gateway-worker2
  100 req/s, try 1: pass
  200 req/s, try 1: pass
Redis during the steps: 72108 commands, 0.75 s running them, 6.67 s of CPU in total (89% outside commands)

| req/s (try) | sent | failed | k6 p50 / p95 / p99 (ms) | overhead p50 / p95 / p99 (ms) | gateway CPU | CPU per request | mock call | pass |
|---|---|---|---|---|---|---|---|---|
| 100 (1) | 6,001 (100/s) | 0 | 98.34 / 105.67 / 122.35 | 1.33 / 2.44 / 5.82 | 0.51 cores | 5.07 ms | 96.6 ms | yes |
| 200 (1) | 12,000 (200/s) | 0 | 97.81 / 115.51 / 295.71 | 0.94 / 2.96 / 44.81 | 0.81 cores | 4.04 ms | 98.2 ms | yes |

max rate that passed: 200 req/s per pod
  100/s try 1: status={'200': 6001} ledger={'written': 6001} dropped=0 max_vus=100
    top: k6-1796003106=304m llm-gateway=500m llm-gateway-mock-a=373m llm-gateway-mock-b=2m llm-gateway-postgres=81m llm-gateway-redis=102m
  200/s try 1: status={'200': 12000} ledger={'written': 12000} dropped=0 max_vus=200
    top: k6-1796003176=445m llm-gateway=879m llm-gateway-mock-a=532m llm-gateway-mock-b=2m llm-gateway-postgres=82m llm-gateway-redis=139m

## C. CPU throttling during the test (share of CFS periods throttled)
  sum by (container) (increase(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[268s])) / sum by (container) (increase(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[268s]))
    = {container=gateway} 0.02788; {container=mock} 0.003241
  max by (container) (max_over_time((sum by (container, pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="perf",container=~"gateway|mock"}[1m])) / sum by (container, pod) (rate(container_cpu_cfs_periods_total{namespace="perf",container=~"gateway|mock"}[1m])))[268s:15s]))
    = {container=gateway} 0.06481; {container=mock} 0.008571
```
