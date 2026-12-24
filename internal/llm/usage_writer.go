package llm

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	// usageWriterBuffer bounds RAM usage when SQLite is temporarily slow;
	// sends are non-blocking so a stalled DB never slows or fails a model call.
	usageWriterBuffer          = 512
	usageWriterBatchSize       = 32
	usageWriterFlushInterval   = 250 * time.Millisecond
	usageWriterWriteTimeout    = model.StoreWriteTimeout
	usageWriterShutdownTimeout = 5 * time.Second
)

// usageWriter asynchronously batches LLMUsageEvent rows into single SQLite
// transactions so hot-path model calls never wait on disk writes or fail when
// the ledger write fails. Graceful shutdown (Close) flushes buffered rows; on
// hard crash (SIGKILL / power loss), at most the buffered window (<=250ms or
// <=usageWriterBuffer rows) can be lost.
type usageWriter struct {
	store    model.Store
	ch       chan model.LLMUsageEvent
	flushReq chan chan struct{}
	done     chan struct{}

	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	dropped   atomic.Int64
}

func newUsageWriter(st model.Store) *usageWriter {
	if st == nil {
		return nil
	}
	w := &usageWriter{
		store:    st,
		ch:       make(chan model.LLMUsageEvent, usageWriterBuffer),
		flushReq: make(chan chan struct{}, 4),
		done:     make(chan struct{}),
	}
	go w.run()
	return w
}

// enqueue submits ev without blocking. If the writer is closed or its buffer
// is full, the event is dropped and logged rather than stalling the model call.
func (w *usageWriter) enqueue(ev model.LLMUsageEvent) {
	if w == nil {
		return
	}
	w.mu.RLock()
	if w.closed {
		w.mu.RUnlock()
		return
	}
	select {
	case w.ch <- ev:
	default:
		n := w.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			log.Printf("ratchet [WARN] llm usage: writer buffer full, dropped %d usage event(s)", n)
		}
	}
	w.mu.RUnlock()
}

// Flush blocks until all currently queued usage events have been written to
// the store (or ctx expires).
func (w *usageWriter) Flush(ctx context.Context) error {
	if w == nil {
		return nil
	}
	ack := make(chan struct{})
	select {
	case w.flushReq <- ack:
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close closes the intake channel and waits (up to usageWriterShutdownTimeout)
// for buffered events to flush to SQLite.
func (w *usageWriter) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.ch)
		w.mu.Unlock()

		select {
		case <-w.done:
		case <-time.After(usageWriterShutdownTimeout):
			log.Printf("ratchet [WARN] llm usage: shutdown flush timed out after %s", usageWriterShutdownTimeout)
		}
	})
}

func (w *usageWriter) run() {
	defer close(w.done)
	ticker := time.NewTicker(usageWriterFlushInterval)
	defer ticker.Stop()

	batch := make([]model.LLMUsageEvent, 0, usageWriterBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), usageWriterWriteTimeout)
		err := w.store.InsertLLMUsageBatch(ctx, batch)
		cancel()
		if err != nil {
			log.Printf("ratchet [WARN] llm usage: write batch (%d rows): %v", len(batch), err)
		}
		batch = batch[:0]
	}

	drainAvailable := func() bool {
		for {
			select {
			case ev, ok := <-w.ch:
				if !ok {
					flush()
					return false
				}
				batch = append(batch, ev)
				if len(batch) >= usageWriterBatchSize {
					flush()
				}
			default:
				return true
			}
		}
	}

	for {
		select {
		case ev, ok := <-w.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, ev)
			if len(batch) >= usageWriterBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case ack := <-w.flushReq:
			open := drainAvailable()
			flush()
			close(ack)
			if !open {
				return
			}
		}
	}
}
