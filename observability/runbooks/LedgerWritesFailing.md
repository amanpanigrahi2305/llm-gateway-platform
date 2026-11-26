# LedgerWritesFailing

**What it means:** usage records are being dropped (the in-memory buffer is
full) or rejected by Postgres. Added after the incident in
`docs/postmortems/2026-11-26-ledger-writes-failed.md`, where every write failed
silently.

**Impact:** no client impact (requests never wait for the ledger), but cost
and usage reports have gaps. Every record is still in the gateway's JSON log
(`"msg":"request"`), so the data can be rebuilt from logs.

## Check

1. Which result:
   ```promql
   sum by (result) (rate(llm_gateway_ledger_records_total[5m]))
   ```
   - `failed`: Postgres rejected the batch (connection, authentication, schema).
   - `dropped`: the buffer (`ledger.buffer_size`) was full: Postgres too slow or down.
2. The reason, from the gateway log (one line per failed batch):
   `kubectl -n llm-gateway logs -l app.kubernetes.io/name=llm-gateway --since=10m | grep 'usage ledger write failed'`
3. Postgres side: `password authentication failed` means the password the
   gateway has does not match the database (that was the incident above);
   `too many connections`, disk full and failover events point elsewhere.

## Fix

- **Authentication:** make the gateway's secret and the database password the
  same (on AWS: the RDS-managed secret in Secrets Manager, read by the Secrets
  Store CSI driver; restart the gateway pods after rotating it).
- **Postgres down or slow:** restore it; records written while it was down are
  lost from the ledger but remain in the logs.
- **Buffer too small for the traffic:** raise `ledger.buffer_size` or
  `ledger.batch_size`.
