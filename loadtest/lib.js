// Shared by load.js and chaos.js: the request mix, per-kind checks and the summary.
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';
import exec from 'k6/execution';

export const GATEWAY = __ENV.GATEWAY_URL || 'http://gateway:8080';
export const KEY = __ENV.GATEWAY_KEY;
export const MODEL = __ENV.MODEL || 'default';
// Fraction of requests that ask for a stream.
export const STREAM_RATIO = Number(__ENV.STREAM_RATIO || 0.3);

export const TREND_STATS = ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'];

// Which upstream answered, read from X-Gateway-Provider. This is how the chaos run shows
// that traffic really moved to fake-b during the outage.
const servedBy = new Counter('served_by');

export function setup() {
  if (!KEY) {
    throw new Error('GATEWAY_KEY is not set; scripts/loadtest.sh creates one');
  }
}

// chat sends one request: stream with probability STREAM_RATIO. phase is optional and
// only used by the chaos run to split results by outage window.
export function chat(phase) {
  const stream = Math.random() < STREAM_RATIO;
  const kind = stream ? 'stream' : 'nonstream';
  const tags = { kind };
  if (phase) tags.phase = phase;
  const res = http.post(
    `${GATEWAY}/v1/chat/completions`,
    JSON.stringify({
      model: MODEL,
      stream,
      max_tokens: 64,
      messages: [{ role: 'user', content: 'Say hello to the load test.' }],
    }),
    {
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${KEY}` },
      tags,
    },
  );
  check(
    res,
    {
      'status 200': (r) => r.status === 200,
      'body complete': (r) =>
        stream ? r.body.trimEnd().endsWith('data: [DONE]') : r.body.includes('"choices"'),
    },
    tags,
  );
  const provider = (res.headers['X-Gateway-Provider'] || 'none').split('/')[0];
  servedBy.add(1, { provider, ...(phase ? { phase } : {}) });
}

// phaseAt names the outage window the current moment falls in, relative to test start (the control scenarios use the same clock via startTime).
export function phaseAt(outageStartS, outageEndS) {
  const t = exec.instance.currentTestRunDuration / 1000;
  if (t < outageStartS) return 'pre';
  return t < outageEndS ? 'outage' : 'post';
}

// setMode flips a fakeprovider's global behaviour through its /control endpoint.
export function setMode(baseURL, mode) {
  const res = http.post(`${baseURL}/control`, JSON.stringify({ mode }), {
    headers: { 'Content-Type': 'application/json' },
    tags: { control: 'true' },
  });
  check(res, { 'control accepted': (r) => r.status === 200 });
  console.log(`${new Date().toISOString()} ${baseURL} mode=${mode} status=${res.status}`);
}

const values = (data, name) => {
  const m = data.metrics[name];
  return m ? m.values || m : {};
};

const round = (n, d = 1) => (n === undefined ? null : Number(n.toFixed(d)));

function latency(data, sub) {
  const v = values(data, `http_req_duration${sub}`);
  return { p50: round(v.med), p95: round(v['p(95)']), p99: round(v['p(99)']), max: round(v.max) };
}

function count(data, name) {
  return values(data, name).count || 0;
}

// summarize builds the compact result that scripts/loadtest.sh parses (the line starting
// with @@SUMMARY@@) and a readable block for the console. Sub-metrics such as
// http_req_duration{kind:stream} only exist in `data` because the scripts declare
// thresholds for them.
export function summarize(data, name, phases) {
  const total = values(data, 'http_reqs');
  const failed = values(data, 'http_req_failed');
  const out = {
    name,
    duration_s: round(data.state.testRunDurationMs / 1000),
    requests: total.count,
    rps: round(total.rate),
    error_rate: failed.rate,
    dropped_iterations: count(data, 'dropped_iterations'),
    checks_pass_rate: round(values(data, 'checks').rate, 4),
    all: latency(data, ''),
    kinds: {},
    served: {},
  };
  for (const kind of ['nonstream', 'stream']) {
    out.kinds[kind] = {
      requests: count(data, `http_reqs{kind:${kind}}`),
      error_rate: values(data, `http_req_failed{kind:${kind}}`).rate,
      ...latency(data, `{kind:${kind}}`),
    };
  }
  if (phases) {
    out.phases = {};
    for (const phase of phases) {
      out.phases[phase] = {
        requests: count(data, `http_reqs{phase:${phase}}`),
        error_rate: values(data, `http_req_failed{phase:${phase}}`).rate,
        served_fake_a: count(data, `served_by{phase:${phase},provider:fake-a}`),
        served_fake_b: count(data, `served_by{phase:${phase},provider:fake-b}`),
        ...latency(data, `{phase:${phase}}`),
      };
    }
  }
  const lines = [`${name}: ${out.requests} requests in ${out.duration_s}s (${out.rps} req/s), error rate ${(out.error_rate * 100).toFixed(3)}%`];
  for (const [kind, k] of Object.entries(out.kinds)) {
    lines.push(`  ${kind}: ${k.requests} req, p50 ${k.p50} ms, p95 ${k.p95} ms, p99 ${k.p99} ms`);
  }
  for (const [phase, p] of Object.entries(out.phases || {})) {
    lines.push(`  ${phase}: ${p.requests} req, error rate ${(p.error_rate * 100).toFixed(3)}%, fake-a ${p.served_fake_a} / fake-b ${p.served_fake_b}, p95 ${p.p95} ms`);
  }
  return { stdout: `\n${lines.join('\n')}\n@@SUMMARY@@${JSON.stringify(out)}\n` };
}

// declared (never failing) thresholds make k6 keep these sub-metrics for handleSummary.
export function track(metricNames, tagSets) {
  const t = {};
  for (const m of metricNames) {
    for (const tags of tagSets) {
      t[`${m}{${tags}}`] = [m === 'http_req_duration' ? 'max>=0' : m === 'http_req_failed' ? 'rate>=0' : 'count>=0'];
    }
  }
  return t;
}
