#!/usr/bin/env python3
"""Reads one gateway pod's /metrics and compares two snapshots.

  metrics-diff.py snap URL FILE            save the metrics at URL to FILE
  metrics-diff.py diff BEFORE AFTER SECS   one JSON line: what happened between

The diff has the requests by status, the gateway overhead p50/p95/p99 (from
llm_gateway_overhead_seconds, interpolated inside buckets the way PromQL's
histogram_quantile does), the CPU cores the process used (from
process_cpu_seconds_total over SECS), the ledger results and the mean time of
one provider call. It reads the pod directly, so it needs no Prometheus.
"""
import json
import math
import re
import sys
import urllib.request

LABEL = re.compile(r'(\w+)="((?:[^"\\]|\\.)*)"')


def parse(text):
    """{(name, frozenset(labels)): value} for every sample line."""
    out = {}
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        head, _, value = line.rpartition(" ")
        name, _, labels = head.partition("{")
        out[(name, frozenset(LABEL.findall(labels)))] = float(value)
    return out


def total(samples, name, **match):
    return sum(v for (n, ls), v in samples.items()
               if n == name and all((k, want) in ls for k, want in match.items()))


def by_label(samples, name, label):
    res = {}
    for (n, ls), v in samples.items():
        if n == name:
            key = dict(ls).get(label, "")
            res[key] = res.get(key, 0) + v
    return res


def quantiles(before, after, name, qs):
    """histogram_quantile over the increase between two snapshots."""
    def buckets(s):
        res = {}
        for le, v in by_label(s, name + "_bucket", "le").items():
            res[float(le)] = v
        return res
    b, a = buckets(before), buckets(after)
    les = sorted(a)
    inc = [(le, a[le] - b.get(le, 0)) for le in les]
    count = inc[-1][1] if inc else 0
    out = {}
    for q in qs:
        if count <= 0:
            out[q] = None
            continue
        rank = q * count
        prev_le, prev_n = 0.0, 0.0
        for le, n in inc:
            if n >= rank:
                if math.isinf(le):
                    out[q] = prev_le      # like PromQL: the highest finite bound
                elif n == prev_n:
                    out[q] = le
                else:
                    out[q] = prev_le + (le - prev_le) * (rank - prev_n) / (n - prev_n)
                break
            prev_le, prev_n = le, n
    return out


def main():
    mode = sys.argv[1]
    if mode == "snap":
        text = urllib.request.urlopen(sys.argv[2], timeout=10).read().decode()
        with open(sys.argv[3], "w") as f:
            f.write(text)
        return
    before = parse(open(sys.argv[2]).read())
    after = parse(open(sys.argv[3]).read())
    secs = float(sys.argv[4])

    def inc(name, **match):
        return total(after, name, **match) - total(before, name, **match)

    status = {k: round(v - by_label(before, "llm_gateway_requests_total", "status").get(k, 0))
              for k, v in by_label(after, "llm_gateway_requests_total", "status").items()}
    ledger = {k: round(v - by_label(before, "llm_gateway_ledger_records_total", "result").get(k, 0))
              for k, v in by_label(after, "llm_gateway_ledger_records_total", "result").items()}
    q = quantiles(before, after, "llm_gateway_overhead_seconds", (0.5, 0.95, 0.99))
    calls = inc("llm_gateway_upstream_duration_seconds_count")
    print(json.dumps({
        "requests": sum(status.values()),
        "status": {k: v for k, v in sorted(status.items()) if v},
        "overhead_p50_ms": None if q[0.5] is None else round(q[0.5] * 1000, 2),
        "overhead_p95_ms": None if q[0.95] is None else round(q[0.95] * 1000, 2),
        "overhead_p99_ms": None if q[0.99] is None else round(q[0.99] * 1000, 2),
        "cpu_cores": round(inc("process_cpu_seconds_total") / secs, 3),
        "upstream_mean_ms": round(inc("llm_gateway_upstream_duration_seconds_sum") / calls * 1000, 1) if calls else None,
        "ledger": {k: v for k, v in sorted(ledger.items()) if v},
    }))


if __name__ == "__main__":
    main()
