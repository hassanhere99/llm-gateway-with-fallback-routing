// Package auth generates and verifies gateway API keys and authenticates /v1 requests.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

const (
	keyPrefix = "lgw_"
	// PrefixLen is the length of the human-visible key prefix, including "lgw_". It is
	// stored in the database and used in logs; it is not a secret (8 random chars).
	PrefixLen = 12
)

// GenerateKey returns a new random API key and its display prefix. The full key is
// "lgw_" + base64url(32 random bytes); only its Hash is ever stored.
func GenerateKey() (key, prefix string) {
	var b [32]byte
	// crypto/rand.Read never returns an error on supported platforms (Go 1.24+).
	_, _ = rand.Read(b[:])
	key = keyPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return key, key[:PrefixLen]
}

// Hash returns sha256(key). A slow hash is unnecessary: keys are 256-bit random secrets,
// so there is nothing to brute-force.
func Hash(key string) [32]byte { return sha256.Sum256([]byte(key)) }

// ParseBearer extracts the key from an Authorization header value. ok is false for a
// missing header, a wrong scheme or a value that cannot be a gateway key.
func ParseBearer(header string) (key string, ok bool) {
	scheme, rest, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	key = strings.TrimSpace(rest)
	// 4 + 43 chars: cheap shape check so garbage never reaches the cache or Postgres.
	if !strings.HasPrefix(key, keyPrefix) || len(key) != len(keyPrefix)+43 || strings.ContainsAny(key, " \t") {
		return "", false
	}
	return key, true
}

// Principal is the authenticated caller. Money is micro-USD in an int64 (never float64);
// the store converts numeric(12,4) in SQL.
type Principal struct {
	TeamID                string
	TeamName              string
	KeyID                 string
	KeyPrefix             string
	MonthlyBudgetMicroUSD int64
	RPMLimit              int
	TPMLimit              int
}
