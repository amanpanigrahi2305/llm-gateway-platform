#!/usr/bin/env python3
"""Report for the chaos experiments (see chaos/lib.sh).

  report.py alerts PROMETHEUS_URL   one line: the gateway's pending and firing alerts
  report.py query PROMETHEUS_URL Q  one line: the result of the PromQL query Q
  report.py summary DIR             the result of one experiment, from DIR/k6.csv
                                    (every request), DIR/events.txt (when the
                                    fault started and ended) and DIR/alerts.txt
  report.py logs DIR                gateway log lines ("POD {json}" on stdin)
                                    with their time relative to the fault

Times are seconds since the load started (t=...) or since the fault started
(fault+...). A request belongs to the second it started in.
"""
import csv
import datetime
import json
import math
import sys
import urllib.parse
import urllib.request

GATEWAY_ALERTS = {
    "GatewayAvailabilityBudgetBurnFast", "GatewayAvailabilityBudgetBurnSlow",
    "GatewayLatencyBudgetBurnFast", "GatewayLatencyBudgetBurnSlow",
    "ProviderCircuitOpen", "BudgetNearlyExhausted", "LimitStoreDown", "LedgerWritesFailing",
}
# k6 error codes for requests without an HTTP answer (k6 docs: "Error codes").
NO_ANSWER = {"1050": "timeout", "1211": "timeout", "1212": "conn_refused", "1220": "conn_refused",
             "1000": "conn_error", "1200": "conn_error", "1210": "conn_error", "1213": "conn_error"}


def alerts(url):
    data = json.load(urllib.request.urlopen(url + "/api/v1/alerts", timeout=5))["data"]["alerts"]
    out = []
    for a in data:
        name = a["labels"]["alertname"]
        if name in GATEWAY_ALERTS:
            extra = ",".join(f"{k}={v}" for k, v in sorted(a["labels"].items())
                             if k in ("provider", "key_id", "period", "slo", "long_window"))
            out.append(f"{name}{{{extra}}}={a['state']}")
    print(" ".join(sorted(out)) or "none")


def query(url, q):
    res = json.load(urllib.request.urlopen(
        url + "/api/v1/query?" + urllib.parse.urlencode({"query": q}), timeout=10))["data"]["result"]
    out = []
    for x in res:
        labels = ",".join(f"{k}={v}" for k, v in sorted(x["metric"].items()) if k != "__name__")
        out.append(f"{{{labels}}} {float(x['value'][1]):.4g}")
    print("; ".join(out) or "no data")


def read_events(d):
    events = []
    for line in open(f"{d}/events.txt"):
        ts, kind, *text = line.split()
        events.append((int(ts), kind, " ".join(text)))
    return events


def logs(d):
    """Gateway log lines from stdin as 'POD {json}', relative to the fault."""
    events = read_events(d)
    ref = next((ts for ts, k, _ in events if k == "fault"), events[0][0])
    rows = []
    for line in sys.stdin:
        pod, _, js = line.partition(" ")
        try:
            rec = json.loads(js)
        except ValueError:
            continue
        t = datetime.datetime.fromisoformat(rec["time"].replace("Z", "+00:00")).timestamp() * 1000
        extra = " ".join(f"{k}={v}" for k, v in rec.items() if k not in ("time", "level", "msg"))
        rows.append((t, pod[-5:], rec["msg"], extra))
    rows.sort()
    groups = {}
    for t, pod, msg, extra in rows:
        print(f"  fault{(t - ref) / 1000:+.1f}s {pod} {msg} {extra}")
        key = msg + (" -> " + extra.split("to=")[1].split()[0] if "to=" in extra else "")
        groups.setdefault(key, []).append((t - ref) / 1000)
    for key, ts in groups.items():
        print(f"  {key}: {len(ts)} times, first fault{ts[0]:+.1f}s, median fault{sorted(ts)[len(ts) // 2]:+.1f}s, last fault{ts[-1]:+.1f}s")


def pct(values, q):
    if not values:
        return None
    s = sorted(values)
    return s[max(0, math.ceil(q * len(s)) - 1)]


def fmt_ms(v):
    if v is None:
        return "-"
    return f"{v / 1000:.2f} s" if v >= 1000 else f"{v:.0f} ms"


def result_of(status, code):
    if status == "200":
        return "ok"
    if status in ("", "0"):
        return NO_ANSWER.get(code, f"error_{code or 'unknown'}")
    return f"http_{status}"


def summary(d):
    events = read_events(d)
    t0 = events[0][0]
    fault = next((ts for ts, k, _ in events if k == "fault"), None)
    recover = next((ts for ts, k, _ in events if k == "recover" and fault and ts >= fault), None)

    reqs = []   # (start_ms, duration_ms, result)
    with open(f"{d}/k6.csv") as f:
        for row in csv.DictReader(f):
            if row["metric_name"] != "http_req_duration":
                continue
            dur = float(row["metric_value"])
            end = int(row["timestamp"])
            reqs.append((end - dur, dur, result_of(row["status"], row["error_code"])))
    reqs.sort()
    end_all = max(r[0] for r in reqs) if reqs else t0

    def phase_of(start):
        if fault is None or start < fault:
            return "before"
        if recover is None or start < recover:
            return "during"
        return "after"

    print(f"## Result ({len(reqs):,} requests)")
    print()
    print("| phase | seconds | requests | failed | failed by kind | p50 | p95 | p99 | max |")
    print("|---|---|---|---|---|---|---|---|---|")
    bounds = {"before": (t0, fault or end_all), "during": (fault, recover or end_all), "after": (recover, end_all)}
    for name in ("before", "during", "after"):
        rows = [r for r in reqs if phase_of(r[0]) == name]
        if not rows:
            continue
        lo, hi = bounds[name]
        failed = [r for r in rows if r[2] != "ok"]
        kinds = {}
        for r in failed:
            kinds[r[2]] = kinds.get(r[2], 0) + 1
        durs = [r[1] for r in rows]
        print(f"| {name} | {(hi - lo) / 1000:.0f} | {len(rows):,} | {len(failed):,} ({100 * len(failed) / len(rows):.2f}%) "
              f"| {', '.join(f'{k}={v}' for k, v in sorted(kinds.items())) or '-'} "
              f"| {fmt_ms(pct(durs, .5))} | {fmt_ms(pct(durs, .95))} | {fmt_ms(pct(durs, .99))} | {fmt_ms(max(durs))} |")
    print()

    if fault is not None:
        failed = [r for r in reqs if r[2] != "ok" and r[0] >= fault]
        if failed:
            print(f"failed requests started from fault+{(failed[0][0] - fault) / 1000:.1f}s "
                  f"to fault+{(failed[-1][0] - fault) / 1000:.1f}s")
        else:
            print("no failed requests after the fault started")
        slow = [r for r in reqs if r[0] >= fault and r[1] > 1000]
        if slow:
            print(f"requests over 1 s: {len(slow):,}, started from fault+{(slow[0][0] - fault) / 1000:.1f}s "
                  f"to fault+{(slow[-1][0] - fault) / 1000:.1f}s")
        print()

    print("### Timeline (5-second buckets by request start)")
    print()
    print("| t | requests | failed | p50 | p95 | max | event |")
    print("|---|---|---|---|---|---|---|")
    notes = {}
    for ts, kind, text in events[1:]:
        notes.setdefault(int((ts - t0) // 5000), []).append(f"{kind}: {text}")
    buckets = {}
    for r in reqs:
        buckets.setdefault(int((r[0] - t0) // 5000), []).append(r)
    for b in range(0, max(list(buckets) + list(notes) + [0]) + 1):
        rows = buckets.get(b, [])
        durs = [r[1] for r in rows]
        kinds = {}
        for r in rows:
            if r[2] != "ok":
                kinds[r[2]] = kinds.get(r[2], 0) + 1
        fail = ", ".join(f"{k}={v}" for k, v in sorted(kinds.items())) or "0"
        print(f"| {b * 5} | {len(rows)} | {fail} | {fmt_ms(pct(durs, .5))} | {fmt_ms(pct(durs, .95))} "
              f"| {fmt_ms(max(durs) if durs else None)} | {'; '.join(notes.get(b, []))} |")
    print()

    print("### Alerts (polled every 10 s)")
    print()
    seen = {}   # alert -> {"pending": ts, "firing": ts, "last": ts}
    polls = []
    for line in open(f"{d}/alerts.txt"):
        ts, _, rest = line.strip().partition(" ")
        ts = int(ts)
        polls.append(ts)
        if rest in ("none", "error", ""):
            continue
        for item in rest.split():
            key, _, state = item.rpartition("=")
            s = seen.setdefault(key, {})
            s.setdefault(state, ts)
            s["last"] = ts
    ref = fault or t0
    label = "fault" if fault else "t"
    if not seen:
        print("no gateway alert went pending or fired")
    for key, s in sorted(seen.items()):
        later = [p for p in polls if p > s["last"]]
        parts = [f"{st} at {label}+{(s[st] - ref) / 1000:.0f}s" for st in ("pending", "firing") if st in s]
        parts.append(f"gone at {label}+{(later[0] - ref) / 1000:.0f}s" if later else "still active at the end")
        print(f"- {key}: " + ", ".join(parts))


if __name__ == "__main__":
    mode = sys.argv[1]
    if mode == "alerts":
        alerts(sys.argv[2])
    elif mode == "query":
        query(sys.argv[2], sys.argv[3])
    elif mode == "logs":
        logs(sys.argv[2])
    else:
        summary(sys.argv[2])
