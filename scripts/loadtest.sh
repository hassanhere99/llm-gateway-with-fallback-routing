#!/usr/bin/env bash
# Load and chaos tests against the compose stack with k6. Usage:
#   scripts/loadtest.sh [load|chaos|all]      (default: all; also `make loadtest`, `make chaos`)
#
# Starts gateway + both fake providers (with a fixed upstream latency), creates a team
# with limits high enough not to interfere, runs k6 inside compose, and prints a markdown
# summary (also appended to $GITHUB_STEP_SUMMARY when set). Needs docker compose, curl, jq.
# Tunables: FAKE_LATENCY (50ms), RATE and DURATION for the load run, CHAOS_RATE (100),
# P95_MS (500). SKIP_UP=1 reuses a running stack.
set -euo pipefail
cd "$(dirname "$0")/.."

WHAT=${1:-all}
case "$WHAT" in load | chaos | all) ;; *) echo "usage: $0 [load|chaos|all]" >&2; exit 2 ;; esac

export FAKE_LATENCY=${FAKE_LATENCY:-50ms}
GATEWAY=${GATEWAY:-http://localhost:8080}
METRICS=${METRICS:-http://127.0.0.1:9090}
FAKE_A=${FAKE_A:-http://localhost:8091}
GATEWAY_CLI=${GATEWAY_CLI:-docker compose exec -T gateway /gateway}
RATE=${RATE:-200}
DURATION=${DURATION:-60s}
CHAOS_RATE=${CHAOS_RATE:-100}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"; curl -fsS -o /dev/null -X POST "$FAKE_A/control" -d "{\"mode\":\"ok\"}" || true' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

if [ "${SKIP_UP:-0}" != "1" ]; then
  # Only what the test needs; Prometheus and Grafana would just compete for CPU.
  docker compose up -d --build gateway fakeprovider-a fakeprovider-b
fi
for _ in $(seq 1 60); do
  curl -fsS "$GATEWAY/healthz" >/dev/null 2>&1 && break
  sleep 2
done
curl -fsS "$GATEWAY/healthz" >/dev/null || fail "gateway did not become healthy"

TEAM="loadtest-$(date +%s)-$$"
# $GATEWAY_CLI is deliberately unquoted: it is a command plus arguments.
# shellcheck disable=SC2086
$GATEWAY_CLI teams create --name "$TEAM" --budget-usd 1000000 --rpm 1000000 --tpm 2000000000 >/dev/null
# shellcheck disable=SC2086
GATEWAY_KEY=$($GATEWAY_CLI keys create --team "$TEAM" --name loadtest 2>/dev/null | grep -o 'lgw_[A-Za-z0-9_-]*' | head -1)
[ -n "$GATEWAY_KEY" ] || fail "could not create an API key"
export GATEWAY_KEY

failovers() {
  curl -fsS "$METRICS/metrics" | awk '/^gateway_failovers_total\{/ { s += $2 } END { printf "%d\n", s }'
}

# run_k6 NAME SCRIPT: leaves k6's exit code in $rc_NAME and its summary JSON in $tmp/NAME.json.
rc_load=0 rc_chaos=0
run_k6() {
  local name=$1 script=$2 rc=0
  echo "=== k6 $name ($script)"
  docker compose --profile loadtest run --rm -T \
    -e GATEWAY_KEY -e RATE="$RATE" -e DURATION="$DURATION" -e CHAOS_RATE="$CHAOS_RATE" \
    k6 run "/loadtest/$script" 2>&1 | tee "$tmp/$name.log" || rc=${PIPESTATUS[0]}
  grep -h '^@@SUMMARY@@' "$tmp/$name.log" | sed 's/^@@SUMMARY@@//' >"$tmp/$name.json" || true
  [ -s "$tmp/$name.json" ] || fail "k6 $name printed no summary (see log above)"
  printf -v "rc_$name" '%s' "$rc"
}

pct() { printf '(((%s // 0) * 100000) | round / 1000)' "$1"; }

report() {
  echo "## Gateway load test"
  echo
  echo "Environment: $(nproc) vCPU, fake upstreams with a fixed ${FAKE_LATENCY} latency per request (k6, gateway, Postgres, Redis and the fakes share this one machine). Numbers measure gateway overhead and failover behaviour, not LLM speed."
  if [ -s "$tmp/load.json" ]; then
    echo
    echo "### Load: ${RATE} req/s target for ${DURATION} (70% non-stream, 30% stream)"
    echo
    jq -r "
      \"Achieved \(.rps) req/s over \(.duration_s)s (\(.requests) requests), dropped iterations: \(.dropped_iterations), error rate \($(pct .error_rate))%, k6 thresholds: ${rc_load:-?} (0 = passed).\",
      \"\",
      \"| Traffic | Requests | p50 ms | p95 ms | p99 ms | Error rate % |\",
      \"|---|---:|---:|---:|---:|---:|\",
      (.kinds | to_entries[] | \"| \(.key) | \(.value.requests) | \(.value.p50) | \(.value.p95) | \(.value.p99) | \($(pct .value.error_rate)) |\"),
      \"| all | \(.requests) | \(.all.p50) | \(.all.p95) | \(.all.p99) | \($(pct .error_rate)) |\"
    " "$tmp/load.json"
  fi
  if [ -s "$tmp/chaos.json" ]; then
    echo
    echo "### Chaos: fakeprovider-a returns 500 from t=20s to t=50s of a 90s run at ${CHAOS_RATE} req/s"
    echo
    jq -r "
      \"Overall: \(.requests) requests, error rate \($(pct .error_rate))%, k6 thresholds: ${rc_chaos:-?} (0 = passed). Gateway failovers recorded during the chaos run: ${chaos_failovers:-n/a}.\",
      \"\",
      \"| Phase | Requests | Error rate % | Answered by fake-a | Answered by fake-b | p95 ms |\",
      \"|---|---:|---:|---:|---:|---:|\",
      (.phases | to_entries[] | \"| \(.key) | \(.value.requests) | \($(pct .value.error_rate)) | \(.value.served_fake_a) | \(.value.served_fake_b) | \(.value.p95) |\"),
      \"\",
      \"| Traffic | Requests | p50 ms | p95 ms | p99 ms |\",
      \"|---|---:|---:|---:|---:|\",
      (.kinds | to_entries[] | \"| \(.key) | \(.value.requests) | \(.value.p50) | \(.value.p95) | \(.value.p99) |\")
    " "$tmp/chaos.json"
  fi
}

chaos_failovers=n/a
if [ "$WHAT" = load ] || [ "$WHAT" = all ]; then run_k6 load load.js; fi
if [ "$WHAT" = chaos ] || [ "$WHAT" = all ]; then
  before=$(failovers)
  run_k6 chaos chaos.js
  chaos_failovers=$(($(failovers) - before))
fi

echo
report | tee "$tmp/report.md"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then cat "$tmp/report.md" >>"$GITHUB_STEP_SUMMARY"; fi

if [ "$rc_load" != 0 ] || [ "$rc_chaos" != 0 ]; then
  fail "k6 thresholds failed (load exit $rc_load, chaos exit $rc_chaos)"
fi
