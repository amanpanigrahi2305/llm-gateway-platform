// One step of a capacity test: exactly RATE requests per second for DURATION
// (an open model: the rate does not drop when answers slow down), then one
// line "K6RESULT {json}" with what happened. Run it inside the cluster with
// scripts/loadtest/k6-job.sh so the load does not go through the host's port
// mapping. Uses only the mock provider (no LLM cost).
//
//   scripts/loadtest/k6-job.sh perf capacity.js -e RATE=800 -e GATEWAY_URL=http://llm-gateway
//
// Options (with -e): GATEWAY_URL, GATEWAY_KEY, MODEL, RATE, DURATION.
import http from 'k6/http';
import { Counter } from 'k6/metrics';

const rate = Number(__ENV.RATE || 100);
const duration = __ENV.DURATION || '60s';

// Each request is counted once, by result.
const results = {
  ok: new Counter('result_ok'),
  http_4xx: new Counter('result_http_4xx'),
  http_5xx: new Counter('result_http_5xx'),
  conn_error: new Counter('result_conn_error'),
};

export const options = {
  discardResponseBodies: true,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    step: {
      executor: 'constant-arrival-rate',
      rate,
      timeUnit: '1s',
      duration,
      // All users exist from the start (k6 adds users too slowly to absorb a
      // short latency spike): enough for 1 s answers at the full rate. When
      // all are busy, k6 skips the request ("dropped").
      preAllocatedVUs: Math.max(50, rate),
      maxVUs: Math.max(50, rate),
    },
  },
};

const url = (__ENV.GATEWAY_URL || 'http://llm-gateway') + '/v1/chat/completions';
const params = {
  headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${__ENV.GATEWAY_KEY}` },
  timeout: '10s',
};
const body = JSON.stringify({
  model: __ENV.MODEL || 'fast',
  messages: [{ role: 'user', content: 'capacity test' }],
  max_tokens: 5,
});

export default function () {
  const res = http.post(url, body, params);
  if (res.status === 200) results.ok.add(1);
  else if (res.status === 0) results.conn_error.add(1);
  else if (res.status < 500) results.http_4xx.add(1);
  else results.http_5xx.add(1);
}

export function handleSummary(data) {
  const m = data.metrics;
  const count = (name) => (m[name] ? m[name].values.count : 0);
  const d = m.http_req_duration.values;
  const out = {
    target_rps: rate,
    duration,
    requests: count('http_reqs'),
    dropped: count('dropped_iterations'),
    ok: count('result_ok'),
    http_4xx: count('result_http_4xx'),
    http_5xx: count('result_http_5xx'),
    conn_error: count('result_conn_error'),
    p50_ms: Number(d.med.toFixed(2)),
    p95_ms: Number(d['p(95)'].toFixed(2)),
    p99_ms: Number(d['p(99)'].toFixed(2)),
    max_ms: Number(d.max.toFixed(2)),
    max_vus: m.vus_max ? m.vus_max.values.max : 0,
  };
  return { stdout: `K6RESULT ${JSON.stringify(out)}\n` };
}
