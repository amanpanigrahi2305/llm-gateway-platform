#!/usr/bin/env python3
"""Generate the gateway's Grafana dashboards (JSON) from readable panel lists.

    python3 observability/dashboards/generate.py

writes deploy/helm/llm-gateway/dashboards/*.json; the chart turns each file
into a ConfigMap that Grafana's sidecar loads (metrics.dashboards.enabled).
Every panel queries the llm_gateway_* metrics; nothing here is hand-edited JSON.
"""
import json
import pathlib

OUT = pathlib.Path(__file__).resolve().parents[2] / "deploy/helm/llm-gateway/dashboards"
DS = {"type": "prometheus", "uid": "${datasource}"}
RI = "$__rate_interval"
REQ = "llm_gateway_requests_total"


def target(expr, legend="", ref="A", instant=False):
    t = {"datasource": DS, "expr": expr, "legendFormat": legend, "refId": ref}
    if instant:
        t.update({"instant": True, "range": False, "format": "table"})
    return t


def panel(kind, title, targets, unit, pos, desc="", **extra):
    p = {
        "type": kind, "title": title, "description": desc, "datasource": DS,
        "gridPos": {"x": pos[0], "y": pos[1], "w": pos[2], "h": pos[3]},
        "targets": [target(*t) if isinstance(t, tuple) else target(t) for t in targets],
        "fieldConfig": {"defaults": {"unit": unit}, "overrides": []},
        "options": {},
    }
    for i, t in enumerate(p["targets"]):
        t["refId"] = chr(ord("A") + i)
    p.update(extra)
    return p


def ts(title, targets, unit, pos, desc=""):
    p = panel("timeseries", title, targets, unit, pos, desc)
    p["options"] = {"legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi"}}
    return p


def stat(title, expr, unit, pos, desc="", thresholds=None, mappings=None):
    p = panel("stat", title, [expr], unit, pos, desc)
    p["options"] = {"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "background", "graphMode": "none"}
    if thresholds:
        p["fieldConfig"]["defaults"]["thresholds"] = {"mode": "absolute", "steps": thresholds}
    if mappings:
        p["fieldConfig"]["defaults"]["mappings"] = mappings
    return p


def green_to_red(*limits):
    steps = [{"color": "green", "value": None}]
    for color, v in zip(["orange", "red"], limits):
        steps.append({"color": color, "value": v})
    return steps


def q(quantile, metric, by="", where=""):
    sel = f"{{{where}}}" if where else ""
    groups = f"le{', ' + by if by else ''}"
    return f"histogram_quantile({quantile}, sum by ({groups}) (rate({metric}_bucket{sel}[{RI}])))"


def dashboard(uid, title, panels, desc):
    return {
        "uid": uid, "title": title, "description": desc, "tags": ["llm-gateway"],
        "timezone": "utc", "schemaVersion": 39, "version": 1, "refresh": "30s",
        "time": {"from": "now-1h", "to": "now"},
        "templating": {"list": [{
            "name": "datasource", "label": "Prometheus", "type": "datasource", "query": "prometheus",
            "current": {"text": "Prometheus", "value": "prometheus"}, "hide": 0,
        }]},
        "panels": panels,
    }


# "or vector(0)": with no matching series a sum is empty, and Grafana would show
# "No data" instead of 0 when nothing failed.
ERR_SHARE = (f'(sum(rate({REQ}{{status=~"5.."}}[{RI}])) or vector(0)) / clamp_min(sum(rate({REQ}[{RI}])), 1e-9)')

health = dashboard("llm-gateway-health", "LLM Gateway / Service health", [
    stat("Requests / s", f"sum(rate({REQ}[{RI}]))", "reqps", (0, 0, 4, 4)),
    stat("5xx share", ERR_SHARE, "percentunit", (4, 0, 4, 4),
         "Server errors / all requests. 4xx (bad requests, auth, limits) are the client's and not counted.",
         green_to_red(0.001, 0.01)),
    stat("Latency p95", q(0.95, "llm_gateway_request_duration_seconds"), "s", (8, 0, 4, 4)),
    stat("Gateway overhead p95", q(0.95, "llm_gateway_overhead_seconds"), "s", (12, 0, 4, 4),
         "Time in the gateway itself: duration minus time inside provider calls.", green_to_red(0.025, 0.05)),
    stat("Time to first token p95", q(0.95, "llm_gateway_time_to_first_token_seconds"), "s", (16, 0, 4, 4)),
    stat("Pods reporting", "count(llm_gateway_build_info)", "short", (20, 0, 4, 4)),
    ts("Requests / s by status", [(f"sum by (status) (rate({REQ}[{RI}]))", "{{status}}")], "reqps", (0, 4, 12, 8)),
    ts("Latency", [(q(0.5, "llm_gateway_request_duration_seconds"), "p50"),
                   (q(0.95, "llm_gateway_request_duration_seconds"), "p95"),
                   (q(0.99, "llm_gateway_request_duration_seconds"), "p99")], "s", (12, 4, 12, 8)),
    ts("Time to first token (streams)", [(q(0.5, "llm_gateway_time_to_first_token_seconds", "alias"), "p50 {{alias}}"),
                                         (q(0.95, "llm_gateway_time_to_first_token_seconds", "alias"), "p95 {{alias}}")],
       "s", (0, 12, 12, 8)),
    ts("Gateway overhead", [(q(0.5, "llm_gateway_overhead_seconds"), "p50"),
                            (q(0.95, "llm_gateway_overhead_seconds"), "p95"),
                            (q(0.99, "llm_gateway_overhead_seconds"), "p99")], "s", (12, 12, 12, 8)),
    ts("In-flight requests by pod", [("sum by (pod) (llm_gateway_in_flight_requests)", "{{pod}}")], "short", (0, 20, 12, 8)),
    ts("Refused by limits / s", [(f"sum by (reason) (rate(llm_gateway_rate_limited_total[{RI}])) or vector(0)", "{{reason}}")],
       "reqps", (12, 20, 12, 8)),
], "Traffic, errors, latency, time to first token and gateway overhead.")

cost = dashboard("llm-gateway-cost", "LLM Gateway / Cost", [
    stat("USD / hour (now)", f"sum(rate(llm_gateway_cost_usd_total[{RI}])) * 3600", "currencyUSD", (0, 0, 6, 4),
         "Estimated from the price table."),
    stat("USD in the last 24 h", "sum(increase(llm_gateway_cost_usd_total[24h]))", "currencyUSD", (6, 0, 6, 4)),
    stat("Cache savings USD / hour", f"(sum(rate(llm_gateway_cache_saved_usd_total[{RI}])) or vector(0)) * 3600",
         "currencyUSD", (12, 0, 6, 4)),
    stat("Cache hit ratio", f'(sum(rate(llm_gateway_cache_lookups_total{{result="hit"}}[{RI}])) or vector(0)) / '
                            f'clamp_min(sum(rate(llm_gateway_cache_lookups_total[{RI}])), 1e-9)', "percentunit", (18, 0, 6, 4),
         "No data while the response cache is off (it is opt-in)."),
    ts("USD / hour by model", [(f"sum by (provider, model) (rate(llm_gateway_cost_usd_total[{RI}])) * 3600",
                                "{{provider}}/{{model}}")], "currencyUSD", (0, 4, 12, 8)),
    ts("USD / hour by key", [(f"sum by (key_id) (rate(llm_gateway_cost_usd_total[{RI}])) * 3600", "{{key_id}}")],
       "currencyUSD", (12, 4, 12, 8)),
    panel("table", "Top spenders (24 h)",
          [("topk(10, sum by (key_id) (increase(llm_gateway_cost_usd_total[24h])))", "", "A", True)],
          "currencyUSD", (0, 12, 8, 8)),
    panel("bargauge", "Budget used (day and month)",
          [("max by (key_id, period) (llm_gateway_budget_spent_usd / llm_gateway_budget_limit_usd)", "{{key_id}} {{period}}")],
          "percentunit", (8, 12, 8, 8), "Spend so far / budget. The BudgetNearlyExhausted alert fires at 80%.",
          options={"orientation": "horizontal", "displayMode": "gradient"}),
    ts("Tokens / s", [(f"sum by (direction) (rate(llm_gateway_tokens_total[{RI}]))", "{{direction}}")], "short", (16, 12, 8, 8)),
], "Estimated spend by model and key, budgets, tokens and cache savings.")
cost["panels"][7]["fieldConfig"]["defaults"].update({"min": 0, "max": 1, "thresholds": {
    "mode": "absolute", "steps": green_to_red(0.8, 1.0)}})

UP = "llm_gateway_upstream_requests_total"
providers = dashboard("llm-gateway-providers", "LLM Gateway / Providers", [
    stat("Circuit breakers", "max by (provider) (llm_gateway_circuit_breaker_state)", "none", (0, 0, 12, 4),
         "Per provider: closed (OK), half-open (one probe allowed), open (skipped).",
         green_to_red(1, 2),
         [{"type": "value", "options": {"0": {"text": "closed"}, "1": {"text": "half-open"}, "2": {"text": "open"}}}]),
    stat("Limit store (Redis)", "min(llm_gateway_limit_store_up)", "none", (12, 0, 6, 4),
         "1 = Redis answers. 0 = down: limits fail open (or closed, if configured).",
         [{"color": "red", "value": None}, {"color": "green", "value": 1}],
         [{"type": "value", "options": {"0": {"text": "down"}, "1": {"text": "up"}}}]),
    stat("Ledger records lost / h", 'sum(increase(llm_gateway_ledger_records_total{result=~"dropped|failed"}[1h]))',
         "short", (18, 0, 6, 4), "Usage records dropped (buffer full) or failed (database error).", green_to_red(1, 100)),
    ts("Provider error rate", [(f'sum by (provider) (rate({UP}{{result=~"temporary|timeout|target_unusable"}}[{RI}])) / '
                                f'clamp_min(sum by (provider) (rate({UP}{{result!="client_gone"}}[{RI}])), 1e-9)', "{{provider}}")],
       "percentunit", (0, 4, 12, 8), "Failed provider calls / all calls, including failures that failover hid from clients."),
    ts("Provider calls / s by result", [(f"sum by (provider, result) (rate({UP}[{RI}]))", "{{provider}} {{result}}")],
       "reqps", (12, 4, 12, 8)),
    ts("Provider latency p95", [(q(0.95, "llm_gateway_upstream_duration_seconds", "provider"), "{{provider}}")],
       "s", (0, 12, 12, 8)),
    ts("Failovers / s by alias", [(f"sum by (alias) (rate(llm_gateway_failovers_total[{RI}]))", "{{alias}}")],
       "short", (12, 12, 12, 8)),
    ts("Breaker state changes", [("sum by (provider, to) (increase(llm_gateway_circuit_breaker_transitions_total[5m]))",
                                  "{{provider}} -> {{to}}")], "short", (0, 20, 24, 6)),
], "Provider health: errors, latency, breakers, failovers, and the gateway's own dependencies.")

OUT.mkdir(parents=True, exist_ok=True)
for d in (health, cost, providers):
    path = OUT / f"{d['uid'].removeprefix('llm-gateway-')}.json"
    path.write_text(json.dumps(d, indent=2) + "\n")
    print(f"wrote {path.relative_to(OUT.parents[3])}: {len(d['panels'])} panels")
