# LLM Gateway Platform

A self-hosted, OpenAI-compatible gateway that sits between your apps and LLM
providers (OpenAI, Anthropic, Amazon Bedrock, Ollama). Apps keep using the
OpenAI SDK and change only `base_url`; the gateway handles provider keys,
failover, rate limits, budgets, cost tracking and monitoring in one place.
Written in Go, deployed with Helm, released with GitOps, tested with chaos
experiments.

**Status:** Phases 1–5 and the GitHub part of the release pipeline are done
and measured on a local [kind](https://kind.sigs.k8s.io/) cluster. The AWS
Terraform is written and checked offline but has **not been applied yet**, no
version is tagged yet (so there are no published images), and real paid
providers have not been called yet (see [Known limits](#known-limits)).

## The four problems it solves

1. **Provider outages reach your users.** The gateway retries temporary
   errors, fails over to the next provider in the alias, and opens a circuit
   breaker on a failing provider. In chaos 1 the primary provider was down for
   191 s under 100 req/s: 0 of 32,943 requests failed.
2. **Spend is invisible and unbounded.** Each client key has requests/min,
   tokens/min, daily and monthly USD limits (429 with `Retry-After`). Every
   request is priced from a price table and written to a Postgres usage
   ledger (metadata only, never prompt text).
3. **Provider keys spread across every app.** Apps get gateway keys (stored
   as SHA-256 hashes); the provider keys live only in the gateway.
4. **No single place to see LLM traffic.** Prometheus metrics (latency, time
   to first token, gateway overhead, tokens, cost per key, failovers, breaker
   state), OpenTelemetry traces with GenAI attributes, Grafana dashboards,
   SLOs with burn-rate alerts, and a runbook for every alert.

## Architecture

```mermaid
flowchart LR
  apps["Apps<br/>(OpenAI SDK, base_url = gateway)"] -->|"POST /v1/chat/completions<br/>gateway key"| gw

  subgraph k8s["Kubernetes (kind locally, EKS planned)"]
    gw["Gateway pods (Go)<br/>auth · limits · router<br/>retry · failover · breaker<br/>cost · cache"]
    redis[("Redis<br/>rate-limit and<br/>budget counters")]
    pg[("Postgres<br/>usage ledger")]
    obs["Prometheus · Alertmanager<br/>Grafana · Tempo<br/>OTel Collector"]
    argo["Argo CD +<br/>Argo Rollouts<br/>(canary)"]
  end

  gw --> redis
  gw -. "async batches" .-> pg
  gw -- "metrics :9464, traces" --> obs
  argo -- "sync from git" --> gw

  gw --> openai["OpenAI"]
  gw --> anthropic["Anthropic"]
  gw --> bedrock["Amazon Bedrock"]
  gw --> ollama["Ollama (local)"]
```

- **Request path:** check the key → check limits and budgets in Redis →
  pick the first healthy target of the alias → call it (streamed from the
  provider, so the first-token timeout covers every request) → on a temporary
  error retry with jittered backoff, then fail over → count tokens and cost →
  queue a ledger row.
- **Redis down:** `fail_open` (default) lets requests through and skips Redis
  for 1 s after an error; when Redis is back, budget counters are rebuilt from
  the ledger. `fail_closed` returns 503 instead.
- Design decisions and trade-offs per phase: [docs/DESIGN.md](docs/DESIGN.md).

## Quick start

### 1. Docker Compose (laptop: gateway, Redis, Postgres, Ollama, two mocks)

```sh
git clone https://github.com/amanpanigrahi2305/llm-gateway-platform
cd llm-gateway-platform
echo "GATEWAY_DB_PASSWORD=$(openssl rand -hex 16)" > .env
make compose-up          # measured: 22.8 s to ready, images already built
curl -s localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-local-demo-only" \
  -H "Content-Type: application/json" \
  -d '{"model":"fast","messages":[{"role":"user","content":"hi"}]}'
```

`sk-gw-local-demo-only` is a public demo key for local stacks only. Alias
`fast` goes to the mock providers, `local` to Ollama (qwen2.5:0.5b; the first
call loads the model). All ports bind to 127.0.0.1.

### 2. Helm on Kubernetes

Locally on kind (3 nodes, metrics-server, mocks, dev Redis and Postgres):

```sh
make kind-up && make deploy   # measured: 80 s + 52 s
make smoke
make gitops-up                # optional: monitoring, Argo CD, Argo Rollouts, in-cluster git server
```

On any other cluster: build and push the images yourself (`make
docker-build-multiarch`; no release is published yet), then install the
chart in `deploy/helm/llm-gateway` with your registry in `image.repository`,
your config under `config:`, and provider keys in a Secret you manage
(`existingSecret`). `deploy/kind/values.yaml` is a working example.

### 3. Terraform on AWS (not run yet; costs money)

`deploy/terraform/examples/aws-complete` builds a VPC, EKS, ElastiCache,
RDS, Secrets Manager and an ALB with WAF, then installs the chart.
`make aws-up CONFIRM=yes` / `make aws-down CONFIRM=yes`. [docs/COST.md](docs/COST.md)
**estimates** about 0.37 USD per hour while it exists and roughly 270 USD if
left running for a month (list prices, not a bill). Run `make aws-down` when
you are done. It passes `fmt`, `validate`, 13 mocked `terraform test` runs,
tflint and Checkov (289 passed, 0 failed), but it has never been applied.

## Configuration

Everything is in one YAML file; see [config.example.yaml](config.example.yaml)
(every option is commented).

```yaml
providers:
  anthropic: {type: anthropic, api_key_env: ANTHROPIC_API_KEY}
  openai:    {type: openai,    api_key_env: OPENAI_API_KEY}
aliases:                       # clients ask for an alias; targets in failover order
  smart: ["anthropic/claude-opus-5-5", "openai/<model>"]
prices:                        # USD per 1M tokens; every target needs one
  "anthropic/claude-opus-5-5": {input_per_million: 4.00, output_per_million: 20.00}
  "openai/<model>": {input_per_million: <price>, output_per_million: <price>}
policies:
  default: {requests_per_minute: 60, tokens_per_minute: 100000, daily_usd: 5, monthly_usd: 50}
keys:                          # `gateway gen-key` prints a key and its hash
  - {id: app1, owner: team-a, hash: "<sha256>", aliases: ["smart"], policy: default}
```

Provider keys never go in the file: `api_key_env` names an environment
variable. Bedrock uses the AWS credential chain (EKS Pod Identity), no key.

## Use it from an app

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="<gateway key>")
r = client.chat.completions.create(model="fast", messages=[{"role": "user", "content": "hi"}])
```

Tested with the official OpenAI Python SDK (openai 3.57.0): model list,
normal and streamed answers, usage numbers, against the mock and Ollama, with
only `base_url` changed.

## Why a gateway, not a library?

A gateway keeps provider keys in one place, shares budgets and limits across
every app and replica, gives one place to monitor and alert, and lets you
change routing (aliases, failover order, prices) without redeploying apps.
For one small app with one provider, a client library is enough.

## How keys and billing work

You bring your own provider accounts and keys; the gateway never resells
access. An admin creates gateway keys (`gateway gen-key`) and gives each a
policy with limits. Cost is an **estimate** from the price table and the
token counts the provider returns (flagged `estimated` when the provider
sends no usage); the provider's bill is the source of truth.

## Observability and SLOs

| SLO | Objective | SLI | Measured on kind |
|---|---|---|---|
| Availability | 99.9% of requests succeed over 30 days | share of non-5xx among non-4xx requests (429 budget blocks do not count) | 0 failed in chaos 1–3 and in chaos 4 with the PDB |
| Latency | 95% of requests spend ≤ 50 ms **in the gateway** | request time minus time inside provider calls | p95 4.2 ms, p99 9.5 ms at 50 req/s |

- **Alerts:** multi-window burn rates for both SLOs (14.4x 1 h/5 min and
  6x 6 h/30 min page; 3x 1 d/2 h and 1x 3 d/6 h open a ticket), plus
  `ProviderCircuitOpen`, `BudgetNearlyExhausted`, `LimitStoreDown`,
  `LedgerWritesFailing`. 13 promtool unit tests; weakening a threshold breaks
  a test (6 of 6 mutations caught).
- **Runbooks:** [observability/runbooks/](observability/runbooks/), one per
  alert. One real postmortem: [docs/postmortems/](docs/postmortems/).
- **Dashboards:** service health, cost, providers, generated as code; all 34
  panel queries return data.
- **Gap, written down on purpose:** the latency SLO leaves provider time out,
  so a slow provider does not burn it (chaos 2: overhead p95 2.5 ms while
  users waited 8–10 s). See [docs/SLOs.md](docs/SLOs.md).

## Benchmarks and chaos results

**Hardware:** one laptop, AMD Ryzen AI 9 HX PRO 375 (24 threads), 15 GB RAM
for WSL2; Docker Desktop 28.5.1; kind v0.33.0 with 3 nodes, Kubernetes
v1.36.4. Mock providers only (answer in ~100 ms; no LLM cost). The laptop
also ran monitoring, Argo CD and Windows programs, so these numbers compare
changes on this machine; they are not production sizing. Load from k6.

### Capacity of one pod (1 CPU limit), final code

| Rate | Sent | Failed | Gateway CPU | Overhead p95 / p99 | Client p95 | Within SLOs |
|---|---|---|---|---|---|---|
| 100 req/s | 6,001 | 0 | 0.47 cores | 2.4 / 2.5 ms | 100 ms | yes |
| **200 req/s** | 12,001 | 0 | 0.86 cores | **9.5 / 40.1 ms** | 165 ms | **yes** |
| 250 req/s (2 tries) | 14,151 / 14,883 | 100 / 0 | 0.93–0.95, throttled | 54 / 509 and 95 / 405 ms | 938 / 587 ms | no |
| 300 req/s (2 tries) | 17,452 / 10,449 | 0 / 348 | throttled | 320 / 956 and 413 / 1,000 ms | 1.15 / 4.93 s | no |

About **200 req/s per pod**; planning number 150. Before the chaos 2 fix the
same pod reached about 400 req/s: an A/B of old and new code (4 alternating
runs) showed that streaming every request from the provider costs 20–43% more
CPU per request. Kept on purpose, because without it a hung provider holds
every normal request for up to 5 minutes. Details:
[docs/evidence/phase5-capacity.md](docs/evidence/phase5-capacity.md).

### Autoscaling (HPA: 70% of a 250m CPU request, 2–6 pods)

| Test | Requests | Failed | Result |
|---|---|---|---|
| 100 VUs for 180 s, before the keep-alive fix | 334,454 | 0 | 2 → 6 pods, but 4 new pods idle (2–3m CPU): clients stayed on old connections; p95 97.25 ms |
| same, after `max_connection_age` (9f840a7) | 688,351 | 0 | 2 → 4 → 6 pods, all busy (614–932m CPU); p95 61.22 ms |
| 200 req/s on 1 pod, final code | 35,354 | 0 | scale-out decision at t=52 s, 4 pods ready at t=69 s; 647 requests (1.8%) not started on time by k6, client p99 1.35 s while the single pod was overloaded |
| same test, 4 runs in total | – | 0 in each | decision at 30–60 s, all pods ready at 45–87 s |

Other Kubernetes tests: deleting both gateway pods under load, 11,400
requests, 0 failed; rolling restart, 11,380 requests, 0 failed
([docs/evidence/phase3-kind.md](docs/evidence/phase3-kind.md)).

### Chaos experiments (100 req/s, open model, 330 s per run)

| # | Fault | Failed requests | What it found | Fix |
|---|---|---|---|---|
| 1 | [primary provider returns 503 for 191 s](chaos/01-provider-outage.md) | 0 of 32,943 | all 10 breakers opened within 0.9 s; `ProviderCircuitOpen` fired at +72 s | none needed |
| 2 | [primary provider slow (first token after 8 s, limit 5 s)](chaos/02-provider-slow.md) | 0 | the first-token timeout covered only streams: every normal request waited 8–10 s, no breaker, no alert | b88d767: p50 back to 99 ms, breakers open in 6 s |
| 3 | [Redis hung or deleted](chaos/03-redis-down.md) | 0 | a hung Redis cost a timeout per request; budgets missed the spend made while Redis was down | f8130a1: p95 during the pause 239 → 105 ms; 1fc0b0d: missing spend $0.25–0.48 → $0.0005 |
| 4 | [gateway pods evicted / killed](chaos/04-gateway-pods.md) | 0 with the PDB, 247 without, 12 on a crash | the PDB works; without it no pod was ready for 2–3 s | none needed (keep the PDB) |
| 5 | [node drain](chaos/05-node-drain.md) | 3,080, and 3,057 with the fix (both dev mocks were on the drained node) | an idle backup provider's breaker stayed open for good, so its alert never cleared | 2794150: the breaker leaves "open" on a timer; the alert now clears 64 s after the drain |

Experiment 3, budgets before and after the ledger rebuild:

| | Redis paused 180 s, before | after | Redis pod deleted, before | after |
|---|---|---|---|---|
| failed requests | 0 | 0 | 0 | 0 |
| requests over 1 s | 36 | 0 | 1 | 0 |
| **spend missing from the budget** | **$0.250458** | **$0.000507** | **$0.476911 (55%)** | **$0.000585** |

Full write-ups with hypotheses and raw output: [chaos/README.md](chaos/README.md).

### Release pipeline (Argo CD + Argo Rollouts canary on kind, 100 req/s)

| Step | Result |
|---|---|
| git push → Argo CD sync | about 4 s (webhook) |
| good release, 10% → 50% → 100% with analysis | 55.9 s, 0 failed of 5,819 |
| bad release (alias pointed at a flaky upstream) | aborted 21.4 s after the push; users saw 29 errors in 3,920 requests (0.74%) |
| fix forward (`git revert`) | healthy 7.5 s after the push, 0 failed of 2,032 |
| drift (deleted NetworkPolicy, loosened PDB, scaled Rollout) | undone in 1.2 s, 2.2 s, 7.2 s |

CI on GitHub (every push): Go vet, golangci-lint, race tests, Trivy (fails on
CRITICAL), gitleaks, actionlint, helm lint, Checkov, Terraform checks, and a
kind install with a smoke test; all actions pinned by SHA.

## Security

- **No prompt or answer text** in logs, traces, metrics or the ledger. The
  response cache (off by default) keeps answers only in memory.
- Gateway keys are stored as SHA-256 hashes; provider keys come from
  environment variables or a Kubernetes Secret (Secrets Store CSI on AWS).
- Images: multi-stage, distroless, non-root, read-only (gateway 7.41 MB
  amd64), amd64 and arm64.
- Supply chain: Syft SBOM (SPDX, 37 packages, 0 vulnerabilities by Trivy),
  cosign signatures and SBOM attestation for images and the Helm chart.
  Tested locally with a local registry and key; the keyless GitHub OIDC run
  happens on the first tag.
- AWS (written, not applied): EKS Pod Identity for Bedrock and secrets, no
  long-lived keys; NetworkPolicy, PDB, WAF on the ALB.

## Known limits

- **Measured only on a laptop.** All numbers above come from kind on one
  machine with noise (the WSL clock steps back about 2 s every ~30 s, short
  DNS/network stalls). EKS numbers come when the AWS stack is applied.
- **No paid provider called yet.** The OpenAI, Anthropic and Bedrock adapters
  are unit tested with fakes; the end-to-end tests used the mock and Ollama.
- **No release yet:** no tag, no images on GHCR, no keyless signature yet.
- **Breaker cool-down is 30 s:** after a provider recovers, up to 8–23 s of
  extra 503s (chaos 5) or ~32 s of traffic left on the fallback (chaos 1).
- **A provider that is slow but under its `ttft_timeout`** is not alerted.
- **Fail open means limits are not enforced while Redis is down;** the spend
  is added back from the ledger afterwards (a gap of ~$0.0005 per outage
  remains, the ledger's flush delay). The 200 ms Redis pool timeout has not
  been exercised by a network stall yet.
- **CPU cost of streaming every request:** about 200 req/s per pod against
  the mock; real answers have more chunks, so this needs measuring on real
  providers.
- The response cache is per pod; the cost is an estimate.
- Not chaos tested: network faults between pods (latency, partitions).
- The chart's dev Redis and Postgres are single replicas, for local use only.

## Roadmap

- Apply the AWS stack, re-measure capacity, failover and canary on EKS, and
  replace the cost estimates with real costs.
- Smoke tests against OpenAI, Anthropic and Bedrock.
- Tag v0.1.0: first GHCR release with keyless signing.
- Shorter or adaptive breaker cool-down; an alert for slow providers.
- Optional: an ops assistant that summarizes alerts through the gateway.

## Prior art and credits

Similar projects: [LiteLLM](https://github.com/BerriAI/litellm),
[Portkey](https://github.com/Portkey-AI/gateway),
[Envoy AI Gateway](https://github.com/envoyproxy/ai-gateway). This one is a
small, measured reference built to show reliability and operations work.
Built on Go, the official OpenAI-compatible API shape, the Anthropic Go SDK,
the AWS SDK for Go, go-redis, pgx, Prometheus, OpenTelemetry, Grafana, Tempo,
Helm, Argo CD, Argo Rollouts, k6, Syft, cosign and Trivy. The burn-rate
alerts follow the Google SRE workbook.

## Contributing

Issues and pull requests are welcome. `make help` lists every target; `make
lint test` and `make helm-lint` should pass before a pull request (CI runs
the rest). Please do not add prompt or answer text to any log, metric or
trace.

## License

[Apache-2.0](LICENSE)
