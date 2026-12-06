// Provider outage under constant load: fakeprovider-a is switched to fail_500 at
// OUTAGE_START and back to ok at OUTAGE_END while traffic keeps flowing. Failover to
// fakeprovider-b should keep the client-visible error rate under 1%.
//
// Env: GATEWAY_KEY (required), GATEWAY_URL, FAKE_A_URL (the control endpoint, reachable
// from the k6 container), CHAOS_RATE (default 100 req/s), DURATION_S (default 90),
// OUTAGE_START (default 20), OUTAGE_END (default 50), P95_MS (default 500).
import { chat, phaseAt, setMode, setup as requireKey, summarize, track, TREND_STATS } from './lib.js';

const RATE = Number(__ENV.CHAOS_RATE || 100);
const DURATION_S = Number(__ENV.DURATION_S || 90);
const OUTAGE_START = Number(__ENV.OUTAGE_START || 20);
const OUTAGE_END = Number(__ENV.OUTAGE_END || 50);
const FAKE_A_URL = __ENV.FAKE_A_URL || 'http://fakeprovider-a:8081';
const P95_MS = Number(__ENV.P95_MS || 500);

const once = (startTime, execName) => ({
  executor: 'per-vu-iterations',
  vus: 1,
  iterations: 1,
  startTime: `${startTime}s`,
  exec: execName,
});

export const options = {
  scenarios: {
    load: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: `${DURATION_S}s`,
      preAllocatedVUs: Math.ceil(RATE / 2),
      maxVUs: RATE * 10,
    },
    outage_begin: once(OUTAGE_START, 'outageBegin'),
    outage_end: once(OUTAGE_END, 'outageEnd'),
  },
  summaryTrendStats: TREND_STATS,
  thresholds: {
    // Declared first so the real thresholds below win on the keys they share.
    ...track(
      ['http_reqs', 'http_req_failed', 'http_req_duration'],
      ['phase:pre', 'phase:outage', 'phase:post', 'kind:nonstream', 'kind:stream'],
    ),
    ...track(['served_by'], [
      'phase:pre,provider:fake-a', 'phase:pre,provider:fake-b',
      'phase:post,provider:fake-b',
      'phase:outage,provider:fake-a',
    ]),
    // The headline: clients do not see the outage.
    'http_req_failed{phase:outage}': ['rate<0.01'],
    http_req_failed: ['rate<0.01'],
    checks: ['rate>0.99'],
    http_req_duration: [`p(95)<${P95_MS}`],
    // Guards against a vacuous pass: traffic really moved to b, and came back to a.
    'served_by{phase:outage,provider:fake-b}': ['count>0'],
    'served_by{phase:post,provider:fake-a}': ['count>0'],
  },
};

export const setup = requireKey;

export default function () {
  chat(phaseAt(OUTAGE_START, OUTAGE_END));
}

export function outageBegin() {
  setMode(FAKE_A_URL, 'fail_500');
}

export function outageEnd() {
  setMode(FAKE_A_URL, 'ok');
}

// Leave the fake healthy even if the run was aborted between the two control calls.
export function teardown() {
  setMode(FAKE_A_URL, 'ok');
}

export function handleSummary(data) {
  return summarize(data, 'chaos', ['pre', 'outage', 'post']);
}
