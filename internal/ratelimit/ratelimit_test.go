package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
)

// testRedis is a miniredis whose script clock (TIME) and key TTLs move together.
type testRedis struct {
	*miniredis.Miniredis
	now time.Time
}

func newTestLimiter(t *testing.T) (*Limiter, *testRedis) {
	t.Helper()
	mr := &testRedis{Miniredis: miniredis.RunT(t), now: time.Now()}
	mr.SetTime(mr.now)
	l, err := New(context.Background(), "redis://"+mr.Addr()+"/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, mr
}

func advance(mr *testRedis, d time.Duration) {
	mr.now = mr.now.Add(d)
	mr.SetTime(mr.now)
	mr.FastForward(d)
}

func allow(t *testing.T, l *Limiter, team string, rpm, tpm, cost int) Result {
	t.Helper()
	r, err := l.Allow(context.Background(), team, rpm, tpm, cost)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAllowConsumesBothBuckets(t *testing.T) {
	l, _ := newTestLimiter(t)
	r := allow(t, l, "t1", 10, 1000, 100)
	if !r.Allowed || r.RPMRemaining != 9 || r.TPMRemaining != 900 {
		t.Fatalf("result = %+v", r)
	}
	r = allow(t, l, "t1", 10, 1000, 100)
	if !r.Allowed || r.RPMRemaining != 8 || r.TPMRemaining != 800 {
		t.Fatalf("second result = %+v", r)
	}
}

func TestRPMExhausted(t *testing.T) {
	l, _ := newTestLimiter(t)
	for range 3 {
		if r := allow(t, l, "t1", 3, 1000, 1); !r.Allowed {
			t.Fatalf("rejected early: %+v", r)
		}
	}
	r := allow(t, l, "t1", 3, 1000, 1)
	if r.Allowed || r.Reason != ReasonRPM {
		t.Fatalf("result = %+v", r)
	}
	// 3 rpm refills one token every 20s.
	if r.RetryAfter < 19*time.Second || r.RetryAfter > 20*time.Second {
		t.Fatalf("RetryAfter = %v, want about 20s", r.RetryAfter)
	}
}

func TestTPMRejectionConsumesNothing(t *testing.T) {
	l, _ := newTestLimiter(t)
	if r := allow(t, l, "t1", 10, 1000, 900); !r.Allowed {
		t.Fatalf("%+v", r)
	}
	r := allow(t, l, "t1", 10, 1000, 500)
	if r.Allowed || r.Reason != ReasonTPM {
		t.Fatalf("result = %+v", r)
	}
	// Need 400 more tokens at 1000/min: 24s.
	if r.RetryAfter < 23*time.Second || r.RetryAfter > 24*time.Second {
		t.Fatalf("RetryAfter = %v, want about 24s", r.RetryAfter)
	}
	// The rejected request must not have used an RPM token or any TPM tokens.
	r = allow(t, l, "t1", 10, 1000, 100)
	if !r.Allowed || r.RPMRemaining != 8 || r.TPMRemaining != 0 {
		t.Fatalf("after rejection = %+v (rpm should be 8: only 2 requests were allowed)", r)
	}
}

func TestBothShortReportsLongerWait(t *testing.T) {
	l, _ := newTestLimiter(t)
	allow(t, l, "t1", 1, 1000, 900)
	r := allow(t, l, "t1", 1, 1000, 500)
	if r.Reason != ReasonRPM || r.RetryAfter < 59*time.Second {
		t.Fatalf("result = %+v, want RPM with ~60s", r)
	}
}

func TestRefillOverTime(t *testing.T) {
	l, mr := newTestLimiter(t)
	for range 6 {
		allow(t, l, "t1", 6, 6000, 1000)
	}
	if r := allow(t, l, "t1", 6, 6000, 1000); r.Allowed {
		t.Fatalf("should be empty: %+v", r)
	}
	advance(mr, 10*time.Second) // 6 rpm = 1 request per 10s, 1000 tokens per 10s
	r := allow(t, l, "t1", 6, 6000, 1000)
	if !r.Allowed {
		t.Fatalf("not refilled: %+v", r)
	}
	if r := allow(t, l, "t1", 6, 6000, 1000); r.Allowed {
		t.Fatalf("refilled more than elapsed time allows: %+v", r)
	}
	advance(mr, 10*time.Minute)
	r = allow(t, l, "t1", 6, 6000, 1000)
	if !r.Allowed || r.RPMRemaining != 5 {
		t.Fatalf("refill must cap at the limit: %+v", r)
	}
}

func TestTooLargeIsDistinct(t *testing.T) {
	l, _ := newTestLimiter(t)
	r := allow(t, l, "t1", 10, 1000, 1001)
	if r.Allowed || r.Reason != ReasonTooLarge || r.RetryAfter != 0 {
		t.Fatalf("result = %+v", r)
	}
	// Exactly the capacity is fine.
	if r := allow(t, l, "t1", 10, 1000, 1000); !r.Allowed {
		t.Fatalf("%+v", r)
	}
}

func TestZeroLimitBlocks(t *testing.T) {
	l, _ := newTestLimiter(t)
	for _, tc := range [][2]int{{0, 1000}, {10, 0}} {
		r := allow(t, l, "t1", tc[0], tc[1], 1)
		if r.Allowed || r.Reason != ReasonBlocked {
			t.Fatalf("limits %v: %+v", tc, r)
		}
	}
}

func TestDebitFloorsAtMinusLimit(t *testing.T) {
	l, mr := newTestLimiter(t)
	ctx := context.Background()
	if err := l.Debit(ctx, "t1", 1000, 400); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(tpmKey("t1"), "tokens"); got != "600" {
		t.Fatalf("tokens = %q, want 600", got)
	}
	if err := l.Debit(ctx, "t1", 1000, 1_000_000); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(tpmKey("t1"), "tokens"); got != "-1000" {
		t.Fatalf("tokens = %q, want floor -1000", got)
	}
	// In debt: even a tiny request waits, then succeeds once refilled.
	r := allow(t, l, "t1", 10, 1000, 10)
	if r.Allowed || r.Reason != ReasonTPM || r.RetryAfter < 60*time.Second {
		t.Fatalf("result = %+v", r)
	}
	advance(mr, 61*time.Second)
	if r := allow(t, l, "t1", 10, 1000, 10); !r.Allowed {
		t.Fatalf("not recovered after a minute: %+v", r)
	}
}

func TestDebitNoopForZero(t *testing.T) {
	l, mr := newTestLimiter(t)
	if err := l.Debit(context.Background(), "t1", 1000, 0); err != nil {
		t.Fatal(err)
	}
	if mr.Exists(tpmKey("t1")) {
		t.Fatal("zero debit created a key")
	}
}

func TestKeysExpire(t *testing.T) {
	l, mr := newTestLimiter(t)
	allow(t, l, "t1", 10, 1000, 1)
	for _, k := range []string{rpmKey("t1"), tpmKey("t1")} {
		if ttl := mr.TTL(k); ttl < time.Minute || ttl > 130*time.Second {
			t.Fatalf("ttl(%s) = %v", k, ttl)
		}
	}
	if err := l.Debit(context.Background(), "t2", 1000, 5); err != nil {
		t.Fatal(err)
	}
	if mr.TTL(tpmKey("t2")) <= 0 {
		t.Fatal("debit key has no TTL")
	}
	advance(mr, 130*time.Second)
	if mr.Exists(rpmKey("t1")) || mr.Exists(tpmKey("t1")) {
		t.Fatal("idle keys not expired")
	}
}

func TestNewFailsFast(t *testing.T) {
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("empty url accepted")
	}
	if _, err := New(context.Background(), "redis://127.0.0.1:1/0"); err == nil {
		t.Fatal("unreachable redis accepted")
	}
}

func TestEstimatePromptTokens(t *testing.T) {
	req := &api.ChatRequest{Messages: []api.Message{
		{Role: "system", Content: "12345"}, // 5 bytes
		{Role: "user", Content: "123"},     // 3 bytes
	}}
	// ceil(8/4) + 4*2
	if got := EstimatePromptTokens(req); got != 10 {
		t.Fatalf("got %d, want 10", got)
	}
	if got := EstimateCompletionTokens(9); got != 3 {
		t.Fatalf("got %d, want 3", got)
	}
}
