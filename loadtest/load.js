// Steady-state load: ramp to a constant arrival rate against /v1/chat/completions with a
// 70/30 non-stream/stream mix. Run through scripts/loadtest.sh (make loadtest).
//
// Env: GATEWAY_KEY (required), GATEWAY_URL, RATE (req/s, default 200), DURATION (default
// 60s, held at RATE), RAMP (default 10s), P95_MS (latency budget, default 500).
import { chat, setup as requireKey, summarize, track, TREND_STATS } from './lib.js';

const RATE = Number(__ENV.RATE || 200);
const P95_MS = Number(__ENV.P95_MS || 500);

export const options = {
  scenarios: {
    load: {
      executor: 'ramping-arrival-rate',
      startRate: Math.max(1, Math.round(RATE / 10)),
      timeUnit: '1s',
      preAllocatedVUs: Math.ceil(RATE / 2),
      maxVUs: RATE * 10,
      stages: [
        { target: RATE, duration: __ENV.RAMP || '10s' },
        { target: RATE, duration: __ENV.DURATION || '60s' },
      ],
    },
  },
  summaryTrendStats: TREND_STATS,
  thresholds: {
    ...track(['http_reqs', 'http_req_failed'], ['kind:nonstream', 'kind:stream']),
    http_req_failed: ['rate<0.01'],
    checks: ['rate>0.99'],
    http_req_duration: [`p(95)<${P95_MS}`],
    'http_req_duration{kind:nonstream}': [`p(95)<${P95_MS}`],
    'http_req_duration{kind:stream}': [`p(95)<${P95_MS}`],
  },
};

export const setup = requireKey;

export default function () {
  chat();
}

export function handleSummary(data) {
  return summarize(data, 'load');
}
