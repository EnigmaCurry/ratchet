package sandbox

import (
	"context"
	"slices"
	"sync"
)

// waitMutex is a Mutex that one can also wait for with a limit.
type waitMutex struct {
	sync.Mutex
	waitMu  sync.Mutex
	waiters []chan struct{} // of lockWithin, the first one first; closed when it has the Mutex
	locking bool            // lockForWaiters runs
}

// lockWithin takes the Mutex, or gives up when ctx ends. It takes its turn among those that
// wait in Lock, so that it also gets a Mutex that is hardly ever free.
func (w *waitMutex) lockWithin(ctx context.Context) error {
	if w.TryLock() {
		return nil
	}
	got := make(chan struct{})
	w.waitMu.Lock()
	w.waiters = append(w.waiters, got)
	if !w.locking {
		w.locking = true
		go w.lockForWaiters()
	}
	w.waitMu.Unlock()
	select {
	case <-got:
		return nil
	case <-ctx.Done():
	}
	w.waitMu.Lock()
	defer w.waitMu.Unlock()
	if i := slices.Index(w.waiters, got); i >= 0 {
		w.waiters = slices.Delete(w.waiters, i, i+1)
	} else {
		w.Unlock() // it got it just now
	}
	return ctx.Err()
}

// lockForWaiters waits in Lock, which cannot give up, for all of lockWithin. So there is one
// goroutine at most for a Mutex that is never free, however many gave up.
func (w *waitMutex) lockForWaiters() {
	for {
		w.Lock()
		w.waitMu.Lock()
		if len(w.waiters) > 0 {
			close(w.waiters[0])
			w.waiters = w.waiters[1:]
		} else {
			w.Unlock()
		}
		w.locking = len(w.waiters) > 0
		again := w.locking
		w.waitMu.Unlock()
		if !again {
			return
		}
	}
}
