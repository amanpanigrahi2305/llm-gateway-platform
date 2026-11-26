# Phase 5 evidence: SLO alert rules, tested

Raw output of `docs/evidence/phase5-slo-rules.sh` (2026-11-26). The rules are
in `deploy/helm/llm-gateway/rules/gateway.rules.yaml` (the chart's
PrometheusRule embeds the same file); the unit tests are in
`observability/rules/tests/gateway.rules.test.yaml`. CI runs `make rules-test`.

- 22 rules: 14 SLI recording rules, 4 SLO burn-rate alerts (availability and
  latency, fast and slow), 4 dependency alerts.
- 13 unit tests: each page condition fires on its own, 0.05% errors and 4xx do
  not alert, 20% slow requests open a ticket but do not page, and each
  dependency alert fires on its condition and stays quiet otherwise.
- Mutation check: 6 weakened versions of the rules; every one makes a test
  fail. The first version of the tests missed two of them (a 10x too sensitive
  latency page, and 4xx counted as valid traffic); two tests were added.

```
promtool, version 3.16.0 (branch: HEAD, revision: e2e28adeee2c5883d000fc82aca6008cfbf7e96d)
## 1. promtool check rules
Checking deploy/helm/llm-gateway/rules/gateway.rules.yaml
  SUCCESS: 22 rules found

## 2. promtool test rules
Processing test file: observability/rules/tests/gateway.rules.test.yaml
  SUCCESS

unit tests in the file: 13
## 3. Mutation check: each weakened rule must make a test fail
  caught: page threshold, 1 h window: 14.4x -> 144x (failing test: a 40-minute burst of 5% errors after 6 clean hours pages through the 1 h window only)
  caught: page threshold, 6 h window: 6x -> 60x (failing test: a steady 1% error rate pages through the 6 h window only)
  caught: latency page 10x too sensitive (failing test: 20% slow overhead opens a ticket (slow burn) but does not page)
  caught: 4xx counted as valid traffic (failing test: 4xx do not dilute the error ratio (2 errors per 102 counted requests page))
  caught: budget alert at 90% instead of 80% (failing test: a key at 85% of its daily budget alerts)
  caught: breaker alert on half-open instead of open (failing test: an open breaker alerts after 1 minute)
```
