package auth

import (
	"sync"
	"time"
)

const (
	hitTTL      = 30 * time.Second
	negativeTTL = 5 * time.Second
	maxEntries  = 10_000
)

type entry struct {
	p       Principal
	found   bool
	expires time.Time
}

// cache maps sha256(key) to a lookup result. Revocation therefore takes effect within
// hitTTL (30s) on every gateway instance; that bound is deliberate, it is what lets
// known keys keep working while Postgres is down. Unknown keys are cached for the much
// shorter negativeTTL so a client hammering a bad key does not hammer Postgres.
type cache struct {
	mu  sync.Mutex
	m   map[[32]byte]entry
	now func() time.Time
}

func newCache(now func() time.Time) *cache {
	return &cache{m: make(map[[32]byte]entry), now: now}
}

func (c *cache) get(h [32]byte) (e entry, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok = c.m[h]
	if !ok {
		return entry{}, false
	}
	if !c.now().Before(e.expires) {
		delete(c.m, h)
		return entry{}, false
	}
	return e, true
}

func (c *cache) put(h [32]byte, p Principal, found bool) {
	ttl := negativeTTL
	if found {
		ttl = hitTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= maxEntries {
		// Drop everything instead of tracking LRU order: the cache is only an
		// optimisation, a flush costs one Postgres lookup per active key, and it also
		// bounds memory against a flood of random bad keys.
		clear(c.m)
	}
	c.m[h] = entry{p: p, found: found, expires: c.now().Add(ttl)}
}
