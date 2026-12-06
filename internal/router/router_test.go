package router

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/metrics"
	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

type streamItem struct {
	chunk *api.ChatChunk
	err   error
}

type stubStream struct {
	ctx    context.Context
	items  []streamItem
	stall  bool // wait for ctx instead of EOF once items run out
	mu     sync.Mutex
	closed bool
}

func (s *stubStream) Recv() (*api.ChatChunk, error) {
	if len(s.items) == 0 {
		if s.stall {
			<-s.ctx.Done()
			return nil, &provider.Error{Provider: "stub", Err: s.ctx.Err()}
		}
		return nil, io.EOF
	}
	it := s.items[0]
	s.items = s.items[1:]
	return it.chunk, it.err
}

func (s *stubStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *stubStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// stub is one provider with scripted behaviour. block makes calls wait for their context.
type stub struct {
	name    string
	err     error
	items   []streamItem // stream chunks after a successful open
	block   bool
	stall   bool // streams hang after their scripted items
	calls   int
	streams []*stubStream
	lastCtx context.Context
	mu      sync.Mutex
}

func (p *stub) Chat(ctx context.Context, _ string, _ *api.ChatRequest) (*api.ChatResponse, error) {
	p.mu.Lock()
	p.calls++
	p.lastCtx = ctx
	p.mu.Unlock()
	if p.block {
		<-ctx.Done()
		return nil, &provider.Error{Provider: p.name, Err: ctx.Err()}
	}
	if p.err != nil {
		return nil, p.err
	}
	return &api.ChatResponse{ID: p.name}, nil
}

func (p *stub) ChatStream(ctx context.Context, _ string, _ *api.ChatRequest) (provider.Stream, error) {
	p.mu.Lock()
	p.calls++
	p.lastCtx = ctx
	p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	st := &stubStream{ctx: ctx, stall: p.stall, items: append([]streamItem(nil), p.items...)}
	if p.block {
		bs := &blockingStream{stubStream: st}
		p.mu.Lock()
		p.streams = append(p.streams, st)
		p.mu.Unlock()
		return bs, nil
	}
	p.mu.Lock()
	p.streams = append(p.streams, st)
	p.mu.Unlock()
	return st, nil
}

type blockingStream struct{ *stubStream }

func (b *blockingStream) Recv() (*api.ChatChunk, error) {
	<-b.ctx.Done()
	return nil, &provider.Error{Provider: "stub", Err: b.ctx.Err()}
}

func httpErr(name string, code int) error {
	return &provider.Error{Provider: name, StatusCode: code, Message: "boom"}
}

func chunk(s string) *api.ChatChunk {
	return &api.ChatChunk{Choices: []api.ChunkChoice{{Delta: api.Delta{Content: s}}}}
}

type fixture struct {
	r     *Router
	a, b  *stub
	clock *fakeClock
}

func newFixture(t *testing.T, a, b *stub, fb time.Duration) *fixture {
	t.Helper()
	a.name, b.name = "a", "b"
	cfg := &config.Config{
		Models: map[string][]config.Target{"m": {
			{Provider: "a", Model: "ma", FirstByteTimeout: config.Duration(fb)},
			{Provider: "b", Model: "mb", FirstByteTimeout: config.Duration(fb)},
		}},
		Breaker: config.Breaker{FailureThreshold: 2, Cooldown: config.Duration(10 * time.Second)},
	}
	c := newClock()
	r := newWithClock(cfg, map[string]provider.Provider{"a": a, "b": b}, discard(), metrics.New(), c.Now)
	return &fixture{r: r, a: a, b: b, clock: c}
}

var req = &api.ChatRequest{Model: "m"}

func TestChatFailover(t *testing.T) {
	timeoutErr := &provider.Error{Provider: "a", Timeout: true}
	tests := []struct {
		name         string
		aErr         error
		wantBCalls   int
		wantAttempts int
		wantKind     Kind
		wantErr      bool
		wantSummary  string
	}{
		{"5xx fails over", httpErr("a", 503), 1, 2, 0, false, "a/ma:503,b/mb:ok"},
		{"network fails over", &provider.Error{Provider: "a", Err: errors.New("refused")}, 1, 2, 0, false, "a/ma:network,b/mb:ok"},
		{"timeout fails over", timeoutErr, 1, 2, 0, false, "a/ma:timeout,b/mb:ok"},
		{"401 fails over", httpErr("a", 401), 1, 2, 0, false, "a/ma:401,b/mb:ok"},
		{"429 fails over", httpErr("a", 429), 1, 2, 0, false, "a/ma:429,b/mb:ok"},
		{"400 stops", httpErr("a", 400), 0, 1, KindRejected, true, "a/ma:400"},
		{"404 stops", httpErr("a", 404), 0, 1, KindRejected, true, "a/ma:404"},
		{"first ok", nil, 0, 1, 0, false, "a/ma:ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, &stub{err: tt.aErr}, &stub{}, time.Second)
			resp, meta, err := f.r.Chat(context.Background(), "m", req)
			if f.b.calls != tt.wantBCalls {
				t.Fatalf("second target called %d times, want %d", f.b.calls, tt.wantBCalls)
			}
			if meta.Calls() != tt.wantAttempts || meta.Summary() != tt.wantSummary {
				t.Fatalf("meta = %d %q", meta.Calls(), meta.Summary())
			}
			if tt.wantErr {
				var fl *Failure
				if !errors.As(err, &fl) || fl.Kind != tt.wantKind {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || resp == nil {
				t.Fatalf("err = %v", err)
			}
			if meta.Answered.Provider != resp.ID {
				t.Fatalf("answered %q but response from %q", meta.Answered.Provider, resp.ID)
			}
		})
	}
}

func TestFirstByteTimeoutTriggersFailover(t *testing.T) {
	f := newFixture(t, &stub{block: true}, &stub{}, 20*time.Millisecond)
	resp, meta, err := f.r.Chat(context.Background(), "m", req)
	if err != nil || resp.ID != "b" {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if meta.Summary() != "a/ma:timeout,b/mb:ok" {
		t.Fatalf("summary = %q", meta.Summary())
	}
	var pe *provider.Error
	if !errors.As(meta.Attempts[0].Err, &pe) || !pe.Timeout {
		t.Fatalf("first attempt error = %v, want Timeout=true", meta.Attempts[0].Err)
	}
}

func TestStreamFirstChunkTimeoutTriggersFailover(t *testing.T) {
	f := newFixture(t, &stub{block: true}, &stub{items: []streamItem{{chunk: chunk("hi")}, {err: io.EOF}}}, 20*time.Millisecond)
	st, meta, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if meta.Summary() != "a/ma:timeout,b/mb:ok" || len(st.Head) == 0 {
		t.Fatalf("summary = %q head=%v", meta.Summary(), st.Head)
	}
	if !f.a.streams[0].isClosed() {
		t.Fatal("abandoned stream not closed")
	}
}

func roleChunk() *api.ChatChunk {
	return &api.ChatChunk{Choices: []api.ChunkChoice{{Delta: api.Delta{Role: api.RoleAssistant}}}}
}

func TestStreamRoleOnlyChunkIsNotACommitPoint(t *testing.T) {
	boom := httpErr("a", 529)
	tests := []struct {
		name        string
		a           *stub
		wantSummary string
		wantHead    int
	}{
		{"role then error fails over", &stub{items: []streamItem{{chunk: roleChunk()}, {err: boom}}}, "a/ma:529,b/mb:ok", 1},
		{"role then EOF fails over", &stub{items: []streamItem{{chunk: roleChunk()}, {err: io.EOF}}}, "a/ma:network,b/mb:ok", 1},
		{"role then content commits", &stub{items: []streamItem{{chunk: roleChunk()}, {chunk: chunk("hi")}, {err: io.EOF}}}, "a/ma:ok", 2},
		{"content first commits alone", &stub{items: []streamItem{{chunk: chunk("hi")}, {err: io.EOF}}}, "a/ma:ok", 1},
		{"role then usage commits", &stub{items: []streamItem{{chunk: roleChunk()}, {chunk: &api.ChatChunk{Usage: &api.Usage{TotalTokens: 1}}}}}, "a/ma:ok", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, tt.a, &stub{items: []streamItem{{chunk: roleChunk()}, {chunk: chunk("from b")}, {err: io.EOF}}}, time.Second)
			st, meta, err := f.r.ChatStream(context.Background(), "m", req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			if meta.Summary() != tt.wantSummary {
				t.Fatalf("summary = %q, want %q", meta.Summary(), tt.wantSummary)
			}
			if tt.wantSummary != "a/ma:ok" {
				if len(st.Head) != 2 || st.Head[1].Choices[0].Delta.Content != "from b" {
					t.Fatalf("head not from target b: %+v", st.Head)
				}
				if !f.a.streams[0].isClosed() {
					t.Fatal("abandoned stream not closed")
				}
				return
			}
			if len(st.Head) != tt.wantHead {
				t.Fatalf("head = %d chunks, want %d", len(st.Head), tt.wantHead)
			}
		})
	}
}

func TestStreamTimerCoversRolePreamble(t *testing.T) {
	// The role chunk arrives in time but the content never does: the first-byte timer
	// must still fire, because it only stops at the commit point.
	f := newFixture(t, &stub{items: []streamItem{{chunk: roleChunk()}}, stall: true},
		&stub{items: []streamItem{{chunk: chunk("ok")}, {err: io.EOF}}}, 50*time.Millisecond)
	st, meta, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if meta.Summary() != "a/ma:timeout,b/mb:ok" {
		t.Fatalf("summary = %q", meta.Summary())
	}
}

func TestTimerStoppedAfterFirstByte(t *testing.T) {
	f := newFixture(t, &stub{items: []streamItem{{chunk: chunk("a")}, {chunk: chunk("b")}, {err: io.EOF}}}, &stub{}, 20*time.Millisecond)
	st, _, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	time.Sleep(40 * time.Millisecond) // well past the first-byte timeout
	if f.a.lastCtx.Err() != nil {
		t.Fatalf("stream context cancelled after first byte: %v", f.a.lastCtx.Err())
	}
	if c, err := st.Recv(); err != nil || c == nil {
		t.Fatalf("Recv = %v, %v", c, err)
	}
	_ = st.Close()
	if f.a.lastCtx.Err() == nil {
		t.Fatal("Close did not release the attempt context")
	}
}

func TestStreamFailover(t *testing.T) {
	tests := []struct {
		name        string
		a           *stub
		wantSummary string
	}{
		{"open fails", &stub{err: httpErr("a", 503)}, "a/ma:503,b/mb:ok"},
		{"fails on first recv", &stub{items: []streamItem{{err: httpErr("a", 500)}}}, "a/ma:500,b/mb:ok"},
		{"empty stream", &stub{items: []streamItem{{err: io.EOF}}}, "a/ma:network,b/mb:ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, tt.a, &stub{items: []streamItem{{chunk: chunk("x")}, {err: io.EOF}}}, time.Second)
			st, meta, err := f.r.ChatStream(context.Background(), "m", req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			if meta.Summary() != tt.wantSummary || meta.Calls() != 2 {
				t.Fatalf("summary = %q", meta.Summary())
			}
			for _, s := range f.a.streams {
				if !s.isClosed() {
					t.Fatal("abandoned stream not closed")
				}
			}
		})
	}
}

func TestStreamErrorAfterFirstChunkNotRetried(t *testing.T) {
	f := newFixture(t, &stub{items: []streamItem{{chunk: chunk("a")}, {err: httpErr("a", 500)}}}, &stub{}, time.Second)
	st, meta, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.Recv(); err == nil {
		t.Fatal("expected mid-stream error to surface to the caller")
	}
	if f.b.calls != 0 || meta.Calls() != 1 {
		t.Fatalf("failed over after the first chunk: b calls=%d", f.b.calls)
	}
}

func TestStreamNonRetryableClosesStream(t *testing.T) {
	f := newFixture(t, &stub{items: []streamItem{{err: httpErr("a", 400)}}}, &stub{}, time.Second)
	_, _, err := f.r.ChatStream(context.Background(), "m", req)
	var fl *Failure
	if !errors.As(err, &fl) || fl.Kind != KindRejected || f.b.calls != 0 || !f.a.streams[0].isClosed() {
		t.Fatalf("err=%v bcalls=%d", err, f.b.calls)
	}
}

func TestBreakerSkipsAndFinalErrors(t *testing.T) {
	t.Run("open breaker is skipped and not counted as an attempt", func(t *testing.T) {
		f := newFixture(t, &stub{err: httpErr("a", 500)}, &stub{}, time.Second)
		for range 2 { // threshold is 2
			if _, _, err := f.r.Chat(context.Background(), "m", req); err != nil {
				t.Fatal(err)
			}
		}
		if s, _ := f.r.BreakerState("a"); s != StateOpen {
			t.Fatalf("breaker a = %v", s)
		}
		before := f.a.calls
		_, meta, err := f.r.Chat(context.Background(), "m", req)
		if err != nil || f.a.calls != before {
			t.Fatalf("open provider was called (err %v)", err)
		}
		if meta.Calls() != 1 || meta.Summary() != "a/ma:skipped_open,b/mb:ok" {
			t.Fatalf("meta = %d %q", meta.Calls(), meta.Summary())
		}
		// After the cooldown a single probe goes to a, and its success closes the breaker.
		f.a.err = nil
		f.clock.Advance(10 * time.Second)
		resp, _, err := f.r.Chat(context.Background(), "m", req)
		if err != nil || resp.ID != "a" {
			t.Fatalf("probe: resp=%v err=%v", resp, err)
		}
		if s, _ := f.r.BreakerState("a"); s != StateClosed {
			t.Fatalf("breaker a = %v after probe success", s)
		}
	})

	t.Run("all open gives unavailable", func(t *testing.T) {
		f := newFixture(t, &stub{err: httpErr("a", 500)}, &stub{err: httpErr("b", 500)}, time.Second)
		for range 2 {
			_, _, _ = f.r.Chat(context.Background(), "m", req)
		}
		_, meta, err := f.r.Chat(context.Background(), "m", req)
		var fl *Failure
		if !errors.As(err, &fl) || fl.Kind != KindUnavailable || meta.Calls() != 0 {
			t.Fatalf("err = %v calls = %d", err, meta.Calls())
		}
	})

	t.Run("all timeouts gives timeout kind", func(t *testing.T) {
		f := newFixture(t, &stub{block: true}, &stub{block: true}, 10*time.Millisecond)
		_, meta, err := f.r.Chat(context.Background(), "m", req)
		var fl *Failure
		if !errors.As(err, &fl) || fl.Kind != KindTimeout || meta.Calls() != 2 {
			t.Fatalf("err = %v calls = %d", err, meta.Calls())
		}
	})

	t.Run("mixed failures give upstream kind", func(t *testing.T) {
		f := newFixture(t, &stub{block: true}, &stub{err: httpErr("b", 502)}, 10*time.Millisecond)
		_, _, err := f.r.Chat(context.Background(), "m", req)
		var fl *Failure
		if !errors.As(err, &fl) || fl.Kind != KindUpstream {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("client errors never open the breaker", func(t *testing.T) {
		f := newFixture(t, &stub{err: httpErr("a", 400)}, &stub{}, time.Second)
		for range 5 {
			_, _, _ = f.r.Chat(context.Background(), "m", req)
		}
		if s, _ := f.r.BreakerState("a"); s != StateClosed {
			t.Fatalf("breaker a = %v", s)
		}
	})
}

func TestClientCancellation(t *testing.T) {
	f := newFixture(t, &stub{block: true}, &stub{}, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	_, meta, err := f.r.Chat(ctx, "m", req)
	var fl *Failure
	if !errors.As(err, &fl) || fl.Kind != KindCanceled {
		t.Fatalf("err = %v", err)
	}
	if f.b.calls != 0 {
		t.Fatal("failed over after the client went away")
	}
	if meta.Summary() != "a/ma:canceled" {
		t.Fatalf("summary = %q", meta.Summary())
	}
	// Even with a threshold of 2, cancellations must not count.
	for range 3 {
		c, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, _ = f.r.Chat(c, "m", req)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel2)
	_, _, _ = f.r.Chat(ctx2, "m", req)
	if s, _ := f.r.BreakerState("a"); s != StateClosed {
		t.Fatalf("breaker a = %v after client cancellations", s)
	}
}

func TestRequestDeadlineStopsFailover(t *testing.T) {
	f := newFixture(t, &stub{block: true}, &stub{}, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _, err := f.r.Chat(ctx, "m", req)
	var fl *Failure
	if !errors.As(err, &fl) || fl.Kind != KindTimeout || f.b.calls != 0 {
		t.Fatalf("err = %v, b calls = %d", err, f.b.calls)
	}
	if s, _ := f.r.BreakerState("a"); s != StateClosed {
		t.Fatalf("breaker a = %v", s)
	}
}

func TestUnknownAlias(t *testing.T) {
	f := newFixture(t, &stub{}, &stub{}, time.Second)
	_, _, err := f.r.Chat(context.Background(), "nope", req)
	if !errors.Is(err, ErrUnknownAlias) {
		t.Fatalf("err = %v", err)
	}
}

// drain mimics the handler: read to the end, and report a mid-stream error as Fail.
func drain(t *testing.T, st *Stream) {
	t.Helper()
	for {
		_, err := st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			st.Fail()
			break
		}
	}
	_ = st.Close()
}

func TestStreamCutAfterFirstChunkOpensBreaker(t *testing.T) {
	cut := &stub{items: []streamItem{{chunk: chunk("a")}, {err: httpErr("a", 500)}}}
	f := newFixture(t, cut, &stub{items: []streamItem{{chunk: chunk("x")}, {err: io.EOF}}}, time.Second)
	// Threshold is 2. Each stream gets its first chunk (which used to reset the count)
	// and then dies; only the mid-stream failures can open the breaker.
	for i := 0; i < 2; i++ {
		if s, _ := f.r.BreakerState("a"); s != StateClosed {
			t.Fatalf("breaker %v before stream %d", s, i)
		}
		st, meta, err := f.r.ChatStream(context.Background(), "m", req)
		if err != nil || meta.Answered.Provider != "a" {
			t.Fatalf("stream %d: %v %+v", i, err, meta)
		}
		drain(t, st)
	}
	if s, _ := f.r.BreakerState("a"); s != StateOpen {
		t.Fatalf("breaker = %v after 2 truncated streams, want open", s)
	}
	_, meta, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil || meta.Answered.Provider != "b" || meta.Summary() != "a/ma:skipped_open,b/mb:ok" {
		t.Fatalf("after open: %v %q", err, meta.Summary())
	}
}

func TestCompletedStreamsKeepBreakerClosed(t *testing.T) {
	f := newFixture(t, &stub{items: []streamItem{{chunk: chunk("a")}, {err: io.EOF}}}, &stub{}, time.Second)
	f.r.breakers["a"].Failure() // one short of the threshold
	st, _, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, st)
	f.r.breakers["a"].Failure() // would open if the clean stream had not reset the count
	if s, _ := f.r.BreakerState("a"); s != StateClosed {
		t.Fatalf("breaker = %v, want closed", s)
	}
}

func TestAbandonedStreamReleasesHalfOpenProbe(t *testing.T) {
	f := newFixture(t, &stub{items: []streamItem{{chunk: chunk("a")}, {chunk: chunk("b")}}}, &stub{}, time.Second)
	br := f.r.breakers["a"]
	br.Failure()
	br.Failure()
	f.clock.Advance(11 * time.Second)
	st, _, err := f.r.ChatStream(context.Background(), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := f.r.BreakerState("a"); s != StateHalfOpen {
		t.Fatalf("breaker = %v, want half-open while the probe streams", s)
	}
	_ = st.Close() // client left before the end: neither success nor failure
	if !br.Allow() {
		t.Fatal("probe slot still taken after Close")
	}
}
