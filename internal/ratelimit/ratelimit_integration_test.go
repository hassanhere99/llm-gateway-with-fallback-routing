//go:build integration

package ratelimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/redisx"
)

func TestConcurrentAllowIsAtomic(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	ctx := context.Background()
	rdb, err := redisx.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	l := New(rdb)

	// A random team ID is this test's key prefix, so reruns and parallel tests never share state.
	var b [8]byte
	_, _ = rand.Read(b[:])
	team := "itest-" + hex.EncodeToString(b[:])
	t.Cleanup(func() { l.rdb.Del(context.Background(), rpmKey(team), tpmKey(team)) })

	const limit, workers = 10, 50
	var allowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// 1 rpm per 6s refill: no meaningful refill happens during the test.
			r, err := l.Allow(ctx, team, limit, 1_000_000, 1)
			if err != nil {
				errs <- err
				return
			}
			if r.Allowed {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := allowed.Load(); got != limit {
		t.Fatalf("allowed = %d, want exactly %d", got, limit)
	}
}
