#!/usr/bin/env bash
# Asserts the observability stack works after scripts/smoke.sh has generated traffic:
# gateway metrics, the Prometheus target and the provisioned Grafana dashboard. Needs
# bash, curl and jq. Override with METRICS (gateway metrics port, published on loopback
# only), PROMETHEUS and GRAFANA.
set -euo pipefail

METRICS=${METRICS:-http://127.0.0.1:9090}
PROMETHEUS=${PROMETHEUS:-http://localhost:9091}
GRAFANA=${GRAFANA:-http://localhost:3000}

fail() { echo "FAIL: $*" >&2; exit 1; }

# retry DESCRIPTION CMD...: polls for up to ~30s, since Prometheus scrapes every 5s and
# Grafana provisions on startup.
retry() {
  local what=$1; shift
  for _ in $(seq 1 30); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  fail "$what"
}

body=$(mktemp)
trap 'rm -f "$body"' EXIT

metric_has_200() {
  curl -fsS "$METRICS/metrics" >"$body" && grep -Eq '^gateway_requests_total\{[^}]*code="200"[^}]*\} [1-9]' "$body"
}
failovers_positive() {
  curl -fsS "$METRICS/metrics" >"$body" && grep -E '^gateway_failovers_total\{' "$body" | awk '{ s += $2 } END { exit !(s > 0) }'
}
target_up() {
  curl -fsS "$PROMETHEUS/api/v1/targets" | jq -e '.data.activeTargets | any(.labels.job == "gateway" and .health == "up")'
}
prom_has_requests() {
  curl -fsS --get "$PROMETHEUS/api/v1/query" --data-urlencode 'query=sum(gateway_requests_total{code="200"})' |
    jq -e '(.data.result[0].value[1] | tonumber) > 0'
}
dashboard_ok() {
  [ "$(curl -sS -o /dev/null -w '%{http_code}' "$GRAFANA/api/dashboards/uid/llm-gateway")" = 200 ]
}

echo "metrics: gateway_requests_total has a code=200 series"
retry "no gateway_requests_total{code=\"200\"} on $METRICS/metrics" metric_has_200
echo "metrics: gateway_failovers_total > 0"
retry "gateway_failovers_total is 0 or missing" failovers_positive
echo "metrics: the public port does not serve /metrics"
[ "$(curl -sS -o /dev/null -w '%{http_code}' "${GATEWAY:-http://localhost:8080}/metrics")" != 200 ] || fail "/metrics is exposed on the public port"
echo "prometheus: target gateway is up and has scraped requests"
retry "prometheus target gateway is not up" target_up
retry "prometheus has no gateway_requests_total{code=\"200\"}" prom_has_requests
echo "grafana: dashboard llm-gateway is provisioned"
retry "grafana has no dashboard llm-gateway" dashboard_ok

echo "metrics check passed"
