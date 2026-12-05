#!/usr/bin/env bash
# End-to-end smoke test for the compose stack (`make up`): auth, proxying, failover and
# the circuit breaker. Needs bash, curl and jq. Override the endpoints with GATEWAY /
# FAKE_A. GATEWAY_CLI is the command that runs the gateway binary's CLI against the
# running stack's database; for `make run` use e.g.
#   GATEWAY_CLI="go run ./cmd/gateway" DATABASE_URL=... scripts/smoke.sh
set -euo pipefail

GATEWAY=${GATEWAY:-http://localhost:8080}
GATEWAY_CLI=${GATEWAY_CLI:-docker compose exec -T gateway /gateway}
FAKE_A=${FAKE_A:-http://localhost:8091}
# Must match breaker.cooldown in deploy/config.compose.yaml.
COOLDOWN_SECONDS=${COOLDOWN_SECONDS:-10}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"; curl -fsS -o /dev/null -X POST "$FAKE_A/control" -d "{\"mode\":\"ok\"}" || true' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# Unique per run so the script can be repeated against a database that keeps its data.
TEAM="smoke-$(date +%s)-$$"
# $GATEWAY_CLI is deliberately unquoted: it is a command plus arguments.
# shellcheck disable=SC2086
$GATEWAY_CLI teams create --name "$TEAM" --budget-usd 50 --rpm 600 --tpm 1000000 >/dev/null
# shellcheck disable=SC2086
KEY=$($GATEWAY_CLI keys create --team "$TEAM" --name smoke 2>/dev/null | grep -o 'lgw_[A-Za-z0-9_-]*' | head -1)
[ -n "$KEY" ] || fail "could not create an API key"
MAIN_KEY=$KEY

# chat ALIAS [stream]: leaves status in $status, headers in $tmp/h, body in $tmp/b.
chat() {
  local stream=${2:-false}
  status=$(curl -sS -N -D "$tmp/h" -o "$tmp/b" -w '%{http_code}' "$GATEWAY/v1/chat/completions" \
    -H "Authorization: Bearer $KEY" \
    -H 'Content-Type: application/json' \
    -d "{\"model\":\"$1\",\"stream\":$stream,\"messages\":[{\"role\":\"user\",\"content\":\"hello gateway\"}]}")
}

# header NAME: value of a response header from the last chat call.
header() { grep -i "^$1:" "$tmp/h" | tail -1 | cut -d: -f2- | tr -d ' \r'; }

expect() { # expect WHAT ACTUAL WANT
  [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"
}

control() { curl -fsS -o /dev/null -X POST "$FAKE_A/control" -d "{\"mode\":\"$1\"}"; }

curl -fsS "$GATEWAY/healthz" >/dev/null

echo "0. auth: readyz open, missing/bad key rejected"
expect readyz "$(curl -sS -o /dev/null -w '%{http_code}' "$GATEWAY/readyz")" 200
body='{"model":"default","messages":[{"role":"user","content":"hi"}]}'
expect "no key" "$(curl -sS -o "$tmp/b" -w '%{http_code}' "$GATEWAY/v1/chat/completions" -d "$body")" 401
jq -e '.error.code == "invalid_api_key"' "$tmp/b" >/dev/null
expect "malformed key" "$(curl -sS -o /dev/null -w '%{http_code}' "$GATEWAY/v1/chat/completions" -H 'Authorization: Bearer lgw_notarealkey' -d "$body")" 401
unknown="lgw_$(printf 'A%.0s' $(seq 1 43))"
expect "unknown key" "$(curl -sS -o /dev/null -w '%{http_code}' "$GATEWAY/v1/chat/completions" -H "Authorization: Bearer $unknown" -d "$body")" 401

echo "1. default, non-stream, served by fake-a"
chat default
expect status "$status" 200
jq -e '.choices[0].message.content | length > 0' "$tmp/b" >/dev/null
case "$(header X-Gateway-Provider)" in fake-a/*) ;; *) fail "provider $(header X-Gateway-Provider), want fake-a/*" ;; esac
expect attempts "$(header X-Gateway-Attempts)" 1

echo "2. fake-a failing: fails over to fake-b in 2 attempts"
control fail_500
chat default
expect status "$status" 200
case "$(header X-Gateway-Provider)" in fake-b/*) ;; *) fail "provider $(header X-Gateway-Provider), want fake-b/*" ;; esac
expect attempts "$(header X-Gateway-Attempts)" 2

echo "3. breaker opens after enough failures: fake-a is skipped"
for _ in 1 2 3; do chat default; expect status "$status" 200; done
chat default
expect status "$status" 200
case "$(header X-Gateway-Provider)" in fake-b/*) ;; *) fail "provider $(header X-Gateway-Provider), want fake-b/*" ;; esac
expect attempts "$(header X-Gateway-Attempts)" 1

echo "4. streaming fails over too"
control fail_500
chat default true
expect status "$status" 200
case "$(header X-Gateway-Provider)" in fake-b/*) ;; *) fail "provider $(header X-Gateway-Provider), want fake-b/*" ;; esac
grep -q '^data: \[DONE\]' "$tmp/b" || fail "stream did not end with [DONE]"

echo "5. fake-a recovers: after the cooldown a probe closes the breaker"
control ok
sleep $((COOLDOWN_SECONDS + 1))
chat default
expect status "$status" 200
case "$(header X-Gateway-Provider)" in fake-a/*) ;; *) fail "provider $(header X-Gateway-Provider), want fake-a/* after recovery" ;; esac

echo "6. broken alias has no fallback: 502"
chat broken
expect status "$status" 502
jq -e '.error.type == "upstream_error"' "$tmp/b" >/dev/null

echo "7. rate limits: x-ratelimit headers, then 429 with Retry-After after --rpm 3"
chat default
expect status "$status" 200
for h in x-ratelimit-limit-requests x-ratelimit-remaining-requests x-ratelimit-limit-tokens x-ratelimit-remaining-tokens; do
  [ -n "$(header $h)" ] || fail "missing $h header"
done
expect "limit-requests" "$(header x-ratelimit-limit-requests)" 600
LIMITED_TEAM="smoke-rl-$(date +%s)-$$"
# shellcheck disable=SC2086
$GATEWAY_CLI teams create --name "$LIMITED_TEAM" --budget-usd 50 --rpm 3 --tpm 1000000 >/dev/null
# shellcheck disable=SC2086
LIMITED_KEY=$($GATEWAY_CLI keys create --team "$LIMITED_TEAM" --name smoke 2>/dev/null | grep -o 'lgw_[A-Za-z0-9_-]*' | head -1)
[ -n "$LIMITED_KEY" ] || fail "could not create the rate-limited team's key"
KEY=$LIMITED_KEY
for i in 1 2 3; do
  chat default
  expect "request $i of 3" "$status" 200
done
chat default
expect "4th request" "$status" 429
jq -e '.error.type == "rate_limit_error" and .error.code == "rpm_exceeded"' "$tmp/b" >/dev/null || fail "bad 429 body: $(cat "$tmp/b")"
retry=$(header Retry-After)
case "$retry" in ''|*[!0-9]*) fail "Retry-After = '$retry', want whole seconds" ;; esac

echo "8. budget: a team with a tiny budget gets 402 budget_exceeded"
BROKE_TEAM="smoke-budget-$(date +%s)-$$"
# 0.0001 USD is the smallest budget the CLI accepts (4 decimals); the 4096-token default
# completion reservation alone costs far more than that at the compose prices.
# shellcheck disable=SC2086
$GATEWAY_CLI teams create --name "$BROKE_TEAM" --budget-usd 0.0001 --rpm 600 --tpm 1000000 >/dev/null
# shellcheck disable=SC2086
KEY=$($GATEWAY_CLI keys create --team "$BROKE_TEAM" --name smoke 2>/dev/null | grep -o 'lgw_[A-Za-z0-9_-]*' | head -1)
[ -n "$KEY" ] || fail "could not create the tiny-budget team's key"
chat default
expect "tiny budget" "$status" 402
jq -e '.error.type == "insufficient_quota" and .error.code == "budget_exceeded"' "$tmp/b" >/dev/null || fail "bad 402 body: $(cat "$tmp/b")"

echo "9. usage ledger: three requests add three rows and some spend"
KEY=$MAIN_KEY
usage_field() { # usage_field FIELD: value from `gateway usage` for the main team
  # shellcheck disable=SC2086
  $GATEWAY_CLI usage --team "$TEAM" | awk -v f="$1:" '$1 == f { print $2 }'
}
sleep 2 # let earlier events flush (ledger.flush_interval is 500ms in the compose config)
before=$(usage_field requests)
for _ in 1 2 3; do chat default; expect status "$status" 200; done
sleep 2
after=$(usage_field requests)
expect "usage_events rows added" "$((after - before))" 3
expect "spend recorded" "$([ "$(usage_field spend_usd)" != "0.000000" ] && echo yes || echo no)" yes

echo "smoke test passed"
