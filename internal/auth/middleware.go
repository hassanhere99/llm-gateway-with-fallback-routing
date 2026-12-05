package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
)

// ErrUnknownKey is what a Lookup returns for a key that does not exist or is revoked.
var ErrUnknownKey = errors.New("auth: unknown key")

// Lookup resolves a key hash to its principal. Any error other than ErrUnknownKey means
// the backing store could not answer.
type Lookup func(ctx context.Context, hash [32]byte) (Principal, error)

type ctxKey struct{}

// PrincipalFrom returns the principal stored by the middleware.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// WithPrincipal returns ctx carrying p, as the middleware does after authenticating.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// Authenticator validates bearer keys against a Lookup through a TTL cache.
type Authenticator struct {
	lookup Lookup
	cache  *cache
	log    *slog.Logger
}

// New returns an Authenticator. now is injectable for tests; nil means time.Now.
func New(lookup Lookup, log *slog.Logger, now func() time.Time) *Authenticator {
	if now == nil {
		now = time.Now
	}
	return &Authenticator{lookup: lookup, cache: newCache(now), log: log}
}

const (
	typeAuth    = "authentication_error"
	lookupLimit = 2 * time.Second
)

// Middleware rejects requests without a valid key and stores the Principal in the
// request context. Apply it to /v1/* routes only.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := ParseBearer(r.Header.Get("Authorization"))
		if !ok {
			api.WriteError(w, http.StatusUnauthorized, typeAuth, "invalid_api_key",
				"missing or malformed API key; send 'Authorization: Bearer <key>'")
			return
		}
		p, err := a.resolve(r.Context(), Hash(key))
		switch {
		case err == nil:
		case errors.Is(err, ErrUnknownKey):
			api.WriteError(w, http.StatusUnauthorized, typeAuth, "invalid_api_key", "invalid or revoked API key")
			return
		default:
			a.log.ErrorContext(r.Context(), "auth lookup failed", "error", err,
				"request_id", w.Header().Get("X-Request-ID"))
			api.WriteError(w, http.StatusServiceUnavailable, "server_error", "auth_unavailable",
				"authentication is temporarily unavailable")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

func (a *Authenticator) resolve(ctx context.Context, h [32]byte) (Principal, error) {
	if e, ok := a.cache.get(h); ok {
		if !e.found {
			return Principal{}, ErrUnknownKey
		}
		return e.p, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	p, err := a.lookup(ctx, h)
	switch {
	case err == nil:
		a.cache.put(h, p, true)
		return p, nil
	case errors.Is(err, ErrUnknownKey):
		a.cache.put(h, Principal{}, false)
		return Principal{}, ErrUnknownKey
	default:
		// Errors are never cached: the next request retries Postgres.
		return Principal{}, err
	}
}
