package budget

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

type fakeSink struct {
	mu      sync.Mutex
	batches [][]Event
	calls   int
	failN   int           // the first failN calls return an error
	block   chan struct{} // when set, calls wait on it (or ctx)
	wrote   chan struct{} // receives after each successful call, when set
}

func (f *fakeSink) InsertUsageEvents(ctx context.Context, evs []Event) error {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.calls++
	if f.calls <= f.failN {
		f.mu.Unlock()
		return errors.New("postgres down")
	}
	f.batches = append(f.batches, append([]Event(nil), evs...))
	f.mu.Unlock()
	if f.wrote != nil {
		f.wrote <- struct{}{}
	}
	return nil
}

func (f *fakeSink) snapshot() (batches [][]Event, total int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.batches {
		total += len(b)
	}
	return append([][]Event(nil), f.batches...), total
}

func testWriter(sink Sink, cfg config.Ledger) *Writer {
	return newWriter(sink, cfg, time.Millisecond, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
}

func cfgOf(batch int, interval time.Duration, buffer int) config.Ledger {
	return config.Ledger{BatchSize: batch, FlushInterval: config.Duration(interval), Buffer: buffer}
}

func TestFlushesWhenBatchIsFull(t *testing.T) {
	sink := &fakeSink{wrote: make(chan struct{}, 10)}
	w := testWriter(sink, cfgOf(3, time.Hour, 100))
	defer func() { _ = w.Close(context.Background()) }()
	for i := range 7 {
		w.Record(Event{RequestID: string(rune('a' + i))})
	}
	for range 2 {
		select {
		case <-sink.wrote:
		case <-time.After(2 * time.Second):
			t.Fatal("batch was not flushed by size")
		}
	}
	batches, total := sink.snapshot()
	if total != 6 || len(batches[0]) != 3 || len(batches[1]) != 3 {
		t.Fatalf("batches = %v; want two of 3 and the 7th still waiting", batches)
	}
	if batches[0][0].RequestID != "a" || batches[1][2].RequestID != "f" {
		t.Fatal("events were reordered")
	}
}

func TestFlushesOnInterval(t *testing.T) {
	sink := &fakeSink{wrote: make(chan struct{}, 10)}
	w := testWriter(sink, cfgOf(100, 20*time.Millisecond, 100))
	defer func() { _ = w.Close(context.Background()) }()
	w.Record(Event{RequestID: "x"})
	select {
	case <-sink.wrote:
	case <-time.After(2 * time.Second):
		t.Fatal("event was not flushed by the interval")
	}
	if _, total := sink.snapshot(); total != 1 {
		t.Fatalf("total = %d", total)
	}
}

func TestRecordDropsInsteadOfBlockingWhenFull(t *testing.T) {
	sink := &fakeSink{block: make(chan struct{})}
	// batch 1 so the goroutine takes one event and then sits in the blocked write.
	w := testWriter(sink, cfgOf(1, time.Hour, 2))
	w.Record(Event{})
	deadline := time.Now().Add(2 * time.Second)
	for len(w.ch) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() {
		for range 10 {
			w.Record(Event{})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Record blocked on a full buffer")
	}
	if got := w.Dropped(); got != 8 {
		t.Fatalf("dropped = %d, want 8 (10 recorded, buffer of 2)", got)
	}
	close(sink.block)
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, total := sink.snapshot(); total != 3 {
		t.Fatalf("written = %d, want the 3 that fit", total)
	}
}

func TestRetriesOnceThenSucceeds(t *testing.T) {
	sink := &fakeSink{failN: 1}
	w := testWriter(sink, cfgOf(100, time.Hour, 100))
	w.Record(Event{})
	w.Record(Event{})
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, total := sink.snapshot(); total != 2 || sink.calls != 2 || w.Dropped() != 0 {
		t.Fatalf("total %d calls %d dropped %d", total, sink.calls, w.Dropped())
	}
}

func TestDropsBatchAfterOneRetryAndKeepsGoing(t *testing.T) {
	sink := &fakeSink{failN: 2}
	w := testWriter(sink, cfgOf(2, time.Hour, 100))
	for range 2 {
		w.Record(Event{RequestID: "doomed"})
	}
	for range 2 {
		w.Record(Event{RequestID: "fine"})
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	batches, total := sink.snapshot()
	if w.Dropped() != 2 || total != 2 || batches[0][0].RequestID != "fine" {
		t.Fatalf("dropped %d, written %v", w.Dropped(), batches)
	}
	if sink.calls != 3 {
		t.Fatalf("calls = %d, want exactly one retry", sink.calls)
	}
}

func TestCloseFlushesRemaining(t *testing.T) {
	sink := &fakeSink{}
	w := testWriter(sink, cfgOf(1000, time.Hour, 100))
	for range 25 {
		w.Record(Event{})
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, total := sink.snapshot(); total != 25 {
		t.Fatalf("total = %d, want 25", total)
	}
}

func TestRecordAfterCloseDropsAndCloseIsIdempotent(t *testing.T) {
	sink := &fakeSink{}
	w := testWriter(sink, cfgOf(10, time.Hour, 10))
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Record(Event{}) // must not panic on the closed channel
	if w.Dropped() != 1 {
		t.Fatalf("dropped = %d", w.Dropped())
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCloseRespectsContext(t *testing.T) {
	sink := &fakeSink{block: make(chan struct{})} // never unblocked: Postgres hangs
	w := testWriter(sink, cfgOf(1000, time.Hour, 100))
	for range 5 {
		w.Record(Event{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := w.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("Close did not return promptly")
	}
	if w.Dropped() != 5 {
		t.Fatalf("dropped = %d, want the 5 unwritten events counted", w.Dropped())
	}
}

func TestConcurrentRecordAndClose(t *testing.T) {
	sink := &fakeSink{}
	w := testWriter(sink, cfgOf(10, time.Millisecond, 1000))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				w.Record(Event{})
			}
		}()
	}
	time.Sleep(2 * time.Millisecond)
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if _, total := sink.snapshot(); int64(total)+w.Dropped() != 1600 {
		t.Fatalf("written %d + dropped %d != 1600", total, w.Dropped())
	}
}
