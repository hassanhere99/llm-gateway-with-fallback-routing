package budget

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

// Event is one row of usage_events. Cost is micro-USD; the sink converts it to the
// numeric column exactly.
type Event struct {
	At               time.Time
	RequestID        string
	TeamID           string
	KeyID            string
	Alias            string
	Provider         string // empty when no provider answered
	ProviderModel    string
	PromptTokens     int
	CompletionTokens int
	CostMicro        int64
	StatusCode       int
	Attempts         int
	LatencyMS        int
}

// Sink persists a batch of events; it is implemented by store.Store.
type Sink interface {
	InsertUsageEvents(ctx context.Context, events []Event) error
}

const (
	writeTimeout = 10 * time.Second
	retryBackoff = 500 * time.Millisecond
	warnInterval = 10 * time.Second
)

// Writer buffers usage events and writes them to a Sink in batches from one goroutine.
// Request handlers never wait on it: if Postgres is slow or down the buffer fills and
// events are dropped (and counted) rather than blocking requests or growing memory.
type Writer struct {
	sink    Sink
	cfg     config.Ledger
	log     *slog.Logger
	backoff time.Duration

	mu     sync.RWMutex // guards closed; held shared by Record, exclusively by Close
	closed bool
	ch     chan Event

	ctx    context.Context // cancelled when Close gives up, to abort a stuck write
	cancel context.CancelFunc
	done   chan struct{}

	dropped  atomic.Int64
	lastWarn atomic.Int64 // unix nanos of the last buffer-full warning
}

// NewWriter starts the writer goroutine. Call Close to stop it.
func NewWriter(sink Sink, cfg config.Ledger, log *slog.Logger) *Writer {
	return newWriter(sink, cfg, retryBackoff, log)
}

func newWriter(sink Sink, cfg config.Ledger, backoff time.Duration, log *slog.Logger) *Writer {
	w := &Writer{sink: sink, cfg: cfg, log: log, backoff: backoff, ch: make(chan Event, cfg.Buffer), done: make(chan struct{})}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	go w.run()
	return w
}

// Dropped is the number of events lost to a full buffer, a failed write or a Close that
// ran out of time.
func (w *Writer) Dropped() int64 { return w.dropped.Load() }

// Record queues an event without blocking.
func (w *Writer) Record(ev Event) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.closed {
		select {
		case w.ch <- ev:
			return
		default:
		}
	}
	w.dropped.Add(1)
	// One line per interval: a Postgres outage would otherwise log once per request.
	now := time.Now().UnixNano()
	if last := w.lastWarn.Load(); now-last >= int64(warnInterval) && w.lastWarn.CompareAndSwap(last, now) {
		w.log.Warn("usage ledger buffer full or closed; dropping events", "dropped_total", w.dropped.Load())
	}
}

// Close stops accepting events, writes what is buffered and returns when that is done
// or ctx expires (then the rest is dropped and ctx's error returned). It is safe to call
// more than once.
func (w *Writer) Close(ctx context.Context) error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
	w.mu.Unlock()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		w.cancel()
		<-w.done // returns promptly: every write now fails fast and drains by dropping
		return ctx.Err()
	}
}

func (w *Writer) run() {
	defer close(w.done)
	defer w.cancel()
	batch := make([]Event, 0, w.cfg.BatchSize)
	tick := time.NewTicker(w.cfg.FlushInterval.Std())
	defer tick.Stop()
	for {
		select {
		case ev, ok := <-w.ch:
			if !ok {
				w.flush(batch)
				return
			}
			batch = append(batch, ev)
			if len(batch) >= w.cfg.BatchSize {
				w.flush(batch)
				batch = batch[:0]
			}
		case <-tick.C:
			w.flush(batch)
			batch = batch[:0]
		}
	}
}

// flush writes batch, retrying once after a short backoff, then gives up on it.
func (w *Writer) flush(batch []Event) {
	if len(batch) == 0 {
		return
	}
	err := w.write(batch)
	if err != nil && w.ctx.Err() == nil {
		w.log.Warn("usage ledger write failed; retrying", "error", err, "events", len(batch))
		select {
		case <-time.After(w.backoff):
			err = w.write(batch)
		case <-w.ctx.Done():
		}
	}
	if err != nil {
		w.dropped.Add(int64(len(batch)))
		w.log.Error("usage ledger write failed; dropping events", "error", err, "events", len(batch))
	}
}

func (w *Writer) write(batch []Event) error {
	ctx, cancel := context.WithTimeout(w.ctx, writeTimeout)
	defer cancel()
	return w.sink.InsertUsageEvents(ctx, batch)
}
