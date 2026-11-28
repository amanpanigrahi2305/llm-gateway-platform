# Postmortem: the usage ledger lost every record after an Argo CD sync

| | |
|---|---|
| Date | 2026-11-26 (times in UTC) |
| Where | local kind cluster, release managed by Argo CD (Phase 4 work) |
| Impact | 100% of usage records lost from 18:26:48 until the fix (5 to 7 minutes): 3,839 records. No client saw an error. |
| Detected by | the new `llm_gateway_ledger_records_total` metric, read by hand during an evidence run. No alert existed. |
| Fixed in | f03e128 (`fix(helm): keep the dev Postgres password across Argo CD syncs`) |
| Status | fixed and verified; two action items open |

This is a blameless review. Of the failures found so far it is the worst
one that happened without being planned: data was lost for good, and nothing
said so. The chaos experiments found a bigger risk for users (chaos 2: a slow
provider made every normal request take 8–10 s, with no failover and no alert),
but in a planned test that was fixed and verified the same day; see
`chaos/02-provider-slow.md`.

## Summary

The gateway writes one usage record per request to Postgres (the ledger: who
used which model, tokens, cost). Writes happen in the background in batches,
so a failed write never fails a client request.

After an Argo CD sync, the dev Postgres Secret got a new random password.
Postgres keeps the password it was first started with, so every gateway pod
started after the sync could not log in. Every batch failed and was dropped.
Clients saw nothing; only an ERROR log line per batch and a counter showed it.

## Timeline (UTC)

| Time | What happened |
|---|---|
| 2026-11-26 03:35 | 72c211d adds Argo CD. The Application ignores `/data` on the dev Postgres Secret, because Argo CD renders the chart offline, where Helm's `lookup` finds nothing and the template makes a new random password on every render. The bug is in place from here. |
| 2026-11-26, Phase 4 start | The kind cluster is recreated. Argo CD's first sync creates the Secret; Postgres initialises with that first password. |
| 18:26:48 | A sync (new chart version with metrics) re-applies the Secret with a new password. New gateway pods roll out with it. Postgres logs the first `password authentication failed for user "gateway"`. Every ledger write fails from here. |
| 18:28:43 | Gateway pods log `usage ledger write failed; records dropped` for each batch. |
| 18:29:44 | **Detected.** The Phase 4 evidence script prints `sum by (result) (llm_gateway_ledger_records_total)`: failed=3838, written=0. |
| 18:30–18:31 | Postgres log and gateway log show the authentication error. Cause found: the Secret is rendered with `stringData`. |
| 18:31:44 | Fix tried on the cluster: the Secret rendered with `data` (base64), pushed to the in-cluster git server, synced by Argo CD; Postgres restarted once so that its password and the Secret agree again (its data is in an emptyDir, so it re-initialised with the kept password). |
| 18:33:35 | **Verified**: the password's SHA-256 fingerprint `c195c2775cff` is the same before and after the next syncs; 20 of 20 test requests are written; Postgres logs 0 authentication failures since the restart. |
| 18:35:35 | Fix committed as f03e128. |
| 18:41 | Phase 4 evidence: 0 failed and 0 dropped in the last 10 minutes; 4,571 rows in `usage_records`. |

Time to detect: about 3 minutes, by luck (someone was reading that metric).
Time to a verified fix: about 7 minutes from the first failure.

## Impact

- **Lost data:** 3,839 usage records (the `failed` counter at the end). Each one
  is a request whose tokens and cost are missing from the ledger, so cost
  reports and chargeback for that window are wrong.
- **Not affected:** clients (every request succeeded), rate limits and
  budgets (they live in Redis, not in the ledger), metrics.
- **Not recovered:** every "request" log line has the same fields as a ledger
  row (request_id, key, team, model, tokens, cost), so the rows could have been
  rebuilt from logs. On kind the logs went away with the replaced pods; there is
  no central log store.

## Root cause

Five whys:

1. Why did writes fail? The gateway's password did not match Postgres's.
2. Why did they differ? The Secret changed after Postgres had initialised its
   data directory. The official Postgres image reads `POSTGRES_PASSWORD` only
   on first start.
3. Why did the Secret change? The chart makes a random password when Helm's
   `lookup` finds no existing Secret. Argo CD always renders offline, so it
   made a new password on every render, and every sync applied it.
4. Why did the `ignoreDifferences` on `/data` not stop that? It hid the
   difference (the app stayed "Synced"), and `RespectIgnoreDifferences=true`
   keeps the live value of `/data` during a sync. But the template set
   `stringData`, a different, write-only field that the API server copies into
   `data`. The ignore rule did not cover it, so the new password went through.
5. Why did nobody notice for so long? The ledger is asynchronous on purpose,
   so clients never see its errors. Before Phase 4 there was no ledger
   metric, and there was no alert on it at all.

Contributing factors:

- A password generated inside a chart template works with `helm install`
  (where `lookup` sees the existing Secret) but not with GitOps tools that
  render offline. The difference is easy to miss.
- The dev Postgres keeps its data in an emptyDir, so a restart re-initialises
  it. That made the fix easy here, but in a real database the old password
  would have stayed until someone changed it by hand.

## Fix

- f03e128: the Secret is rendered with `data: password: <base64>`. Now the
  field Argo CD ignores is the field the template sets, so a sync keeps the
  live password.
- For real environments the chart does not generate database passwords: the
  ledger reads the password from an environment variable
  (`ledger.password_env`), filled from AWS Secrets Manager through the Secrets
  Store CSI driver (`secretsStore`, Phase 6a).

## Verification

- Password fingerprint (first 12 hex characters of its SHA-256) unchanged
  across two syncs after the fix: `c195c2775cff` both times.
- After one Postgres restart: 20 of 20 test requests written; 0
  `password authentication failed` lines in the Postgres log.
- In the Phase 4 evidence (`docs/evidence/phase4-observability.md`, section
  H): `increase(llm_gateway_ledger_records_total[10m])` gave failed=0,
  dropped=0, written=4,638.

## What went well

- The ledger counter, added in Phase 4 a few minutes earlier, made the problem
  visible within 3 minutes.
- The logs had the exact error, without any prompt or answer text.
- The fix was one template line, and Argo CD rolled it out from git.

## What went badly

- Nothing alerted. A person found it by reading evidence output.
- The data could not be rebuilt, because kind has no central logs.
- The bug lived for about 15 hours (since 72c211d) without being seen; we
  cannot tell whether it also hit the earlier cluster, because that cluster
  had no ledger metric.

## Action items

| # | Action | Status |
|---|---|---|
| 1 | Render the dev Secret with `data`, not `stringData` | done, f03e128 |
| 2 | Alert `LedgerWritesFailing` (any failed or dropped record for 5 min, a ticket), with a promtool unit test and a runbook | done, 1745f08 and 886c4ee |
| 3 | GitOps test: after two syncs, check that `llm_gateway_ledger_records_total{result="failed"}` did not grow | open |
| 4 | A small tool that rebuilds missing ledger rows from the "request" log lines (CloudWatch Logs on AWS) | open |
| 5 | Never generate credentials in chart templates for real environments; use Secrets Manager (`secretsStore`, `ledger.password_env`) | done for the AWS path (9c42e83); the dev Postgres keeps its generated password |
