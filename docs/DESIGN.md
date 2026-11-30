# Design decisions — LLM Gateway Platform

Each phase adds a short entry here: the decision, the options we had,
why we chose this one, and the trade-off. Plain, short English.

## Prior art — what this project does differently

Other projects solve the same problem. No code is copied from any of them.

| Project | What it is |
|---|---|
| AWS "Guidance for Multi-Provider Generative AI Gateway on AWS" | A reference deployment of LiteLLM on ECS/EKS with RDS, ElastiCache, Secrets Manager, CloudFront/WAF, deployed with Terraform. |
| LiteLLM | A Python proxy and SDK with a very large provider list, virtual keys and budgets. |
| Portkey | An AI gateway (open-source gateway plus a hosted platform) with routing, fallbacks and guardrails. |
| Kong AI Gateway | AI plugins on top of the Kong API gateway. |
| Cloudflare AI Gateway | A managed service at Cloudflare's edge (caching, rate limits, analytics). Not self-hosted. |

What this project does differently:

- **Reliability you can check.** SLOs, burn-rate alerts, chaos tests, a written
  postmortem and automatic canary rollback, with the raw evidence in `docs/evidence/`.
- **Privacy by default.** The gateway never stores prompt or response text.
  Only metadata is logged, and a test fails if prompt text reaches the log.
- **Small Go codebase.** One static binary with four direct dependencies
  (YAML, the Anthropic SDK, Redis and Postgres clients), meant to be read end to end.
- **A $0 path.** A mock provider and Ollama on a laptop, the same Helm chart
  on any Kubernetes cluster, and Terraform for AWS.

The trade-off: far fewer providers and features than LiteLLM or Portkey. This
project goes deep on operations, not wide on integrations.

## Part A — Setup
**Decision:** build inside WSL2 Ubuntu; install dev tools to user space (`~/.local`).
**Options:** native Windows build; `sudo apt` / system-wide installs.
**Why:** Kubernetes, kind, Helm and make work best on Linux; user-space installs
need no admin password, so setup stays reproducible without root.
**Trade-off:** tools live in the user profile, not system-wide; PATH is set in
`~/.bashrc` / `~/.profile`.

## Phase 1 — Gateway core

### Go and the standard library
**Decision:** Go with `net/http` (method-and-path routing is built in since Go 1.22).
Only two direct dependencies: a YAML parser and the official Anthropic SDK.
**Options:** Python (the LiteLLM route); a Go web framework such as gin or echo.
**Why:** one static binary, low memory, small container images later, and
goroutines fit many long streaming connections well.
**Trade-off:** fewer ready-made LLM libraries than Python, so adapters are
written here.

### One internal request shape, one adapter per protocol
**Decision:** every provider implements `Chat` and `ChatStream` on one internal
(OpenAI-shaped) request. OpenAI, Ollama (`/v1`) and the mock speak the same
protocol, so one OpenAI-compatible adapter serves all three. Anthropic uses the
official Go SDK.
**Options:** a hand-written HTTP client for Anthropic too; a generic LLM library.
**Why:** the SDK follows API changes. For example, API version `2026-10-21`
rejects `temperature` and `top_p`, and the SDK sends that version. The shared
OpenAI protocol needs only one small client.
**Trade-off:** the SDK brings indirect dependencies, and translation drops
features not supported yet (tools, images).

### Clients use aliases, never raw model names
**Decision:** a request names an alias (`fast`, `local`); config maps it to an
ordered list of `provider/model` targets.
**Options:** let clients send `provider/model` directly.
**Why:** operators change models without redeploying apps, and the ordered
list is where Phase 2 failover goes.
**Trade-off:** a new model needs a config change before clients can use it.

### Client keys stored as SHA-256 hashes
**Decision:** the config holds only `sha256(key)`. `gateway gen-key` prints a new
key once; `gateway hash-key` reads a key from stdin, not from an argument, so
it stays out of shell history and the process list.
**Options:** bcrypt or argon2; plaintext keys; a database.
**Why:** keys are 256-bit random values. Slow hashes protect weak human
passwords; here they would only add latency to every request.
**Trade-off:** rotating a key means a config change and a restart (until a key
store exists).

### Privacy by default
**Decision:** each request logs one usage record: key, team, alias, provider,
model, tokens, cost, latency, status. No prompt or answer text, and no upstream
error text (only a short `error_type`).
**Why:** prompts can hold personal or secret data. Not storing them removes the
risk.
**Trade-off:** a bad prompt is harder to debug from the gateway side.

### Cost is an estimate from a price table
**Decision:** cost = tokens × USD per 1M tokens from the config. Every alias
target must have a price (0 is allowed), so a paid model is never reported as
$0 by mistake. If a provider reports no usage, tokens are estimated at about
4 characters per token and the record is marked `estimated`.
**Trade-off:** the provider's bill is the source of truth. Anthropic cached
input is counted at the normal input price (a small overestimate), and tiered
prices are not modeled.

### Streaming
**Decision:** headers are sent only when the first chunk arrives. An upstream
failure before that returns a normal JSON error with the right status. After
that, the `200` is already sent, so the error goes inside the stream (like
OpenAI does) and the stream ends without `[DONE]`. Upstream usage is requested
with `stream_options.include_usage`.
**Why:** clients get correct status codes whenever it is still possible.
**Trade-off:** time to first byte includes the provider's time to first token.
(Phase 2 explains why a stream is never retried after it starts.)

### Anthropic translation
**Decision:** system and developer messages become the top-level `system`
field; `temperature` and `top_p` are dropped; `max_tokens` defaults to 16,000
(64,000 when streaming); `refusal` maps to `content_filter`; SDK retries are off.
**Why:** API version `2026-10-21` rejects sampling parameters. Current models
always think, and thinking tokens count toward `max_tokens`, so small defaults
would cut answers short. Retries belong to the gateway (Phase 2), not to each SDK.
**Not done:** Anthropic's server-side refusal fallback. The gateway owns
routing, and cost accounting must know which model answered.

### Status codes
**Decision:** an upstream 400/413/422 (the request's own fault) is passed
through. Upstream 401/403 (the gateway's own provider key is wrong) and 404
(the alias points at a missing model) become 502. Timeouts become 504. A client
that disconnects is logged as 499.
**Why:** the client should only see a 4xx when the client can fix it.

### Health checks and graceful shutdown
**Decision:** `/healthz` (liveness) answers while the process runs. `/readyz`
(readiness) turns to 503 on SIGTERM. Then the gateway waits `drain_delay`, and
`http.Server.Shutdown` lets open requests and streams finish for up to
`shutdown_timeout`. There is no `WriteTimeout`, because it would cut long streams.
**Why:** Kubernetes stops sending traffic to a pod that is not ready. The pod
then finishes what it has before it exits.
**Measured:** a 3-second stream started before SIGTERM finished with all 15
chunks and `[DONE]`; `/readyz` returned 503 during the drain; the process exited
2.6 s after SIGTERM (`docs/evidence/phase1-smoke.md`, section 11).

## Phase 2 — Reliability and cost control

Evidence for every number below: `docs/evidence/phase2-smoke.md`.

### Retries and failover
**Decision:** the router tries the alias's targets in order. Each error is put
in one of three groups:
- **Temporary** (408, 429, 5xx, timeout, connection error): retry the same
  target, then fail over to the next one. Default: 2 tries per target.
- **Broken target** (401, 403, 404): the gateway's key or model name is wrong
  for this provider. A retry would fail the same way, so fail over at once.
- **Client error** (400, 413, 422 and other 4xx): the request itself is wrong.
  Every provider would reject it, so the client gets the error at once.

The wait between tries is random between 0 and 100 ms × 2^(n-1), capped at 2 s
("full jitter"). Without the random part, all requests that failed together
would retry together and hit a recovering provider at the same moment.
**Options:** retry only, with no failover; fail over only, with no retry; a
retry library.
**Why:** a short blip is often gone on the next try; a real outage needs another
provider. The rules are 60 lines of code.
**Trade-off:** a failed try adds latency. Measured (`latency_ms`): the first
failover requests took 263–325 ms; once the breaker was open, 254–267 ms, the
same as a healthy request (269 ms).

### Never retry a stream after its first chunk
**Decision:** a streaming request may be retried or failed over only before the
first chunk reaches the client. After that, an error ends the stream (an error
event and no `[DONE]`).
**Why:** the client has already shown part of an answer. A retry produces a new,
different answer from the start. The gateway cannot join the two, and sending
both would give the user broken text. The client knows what it has shown, so
only the client can decide to retry.
**Trade-off:** a provider that fails in the middle of a stream is not hidden from
the client.

### Circuit breaker per provider
**Decision:** each provider has a breaker. It opens after 5 failures in a row
(temporary errors only). While open, requests skip the provider and fail over
at once. After a 30 s cool-down it lets **one** probe request through
(half-open): success closes it, failure opens it again for a new cool-down.
When every target's breaker is open, the client gets 503 `providers_unavailable`
at once. Since Phase 5 the move to half-open happens on a timer when the
cool-down ends, not only when a request asks, so an idle backup does not stay
"open" with its alert firing (see "Chaos 5" in Phase 5).
**Options:** failure rate over a time window; no breaker (retries only).
**Why:** without a breaker, every request first waits for the dead provider to
fail (or time out) before it fails over. "N failures in a row" is easy to
explain and to test. One probe means a sick provider gets one request, not a
flood, while it recovers.
**What counts:** 5xx, 429, timeouts and connection errors are failures. A 400 is
the client's fault and counts as a success: the provider answered. A client that
disconnects counts as neither.
**Trade-off:** a provider that fails every other request never trips a
"N in a row" breaker; a rate-based breaker would catch that.
**Measured:** with mock-a down, the breaker opened during the 3rd request. From
then on, each request needed 1 attempt instead of 3. After the outage ended, the
probe closed it again. With both mocks down: 502 three times, then 503 in 2 ms.

### Three timeouts per provider
**Decision:** connect (5 s, TCP + TLS), time to first token (30 s) and total
(5 min). The first-token timer is in the router, not in each adapter, so it
works the same for every provider. When it fires, the try counts as a timeout
(a breaker failure) and the next target takes over at once; if nothing works
the client gets 504. Since Phase 5 this covers normal requests too: the router
streams from the provider and joins the chunks (see "Chaos 2" in Phase 5).
**Why:** a provider that accepts the connection and then sends nothing is the
worst case. Without a first-token limit, the client waits the full 5 minutes.
**Trade-off:** models that think before they answer send their first text token
late. Set `ttft_timeout` above their thinking time, or real answers get cut off.
**Measured (Phase 2):** with mock-a's first token at 3 s and `ttft_timeout: 1s`,
the stream was served by mock-b after 2.14 s (two 1 s tries, then mock-b; since
Phase 5 a timed-out target is not tried a second time).

### Rate limits live in Redis
**Decision:** per-key requests/minute and tokens/minute counters are kept in
Redis, shared by all replicas.
**Why not in memory:** with N replicas behind a load balancer, each replica
would count only its own share of the traffic. A key with a limit of 60/min
could then send 60 × N per minute. Redis gives every replica the same count.
**How:** fixed windows (one counter per key per UTC minute). The request counter
is `INCR` then compare, inside `MULTI/EXEC` with `EXPIRE … NX`, so two replicas
can never both let through the "last" request. Tokens are only known after the
answer, so they are added afterwards, and the check uses what is already used.
**Trade-off:** a fixed window lets a client send its full limit at the end of one
minute and again at the start of the next (up to 2× in a short burst). A sliding
window or token bucket is smoother but needs more Redis work per request. One
request can overshoot the token limit; the next one is refused.
**Measured:** a key with 5 requests/minute got 5 × 200, then 429 with
`Retry-After: 33` (seconds to the next minute).

### Budgets
**Decision:** daily and monthly USD per key, also Redis counters (UTC day, UTC
month). Money is counted in whole nano-dollars (1e-9 USD), because Redis counts
integers and integers do not drift like floats. When a budget is used up, the
client gets 429 `budget_exceeded` with a clear message and `Retry-After` until
the reset.
**Trade-off:** like tokens, cost is known only after the answer, so the last
request can go over the budget; the next one is refused. Redis is the counter,
the Postgres ledger is the record: if Redis loses its data, budgets restart from
zero. Since Phase 5 the gateway rebuilds them from the ledger after a Redis
outage and at startup (see "Fail open loses spend" in Phase 5).
**Measured:** a key with $0.0001/day: 3 requests at $0.000046 each, then 429
`budget_exceeded`.

### When Redis is down: fail open by default
**Decision:** `limits.on_store_error` is `fail_open` (default) or `fail_closed`.
Fail open lets requests through without limits; fail closed refuses them with
503 `limit_store_unavailable`. Redis calls have 200 ms timeouts and no retries, so
a dead Redis is noticed in milliseconds. The outage is logged once when it
starts and once when it ends, not once per request. Since Phase 5, after a
failed call each pod applies the rule for 1 s without calling Redis, so a hung
Redis costs one timeout per pod per second, not one per request (see "Chaos 3"
in Phase 5).
**Why fail open:** the gateway exists to keep AI features running. A Redis outage
should not turn into an outage of every app behind the gateway. The risk is
bounded: spend can go over budget only for as long as Redis is down, and Phase 5
adds an alert (`LimitStoreDown`). Phase 5 also showed that this spend was lost
from the budgets for good, not counted late (chaos 3); since then the counters
are rebuilt from the ledger when Redis is back.
**When to choose fail closed:** when a hard spend cap matters more than uptime,
for example a free tier open to the public.
**Measured:** with Redis stopped, fail open gave 200 in 239–241 ms (250 ms with
Redis up), so no added latency; the 200 ms Redis timeout is the upper bound.
Fail closed gave 503 in 4 ms. Both recovered on their own when Redis came back.

### Response cache (simple, off by default)
**Decision:** exact-match cache in each replica's memory (LRU with a TTL). It is
**off by default**, because it keeps answer text, and this project stores no
prompt or answer text by default. Safety rules: only non-streaming requests with
`temperature: 0`; the key is a SHA-256 of the client key ID, alias and request,
so one key never gets another key's answer and prompts are not stored.
**Why temperature 0 only:** with a higher temperature the client wants a new
answer each time. Serving a stored one would silently change what they asked for.
**Options:** a shared cache in Redis (more hits across replicas, but answer text
would sit in Redis).
**Trade-off:** each replica has its own cache, so more replicas mean fewer hits.
Unlike rate limits, that is fine: a miss only costs money, it is never wrong.
**Measured:** a repeated temperature-0 request: 238 ms (miss), then 2 ms (hit),
with `saved_usd` = $0.000046 in the record.

### Usage ledger in Postgres, written in the background
**Decision:** every usage record also goes to the `usage_records` table
(metadata only). A request never waits for the database: it puts the record in
a buffered channel (10,000 records) and one worker writes batches with `COPY`
(every 500 rows or every second). When the buffer is full, records are dropped
and counted, never blocked on. Shutdown writes what is left.
**Options:** insert inside the request (simple, but a slow database slows every
request); a message queue such as Kafka (durable, but one more system to run).
**Why:** serving requests matters more than the ledger, and the JSON log still has
every record. The table is created on the first write under a Postgres advisory
lock, so replicas that start together do not race, and the gateway starts even
while Postgres is down.
**Trade-off:** records in the buffer are lost if the process is killed hard
(`SIGKILL`). A graceful stop writes them.
**Measured:** 3,839 records in the log and 3,839 rows in the table, 0 dropped,
0 failed. The prompt text was found 0 times in the log and in a dump of the table.

### Failover under load
**Measured** (k6, 20 virtual users, 20 s, mock-a outage from second 5 to second
15): 3,796 requests, **0 failed**, p95 109 ms, max 200 ms. mock-a served 1,861
and mock-b 1,935. Laptop: AMD Ryzen AI 9 HX PRO 375, WSL2.

## Phase 3 — Containers + Kubernetes

Evidence: `docs/evidence/phase3-compose.md` (laptop stack) and
`docs/evidence/phase3-kind.md` (kind cluster).

### Small distroless images
**Decision:** a two-stage Dockerfile. Stage 1 compiles static Go binaries
(`CGO_ENABLED=0`); stage 2 copies them into `distroless/static-debian13:nonroot`.
The final image has no shell, no package manager and runs as user 65532. The
build stage runs on the build machine's own CPU and cross-compiles, so an arm64
image builds fast on an amd64 laptop (no emulation).
**Options:** Alpine (has a shell, so easy to debug), `scratch` (smaller, but no
CA certificates, time zones or non-root user unless added by hand), a full
Debian or Ubuntu image.
**Why:** fewer files means fewer CVEs for Trivy to report (Phase 7) and nothing
for an attacker to use if they get in: no shell to open.
**Trade-off:** `kubectl exec ... sh` does not work. Debug with
`kubectl debug --image=busybox --target=gateway` (an ephemeral container that
shares the pod's process view) instead.
**Measured:** gateway 7.41 MB compressed (amd64), 6.87 MB (arm64); mock 3.79 MB.
Both architectures built in 86 s.

### A laptop stack with Docker Compose
**Decision:** `make compose-up` starts the gateway, Redis, Postgres, Ollama and
two mocks. Every port is bound to 127.0.0.1, and every app container has a
read-only root, no Linux capabilities and `no-new-privileges`.
**Why:** a new developer gets the full system with one command and no cloud
account. Ollama gives a real local model at no cost.
**Measured:** ready in 22.8 s; a mock request and an Ollama request (4.2 s cold,
0.12 s warm) both worked, and failover worked inside the stack.

### One Helm chart; test services behind a flag
**Decision:** one chart deploys the gateway anywhere. Redis, Postgres and the two
mocks are in the same chart under `dev.*`, off by default; the kind values turn
them on. In production, Redis and Postgres come from outside (managed services
in Phase 6) through an existing Secret.
**Options:** Bitnami sub-charts for Redis and Postgres; a separate "dev" chart.
**Why:** the test services are about 60 lines each, run as non-root with a
read-only root, and keep no data (Postgres uses an `emptyDir`). A sub-chart
would add hundreds of settings we do not need.
**Trade-off:** the dev Postgres loses its data when its pod moves. That is fine
for tests and the reason it is never enabled outside a local cluster.

### Probes: liveness never checks Redis or Postgres
**Decision:** three probes.
- **Startup** (`/healthz`, every 1 s, up to 30 s): the other probes wait for it.
- **Liveness** (`/healthz`): is the process alive? It never checks Redis,
  Postgres or providers.
- **Readiness** (`/readyz`, every 2 s): should this pod get traffic? It turns
  false when shutdown starts.
**Why:** if liveness checked Redis, a Redis outage would make Kubernetes restart
**every** gateway pod at once and turn a small problem (limits fail open) into a
full outage. A restart only helps a stuck process, so that is all liveness asks.

### Graceful shutdown on Kubernetes
**Decision:** on SIGTERM the gateway turns `/readyz` to 503, keeps serving for
`drain_delay` (5 s), then stops taking new connections and lets open requests
and streams finish (up to 30 s). Last, it writes what is left in the ledger
buffer. `terminationGracePeriodSeconds` is 45 s, more than 5 + 30.
**Why the 5 s wait:** when a pod is deleted, Kubernetes sends SIGTERM and removes
the pod from the Service at the same time. kube-proxy on every node needs a
moment to update its rules. A pod that stopped at once would refuse requests that
were already routed to it.
**Options:** a `preStop` sleep hook (the image has no `sleep` binary; Kubernetes
1.30+ has a built-in sleep action that would also work).
**Trade-off:** each pod takes at least 5 s to stop, so rollouts are slower.
**Measured:** both original pods deleted one after the other under steady load
(20 virtual users, 60 s): 11,400 requests, **0 failed**, p95 107.80 ms. Each
replacement was ready in about 3 s. Both stopping pods wrote their ledger buffer
(0 dropped), and the table gained exactly 11,400 rows.

### Rollouts never drop below the wanted number of pods
**Decision:** `maxUnavailable: 0, maxSurge: 1`: a new pod must be ready before an
old one is stopped. A PodDisruptionBudget (`maxUnavailable: 1`) stops a node
drain from taking down both pods at once.
**Trade-off:** a rollout needs room for one extra pod.
**Measured:** `kubectl rollout restart` under the same load: 11,380 requests,
**0 failed**; ready endpoints never fell below 2.

### Spread pods across nodes: a rule, not a wish
**Decision:** a topology spread on `kubernetes.io/hostname` with `maxSkew: 1`,
`whenUnsatisfiable: DoNotSchedule`, `matchLabelKeys: [pod-template-hash]` and
`nodeTaintsPolicy: Honor`.
**What went wrong first:** with `ScheduleAnyway`, a rollout put **both** gateway
pods on one worker. `ScheduleAnyway` only adds to a node's score, and the
scheduler liked the less busy node better for both pods. One node failure would
then have taken every replica, which the PodDisruptionBudget cannot prevent
(it only limits voluntary evictions).
**Why the other two settings:** the spread counts pods that match the label
selector, and old and new pods of a rollout share those labels. Without
`pod-template-hash`, the new pods are placed to balance the *old* ones and can
still end up together. Without `nodeTaintsPolicy: Honor`, the tainted control
plane counts as an empty node, and `DoNotSchedule` would refuse a second pod on
a worker.
**Trade-off:** if only one node can take pods, `DoNotSchedule` still works (one
domain has no skew); but with many replicas and too few nodes, pods can stay
`Pending` instead of crowding one node.
**Measured:** one pod per worker after a deploy and after each of 3 rolling
restarts.

### Keep-alive connections and kube-proxy: ask clients to reconnect
**Decision:** `server.max_connection_age` (default 30 s, ±10% per connection).
After that age, the next response carries `Connection: close`; Go's server closes
the connection after that response and the client opens a new one. During the
shutdown drain, every response carries it.
**What went wrong first:** in the first HPA test the HPA did its job (2 → 4 → 6
pods), but the new pods got almost no traffic. At the end of the load the 2
original pods used 998m and 995m CPU (their 1-core limit) and the 4 new pods
2–3m. kube-proxy picks a pod once per TCP connection; k6's 100 keep-alive
connections were opened at the start and never moved. Real clients with
connection pools (OpenAI SDKs, other services) behave the same way.
**Options:** a layer-7 proxy that balances each request (an Ingress controller or
a service mesh such as Linkerd); clients that open a new connection per request
(slow, and we do not control clients); `max_connection_age` in the server.
**Why:** it is about 30 lines, works with any client and any load balancer, and is
the same idea as gRPC's `MaxConnectionAge` and Envoy's `max_connection_duration`.
The jitter stops a pool that connected all at once from reconnecting all at once.
**Trade-off:** one extra TCP handshake (and TLS handshake, if TLS ends at the pod)
per connection every 30 s, which is nothing next to an LLM call. Load moves to new
pods only as connections age, so it takes up to ~33 s to rebalance.

**Measured:** the same HPA test (100 virtual users, 180 s) before and after:
1,853 → 3,814 requests/s, p95 97.25 → 61.22 ms, and at the end of the load all 6
pods were busy (614–932m CPU) instead of 2.

### HPA on CPU: scale up fast, scale down slowly
**Decision:** `autoscaling/v2` on CPU, target 70% of the 250m request, 2 to 6
pods. Scale up: no waiting window, up to +100% every 15 s. Scale down: a 120 s
window, then at most 1 pod every 30 s.
**Options:** scale on requests per second or on requests in flight (needs the
Phase 4 metrics plus KEDA or the Prometheus Adapter); a fixed replica count.
**Why CPU first:** it needs only metrics-server, and the gateway's CPU does follow
its request rate (3,814 requests/s used about 5 cores). Slow scale-down stops the
pod count from going up and down with short dips.
**Trade-off:** an LLM gateway mostly *waits* for providers. With real models
(seconds per answer) many requests can be in flight while CPU stays low, so CPU
under-reports load. Requests in flight is the better signal; switch to it once
Phase 4 exports it.
**Measured:** 2 → 4 pods at the first CPU reading under load (t=32 s), 4 → 6 at
t=45 s; 688,351 requests, **0 failed**, p95 61.22 ms. Back to 2 pods 255 s after
the load ended (CPU readings lag 30–45 s behind the load, then the 120 s window,
then 1 pod per 30 s).

### Pod security
**Decision:** every pod runs as non-root with a read-only root filesystem, all
Linux capabilities dropped, no privilege escalation and the `RuntimeDefault`
seccomp profile. The service account token is not mounted (the gateway never
calls the Kubernetes API).
**Why:** these settings pass the Kubernetes "restricted" Pod Security Standard,
and a stolen token cannot be used if it is not there.
**Measured:** on kind, the gateway and mocks run as uid 65532, Redis as 999 and
Postgres as 70, all with a read-only root.

### kind for local Kubernetes
**Decision:** a 3-node kind cluster (1 control plane, 2 workers) created by
`make kind-up`, with metrics-server for the HPA. `make deploy` builds the images,
loads them into the nodes and installs the chart, with a new image tag each time,
so only the gateway pods roll and the test Postgres keeps its data.
**Options:** minikube (one node by default), k3d (k3s, not upstream Kubernetes),
Docker Desktop's built-in Kubernetes (one node).
**Why:** kind runs upstream Kubernetes with several nodes in Docker, and it also
runs in GitHub Actions (Phase 7). Two workers make pod spread and drains real.
The node image is pinned by digest, so every run gets the same Kubernetes build.
**Trade-off:** traffic from the laptop reaches the NodePort through Docker's port
forwarder, so latency numbers include that hop and are not cloud numbers.

## Phase 4 — Observability

Evidence: `docs/evidence/phase4-observability.md`.

### Metrics on their own port, behind their own Service
**Decision:** Prometheus metrics (`llm_gateway_*`) on `server.metrics_addr`
(default `:9464`), a second listener, scraped through a ClusterIP-only
`<release>-metrics` Service. The NetworkPolicy opens that port to pods in the
cluster only.
**Options:** `/metrics` on the API port (the usual default).
**Why:** the API port sits behind a public load balancer or a NodePort. Metrics
name keys, models and spend; they must not be reachable from outside. A separate
Service also fixed duplicate scrapes: the API and canary Services share the pod
labels, so a ServiceMonitor selecting on them scraped each pod twice.
**Measured:** `/metrics` on the API port returns 404; Prometheus scrapes 10 of
10 pods.

### What is measured, and bounded labels
**Decision:** requests (alias, provider, status, stream), latency, time to first
token, **gateway overhead** (request duration minus time inside provider calls),
tokens and **estimated cost by key and model**, cache lookups and savings,
limit refusals, failovers, breaker state, budget spend vs. limit, limit-store
health, ledger results, in-flight requests, and **every provider call by result**
(`upstream_requests_total`).
**Why the last one:** `requests_total` only names the provider that finally
served. When failover works, the client sees 200 and the broken provider would be
invisible. Measured during a 15 s outage: 0 failed client requests, while
`upstream_requests_total` showed about 56 failed mock-a calls and 1,637
failovers.
**Cardinality:** the alias label takes only configured aliases ("other" for
anything else), so a client sending random model names cannot create new time
series. key_id comes from the configured keys.
**Measured:** gateway overhead p95 4.2 ms, p99 9.5 ms at 50 requests/s.

### Traces: OpenTelemetry with GenAI names, never text
**Decision:** a server span per request (`chat {alias}`, continuing the caller's
`traceparent`) and a client span per provider attempt (`chat {model}`), with
OpenTelemetry GenAI attribute names (`gen_ai.operation.name`,
`gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.usage.input_tokens` ...)
plus events for retries, breaker skips and the first streamed chunk. The gateway
sends OTLP to an OpenTelemetry Collector, which sends to Tempo.
**Privacy:** no prompt or answer text on spans, and not even upstream error
messages (they can echo the prompt): only status codes and an error class. A
unit test and the kind run both search the trace for the prompt text: not found.
**Why a collector in between:** apps keep one OTLP endpoint; the backend can
change (Tempo, Jaeger, a vendor) and sampling or redaction can be added without a
gateway release.
**Logs:** the usage log line is written with the request context, so it carries
`trace_id` and `span_id`; one ID leads from a log line to its trace.

### Dashboards as code
**Decision:** three dashboards (service health, cost, providers) generated by
`observability/dashboards/generate.py` and shipped as ConfigMaps by the chart.
Grafana's sidecar loads them.
**Why generated:** panel JSON is long and noisy; the generator keeps each panel
to one readable line, and the evidence script runs every panel query to prove it
returns data (34 of 34).
**Detail found on the way:** a sum over no series is empty in PromQL, so "5xx
share" showed "No data" during a clean run; ratios now use `or vector(0)`.

### The local monitoring stack
**Decision:** kube-prometheus-stack (Prometheus Operator, Prometheus,
Alertmanager, Grafana), Tempo in single-binary mode, and the OpenTelemetry
Collector, all pinned, installed by `make observability-up` (and by
`make gitops-up`, because the GitOps release turns on the ServiceMonitor).
**Trade-off:** no persistent storage and 2 days of metrics: right for a laptop,
not for production. Grafana marks the single-binary Tempo chart as deprecated;
production would use `tempo-distributed` or a managed backend. The plain
`make deploy` (and the CI kind job) keep monitoring off, because they have no
Prometheus Operator CRDs.

### Found by the metrics: Argo CD kept overwriting the dev Postgres password
The ledger counter showed `failed=3838, written=0` on kind, and Postgres logged
`password authentication failed` from the moment of a sync. The dev Secret used
`stringData`; the Application's `ignoreDifferences` on `/data` hid the change in
the diff, but every sync still applied a new random password to a database
initialized with the old one. Rendered as `data`, the ignore covers the apply.
After the fix the password's fingerprint stayed the same across two syncs and
every ledger write succeeded. Without the metric this would have looked healthy:
requests never wait for the ledger.

## Phase 5 — SRE

Evidence: `docs/SLOs.md`, `docs/evidence/phase5-slo-rules.md`,
`docs/evidence/phase5-capacity.md`, `chaos/`, `docs/postmortems/`.

### SLOs on what the gateway controls
**Decision:** two SLOs over 30 days. Availability: 99.9% of requests without a
5xx (4xx, including 429 rate limits and budget blocks, are not counted).
Latency: 95% of successful requests spend at most 50 ms in the gateway itself
(request time minus time inside provider calls).
**Options:** an objective on total latency or time to first token; counting
429 as errors.
**Why:** total latency belongs to the model and the answer length; the
gateway can only promise not to add much. A 429 is a decision about a client;
counting it would let one client use up everyone's error budget.
**Trade-off:** a slow provider burns no budget at all. Chaos 2 showed it
(overhead p95 2.5 ms while users waited 8–10 s). That case is the job of the
first-token timeout and `ProviderCircuitOpen`; a provider slow but under its
timeout is not alerted yet.

### Burn-rate alerts, unit-tested, and the tests checked by mutation
**Decision:** the SRE workbook's four burn-rate pairs for both SLOs (14.4x over
1 h and 5 min, 6x over 6 h and 30 min: page; 3x over 1 day and 2 h, 1x over
3 days and 6 h: ticket), built on recording rules. Four dependency alerts
(`ProviderCircuitOpen`, `BudgetNearlyExhausted`, `LimitStoreDown`,
`LedgerWritesFailing`), each with a runbook.
**Options:** "error rate above X% for 5 minutes"; one window per alert.
**Why:** a plain threshold pages on short blips and never pages on a slow leak
that still eats the budget. The long window proves the burn is real, the short
one lets the alert stop soon after a fix.
**How it is checked:** 13 promtool unit tests in CI. A mutation check weakens
6 thresholds one at a time; each change makes a test fail, so the tests can
actually catch a broken rule.
**Trade-off:** many recording rules (7 windows). On kind Prometheus keeps 2
days, so the 3-day window really covers at most 2.

### Capacity: one pod, inside the cluster, open model
**Decision:** k6 runs as a Job inside the cluster against one gateway pod
(1-CPU limit) in its own namespace, with a constant arrival rate, in 60 s steps
from 100 to 600 req/s. A step passes with under 0.1% errors, overhead p95 at
most 50 ms, and at least 99% of the planned requests sent. Overhead and CPU
come from the pod's own metrics, read before and after each step.
**Options:** k6 on the laptop through the NodePort (as the chaos tests do);
a fixed number of virtual users (closed model).
**Why:** from the laptop, every request also goes through Docker's port
forwarder, which adds its own delay. A closed model hides overload: when the
server slows down, a fixed number of users simply sends fewer requests. An
open model keeps sending, so a full pod shows up as queueing.
**Measured:** on the final code, about **200 req/s per pod** (overhead p95
9.5 ms, p99 40 ms, 0 failed, 0.86 cores); at 250 and 300 req/s the pod is
CPU-throttled and overhead p95 goes to 54–413 ms. Planning number: 150 req/s
per pod. Before the chaos 2 fix the same pod reached about 400 req/s; an A/B
on the same laptop state (old, new, old, new) put the difference on the fix:
**20–43% more CPU per request**, because the gateway now parses one stream
chunk per word instead of one JSON answer (`docs/evidence/phase5-capacity.md`).
**Trade-off:** the mock answers in ~100 ms. Real answers keep requests open for
seconds, so with real providers memory and connections per pod matter more
than CPU; this test does not cover that.

### HPA: start adding pods long before a pod is full
**Decision:** keep the target at 70% of a 250m CPU request. On the final code
that is about 35 req/s per pod (175m at ~5 ms of CPU per request), while one
pod can serve about 200.
**Why:** scale-out took 30–60 s to decide and 45–87 s until all new pods were
ready (four runs). Meanwhile the existing pods take the extra traffic;
starting at under 20% of capacity lets them absorb a ~5x jump.
**Trade-off:** more pods than strictly needed. Revisit with EKS numbers
(Phase 6b).

### Chaos experiments: written hypothesis, scripted faults, mocks only
**Decision:** five scripts in `chaos/`. Each writes its hypothesis first, sends
steady open-model load (100 req/s) through the NodePort, injects one fault at a
known time, and ends with the same report: failures and latency before, during
and after, a 5-second timeline, when each alert was pending, firing and gone,
and the matching log lines. Each write-up keeps the raw output.
**Options:** Chaos Mesh or Litmus.
**Why scripts:** the faults here are simple (the mock's admin API, Redis
`CLIENT PAUSE`, pod deletion, eviction, a node drain). Scripts need nothing
installed in the cluster and are easy to read. Network faults (added latency,
partitions) would need Chaos Mesh; that is the next step.
**Trade-off:** the laptop adds noise that every report has to be read with:
in the first runs a periodic ~2.3 s client-side delay about every 32 s; after
a restart of Docker Desktop, a WSL clock that steps back ~2 s every ~30 s, and
short DNS and network stalls inside kind (Redis and mock timeouts on all pods
at once, every few minutes).

### Chaos 2: the first-token timeout did not cover normal requests
Found when mock-a's first token took 8 s against a 5 s `ttft_timeout`: every
normal request waited the full 8 s (p50 8.06 s), no breaker opened and no
alert fired. The timer only ran for streams. Since b88d767 the router streams
from the provider for normal requests too and joins the chunks, so one timer
covers every request, and a timed-out target is not tried a second time. With
the fix: p50 99 ms during the same fault, all 10 breakers open within 6 s,
`ProviderCircuitOpen` firing at fault+94 s, 0 failed requests in both runs
(`chaos/02-provider-slow.md`). **The price** is CPU: 20–43% more per request,
which halved one pod's capacity on the laptop (about 400 → 200 req/s). Kept on
purpose: without it a hung provider holds every normal request for up to 5
minutes, and more pods are cheaper than that.

### Chaos 3: a hung Redis cost a timeout per request
**Decision:** after a failed limit-store call, each pod applies its fail-open
or fail-closed rule for 1 s (`StoreBackoff`) without calling Redis; the first
call after that probes it.
**Why:** with Redis paused (it keeps connections but answers nothing), every
request waited for the read timeout and then a dial timeout: p95 2.67 s in the
first seconds of the fault, and again later, with 0 failed requests. It got
better only because the Redis client stops dialing after 20 failed dials in a
row, a library detail.
**Options:** a full circuit breaker for the store; a shorter timeout.
**Trade-off:** for up to 1 s after Redis is back, limits are still skipped
(fail open) or requests still refused (fail closed). That is small next to the
1-minute rate windows.
**Measured** (`gitops-5`, same 180 s pause): 0 failed requests; p95 during the
pause 105 ms and max 563 ms (239 ms and 2.76 s before the fix); each pod logged
"down" once and "back" once. Still seen: in a short network stall, requests
already waiting for a Redis connection wait up to go-redis's default pool
timeout (1.2 s); since 1fc0b0d `PoolTimeout` is 200 ms like the other Redis
timeouts.

### Fail open loses spend from the budgets
In the same experiment the demo key spent $0.429 (ledger), but its Redis day
counter grew only $0.210: the $0.228 spent while Redis was paused was never
added (the same again after the fix: $0.250 of $0.429 missing). Fail open does
not count late; it does not count at all. When the Redis pod was deleted, the
new, empty Redis restarted the day's counters from zero: at the end of that
run the counter said $0.38 for a key that had spent $0.86 that day.
**Decision (1fc0b0d):** rebuild the counters from the ledger. When the store
comes back, each pod waits one ledger flush + 2 s and raises every key's day
and month counters to the ledger's spend, in one atomic Lua script per
counter; each pod also does it once at startup.
**Options:** keep the increments in memory while Redis is down and add them
when it is back (lost when a pod restarts, and it cannot repair a Redis that
lost its data).
**Why raise, never set:** the ledger is written in the background, so a
counter can be ahead of it; setting would undo spend counted after Redis came
back.
**Trade-off:** budgets are still not enforced during the outage, only made
right afterwards; and each rebuild sums a month of ledger rows.
**Measured** (`gitops-7`): spend missing from the budget after a 180 s Redis
pause $0.0005 (0.02%), was $0.250; after a Redis pod deletion $0.0006, was
$0.477 (55%).

### Chaos 4: the PDB is worth its time
Evicting all 10 gateway pods at once: with the PDB (`maxUnavailable: 1`) the
evictions went one by one, at least 9 pods stayed ready and **0 requests
failed**, but it took 94 s. Without the PDB all pods turned unready together,
no pod was ready for 2–3 s and **247 requests were refused**. A crash of 5
pods (force delete, where no PDB applies) cost 12 requests in under a second.
No code change; the lesson for operations is to never delete the PDB to speed
up a drain (`chaos/04-gateway-pods.md`).

### Chaos 5: a breaker must leave "open" on its own
**Decision:** when a breaker opens it starts a timer; when the cool-down ends
it moves to half-open by itself, and the next request is the probe.
**Why:** a node drain took both dev mocks away; every pod opened both
breakers. On a pod whose mock-a probe succeeded first, nothing called mock-b
again, so its breaker stayed "open" and `ProviderCircuitOpen{mock-b}` was
still firing about 25 minutes later, for a healthy provider. The state only
changed when a request asked.
**Options:** report the state at scrape time instead (the metric would be
right, but the breaker itself would still say "open"); an active health check
per provider.
**Measured** (`gitops-6`): all 10 opened breakers moved to half-open on their
timers, 7 closed on their first probe, the alert was gone 64 s after the drain
began.
**Still open:** the 30 s cool-down. In the re-run the mocks were back after
7 s, but requests got 503 for 23 s more; a short first cool-down that grows on
repeated failures would cut that (`chaos/05-node-drain.md`).

### The postmortem: the ledger incident
**Decision:** the postmortem in `docs/postmortems/` is the Phase 4 ledger
incident (3,839 usage records lost after an Argo CD sync), not a chaos result.
**Why:** it really happened without being planned, it lost data for good, and
nothing alerted. It also changed the system: the chart fix, the
`LedgerWritesFailing` alert and its runbook. The chaos findings were caught in
planned tests and fixed the same day; they are in `chaos/`.

## Phase 6 — Terraform / AWS

Phase 6a only: written and checked offline, nothing applied. Evidence:
`docs/evidence/phase6a-terraform.md`. Cost estimate: `docs/COST.md`.

### Six small modules and one example
**Decision:** `network`, `secrets`, `eks`, `redis`, `database` and `edge` in
`deploy/terraform/modules`, wired together by `examples/aws-complete`. Each
module takes IDs in and gives IDs out; none creates providers.
**Options:** one big root module; the community modules (terraform-aws-modules
for VPC and EKS).
**Why:** small modules can be reused alone (the network without EKS, the edge
in front of another service) and each has its own tests. The community modules
are excellent, but they hide hundreds of inputs; here every security setting is
visible in a few lines, which is the point of a portfolio project.
**Trade-off:** more wiring in the example, and features the community modules
already have (for example Karpenter) are not here.

### Pods get AWS permissions from EKS Pod Identity
**Decision:** the gateway, the AWS Load Balancer Controller and ExternalDNS each
get an IAM role through EKS Pod Identity. The gateway's role can read only its
own secrets (and decrypt them only through Secrets Manager) and call only the
listed Bedrock models. Nodes require IMDSv2 with a hop limit of 1, so a pod
cannot borrow the node's role.
**Options:** IRSA (OIDC provider + annotated service accounts); node roles.
**Why:** Pod Identity needs no OIDC provider per cluster and no trust-policy
edits per namespace, and the association is a plain AWS resource. Node roles
would give every pod on the node the same permissions.

### Secrets: values never pass through Terraform
**Decision:** Terraform creates empty Secrets Manager entries for provider keys;
you set the values with the AWS CLI. RDS creates and keeps its own master
password (`manage_master_user_password`). Pods read secrets through the Secrets
Store CSI Driver with their Pod Identity, synced into a Kubernetes Secret used
as env vars. One customer-managed KMS key (rotation on) encrypts secrets, EKS
secrets, RDS, ElastiCache, node disks and log groups.
**Why:** whatever Terraform knows ends up in its state file. Keeping key values
out of Terraform keeps them out of the state.
**Trade-off:** the ElastiCache AUTH token is generated by Terraform, so it is in
the state (the state bucket is private and KMS-encrypted). ElastiCache IAM
authentication would remove it but needs SigV4 tokens in the gateway.
**Found on the way:** RDS-generated passwords can contain `#`, `?` or `%`, which
break a `postgres://` URL. The gateway's new `ledger.password_env` sets the
password on the parsed connection config instead of pasting it into the URL.

### Network: one NAT gateway, six VPC endpoints
**Decision:** 2 AZs, private subnets for everything but the load balancer and
the NAT gateway, **one** NAT gateway, a free S3 gateway endpoint and interface
endpoints for ECR (api, dkr), STS, Secrets Manager, CloudWatch Logs and Bedrock
runtime. Flow logs on, the default security group allows nothing.
**Trade-off (see `docs/COST.md`):** one NAT gateway saves 0.045 USD/hour but is
a single-AZ dependency for OpenAI and Anthropic calls; production uses one per
AZ. The interface endpoints cost about 0.12 USD/hour (a third of the stack) and
pay for themselves only above about 3.4 GB/hour of AWS traffic. They are kept
for security (Bedrock prompts and secret reads stay on the AWS network) and are
a variable, so a test session can keep only the ones it needs.

### Edge: two rate limits with two jobs
**Decision:** AWS WAF on the ALB (AWS common rules, known bad inputs, and a
per-IP rate rule) in front of the gateway's own per-key limits. WAF logs redact
the `Authorization` header. ACM and ExternalDNS are optional (a domain is not
required to try the stack).
**Why both:** WAF counts per client IP before traffic reaches the cluster: cheap
protection against floods and scanners, but it knows nothing about API keys.
The gateway counts per API key (requests, tokens, USD): fairness between
tenants and a spend cap. Neither can do the other's job.
**Detail:** the common rule set blocks request bodies over 8 KB; chat prompts
are often longer, so that one rule only counts.
**Measured:** not yet (needs AWS; Phase 6b).

### Bedrock through the Converse API
**Decision:** one adapter for every Bedrock model, using the Converse and
ConverseStream APIs of the AWS SDK for Go v2. Credentials come from the AWS
default chain (Pod Identity on EKS). SDK retries are off, because the router
owns retries and failover; exceptions that arrive inside a stream (throttling,
model stream errors) get the HTTP status Bedrock uses for them, so the router
treats them like any provider's errors.
**Options:** InvokeModel with each model family's own request format.
**Why:** Converse has one request shape for all models, close to the gateway's
own. **Trade-off:** the AWS SDK adds 5.3 MB to the gateway binary (29.2 to
34.5 MB). Tested with a fake client only (7 tests); no AWS call yet.

### Checked offline: mocked providers, not a real plan
**Decision:** `terraform test` with `mock_provider` for every module and the
example, plus fmt, validate, tflint and Checkov, in CI and in `make tf-check`.
**Why:** a real `terraform plan` needs AWS credentials and makes AWS API calls;
the rule for this phase is no AWS at all. Mocked tests still run the provider's
own argument checks, so they catch real mistakes.
**Measured:** 13 test runs pass. They found one bug a real first plan would
have hit: `for_each` over security group IDs that are unknown until EKS exists
("Invalid for_each argument"); fixed with `count`.
**Trade-off:** mocks check the configuration, not AWS behavior (quotas, API
errors, how long EKS takes). That is what Phase 6b's test sessions are for.

## Phase 7 — CI / GitOps / release

Evidence: `docs/evidence/phase7a-supply-chain.md` (release steps, run locally)
and `docs/evidence/phase7a-gitops.md` (Argo CD and Argo Rollouts on kind).

### CI on every push and pull request
**Decision:** four parallel jobs in `.github/workflows/ci.yml`: Go (vet,
golangci-lint, race tests), checks (gitleaks over every commit, actionlint, helm
lint, Checkov), image (build, Trivy fails on any CRITICAL CVE) and kind (create
the 3-node cluster, install the chart, run the smoke test against the mocks).
**Why a real cluster in CI:** `helm lint` and Checkov read the chart; only an
install shows that the pods start, the probes pass and requests flow.
**Trade-off:** the kind job takes several minutes. It runs in parallel with the
others, so it sets the total time instead of adding to it.

### Pin what CI runs: actions by commit SHA, tools by checksum
**Decision:** every third-party action is pinned to a full commit SHA (the tag is
only a comment). Trivy, gitleaks, actionlint, kind and helm are not installed by
actions at all: `scripts/ci/install-tools.sh` downloads fixed versions and checks
each file against a SHA-256 kept in the repo. The workflow token is read-only.
**Why:** a tag can be moved to other code, and a compromised action runs with the
job's token and secrets. A commit SHA cannot be moved, and a checksum catches a
replaced download.
**Trade-off:** upgrades are manual (new SHA or checksum). Dependabot can open
those pull requests.
**Measured:** a deliberately wrong checksum made the installer stop.

### Scanners: fix what is real, skip the rest in writing
**Decision:** Trivy on both images (fail on CRITICAL); Checkov on the
Dockerfile, the chart and the workflows. Checks that do not apply are skipped in
`.checkov.yaml`, each with its reason (Docker HEALTHCHECK, which Kubernetes
ignores; a hard-coded namespace, which a chart must not have; pull policy
`Always` and image digests, covered by immutable tags and `image.digest`).
**What the first run found:** no NetworkPolicy. The chart now has one (only the
HTTP port is open; `ingressFrom` can limit who connects). kind's CNI enforces
it: with `ingressFrom` set to one pod label, a pod without the label was blocked.
**Measured:** Trivy found 0 vulnerabilities in both images (Debian 13.8
distroless and the Go binaries); Checkov: 0 failed (Dockerfile 48 passed,
workflows 108, chart 87).

### Releases: keyless signing and signed SBOMs
**Decision:** on a `v*` tag, `.github/workflows/release.yml` builds amd64 and
arm64 images, pushes them to GHCR with the built-in token, makes an SPDX SBOM per
image with Syft, signs each image with cosign **keyless** and attaches the SBOM
as a signed attestation, verifies both with the exact workflow identity, pushes
the Helm chart to GHCR as an OCI artifact and signs it.
**Options:** a long-lived cosign key in a repository secret; no signing.
**Why keyless:** there is no private key to leak or rotate. cosign gets a
10-minute certificate from Sigstore for this workflow through GitHub's OIDC
token, and the signature is recorded in Sigstore's public transparency log, so
anyone can check which workflow on which tag signed an image.
**Trade-off:** the log is public, so it shows the repo and workflow names (fine
for a public repo), and signing depends on Sigstore being up. Verifiers must
pin the identity (`--certificate-identity`), or any GitHub workflow's signature
would pass.
**Tested locally first** (by choice, before any public tag): the same steps
against a throwaway registry, with a local key and a signing config that lists
no transparency log, so nothing was published. Signatures and the SBOM
attestation verified; verification **failed** for the wrong key, for an unsigned
image and after the release tag was moved to another image, because signatures
belong to a digest, not a tag.

### GitOps: Argo CD pulls, CI never touches the cluster
**Decision:** Argo CD watches the chart and two values files in git and applies
every change (automated sync, prune, self-heal). A release is a commit that
changes `deploy/gitops/kind-release.yaml`, usually the image tag.
**Options:** CI runs `helm upgrade` with cluster credentials (push model); Flux.
**Why:** the cluster pulls, so CI holds no cluster credentials and a stolen CI
token cannot deploy. Git history is the audit log, rollback is `git revert`,
and changes made by hand are undone.
**Trade-off:** one more system to run. Emergency fixes must also go through git
(or auto-sync must be paused), or Argo CD undoes them.
**Measured:** drift undone in 1.2–7.2 s (deleted NetworkPolicy, loosened PDB,
scaled Rollout). Push to sync about 4 s with a webhook; without it Argo CD polls
every 3 minutes, and syncs came 100–238 s after the push.

### A git server inside kind for release tests
**Decision:** Gitea runs in the cluster and holds a copy of the repo; tests push
release commits there. A real setup points Argo CD at GitHub (one line).
**Why:** the tests need several commits (good, bad, revert), and a public repo
should not collect test commits.
**Two gotchas found:** Gitea 28 calls private addresses only when they are
allowed by IP range (`[security].ALLOWED_HOST_LIST`); with a host name the
webhook was refused and Argo CD fell back to polling. And Argo CD renders Helm
charts offline, where `lookup` finds nothing, so the dev Postgres password
would change on every render; the Application ignores that Secret's data.
(That only worked once the Secret was rendered as `data`, not `stringData`:
see "Found by the metrics" in Phase 4.)

### Canary with Argo Rollouts and a canary check
**Decision:** a Rollout with steps 10% → check → 50% → check → 100%. The check is
a Job that sends 100 requests to the canary pods only (through a canary Service)
and fails on more than 1 non-200 answer. A failed check aborts the rollout: the
canary pods go and the stable version keeps all traffic.
**Options:** analysis on the Prometheus error rate of real traffic (needs the
Phase 4 metrics; planned); blue-green; a traffic router (Gateway API plugin,
AWS ALB) for exact percentages.
**Why a Job check now:** it needs no metrics system, and it tests only the new
version, so one bad pod is not hidden in the average of ten good ones.
**Trade-off:** a synthetic check only finds what it sends (one alias, short
prompts); the real-traffic error rate catches more. Without a traffic router
the traffic share follows the pod count, so the kind release runs 10 replicas
(10% = 1 pod); with 2 replicas a "10%" step would really be a third.
**Measured:** good release promoted in 55.9 s with 0 failed requests; bad
release aborted 21.4 s after the push, and users saw 29 errors in 3,920
requests (0.74%) while it ran.

### One immutable ConfigMap per config version
**What went wrong first:** a canary of a config change was not isolated. All
revisions read one ConfigMap and the bad release changed it. When the canary
was aborted, Argo Rollouts scaled the stable ReplicaSet back up; the new
"stable" pod read the bad config and failed 7 of 20 requests. A `git revert`
fixed the ConfigMap but not that pod (still 5 of 20 failed), because it had
read the file at start. The same happens to any old-version pod that starts
during a rollout: an HPA scale-up, a rescheduled pod, a node drain.
**Decision:** the ConfigMap is named `<release>-config-<hash of the config>`
and is immutable, so each ReplicaSet keeps the config it was released with.
Old versions are kept for old ReplicaSets (`helm.sh/resource-policy: keep`;
for Argo CD `Prune=false` and `IgnoreExtraneous`).
**Options:** the config inside the pod spec (an env var); Kustomize's
`configMapGenerator` (the same idea); reloading config live (pods would change
behavior without any rollout).
**Trade-off:** old ConfigMaps pile up, one small object per config change,
until removed (label `app.kubernetes.io/component=config`). The first upgrade
to this scheme deletes the old fixed-name ConfigMap.
**Measured:** after an aborted bad release, 10 of 10 stable pods answered
20/20; a hand edit of the ConfigMap was rejected (`field is immutable`).

## Phase 9 — README and docs
_TBD_
