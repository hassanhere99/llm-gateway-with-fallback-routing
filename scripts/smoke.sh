#!/usr/bin/env bash
# End-to-end smoke test for the compose stack (`make up`): proxying, failover and the
# circuit breaker. Needs bash, curl and jq. Override the endpoints with GATEWAY / FAKE_A.
set -euo pipefail

GATEWAY=${GATEWAY:-http://localhost:8080}
FAKE_A=${FAKE_A:-http://localhost:8091}
# Must match breaker.cooldown in deploy/config.compose.yaml.
COOLDOWN_SECONDS=${COOLDOWN_SECONDS:-10}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"; curl -fsS -o /dev/null -X POST "$FAKE_A/control" -d "{\"mode\":\"ok\"}" || true' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# chat ALIAS [stream]: leaves status in $status, headers in $tmp/h, body in $tmp/b.
chat() {
  local stream=${2:-false}
  status=$(curl -sS -N -D "$tmp/h" -o "$tmp/b" -w '%{http_code}' "$GATEWAY/v1/chat/completions" \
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

echo "smoke test passed"
