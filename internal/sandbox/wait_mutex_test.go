package sandbox

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Whoever gives up leaves nothing behind but one goroutine for all, and the Mutex goes to
// the next one, never to two.
func TestWaitMutex(t *testing.T) {
	var mu waitMutex
	mu.Lock()
	before := runtime.NumGoroutine()
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	var gaveUp, wg sync.WaitGroup
	var holders, got atomic.Int32
	use := func() {
		if holders.Add(1) != 1 {
			t.Error("two have it")
		}
		got.Add(1)
		time.Sleep(10 * time.Microsecond)
		holders.Add(-1)
		mu.Unlock()
	}
	for range 100 {
		gaveUp.Go(func() {
			if err := mu.lockWithin(short); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%v, want that its time is over", err)
			}
		})
	}
	gaveUp.Wait()
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before+1 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+1 {
		t.Errorf("%d goroutines are left", n-before)
	}
	for i := range 100 {
		wg.Go(func() {
			if err := mu.lockWithin(t.Context()); err != nil {
				t.Error(err)
			}
			use()
		})
		wg.Go(func() { mu.Lock(); use() })
		wg.Go(func() { // gives up at about the time when it gets it
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*20*time.Microsecond)
			defer cancel()
			if mu.lockWithin(ctx) == nil {
				use()
			}
		})
	}
	time.Sleep(time.Millisecond)
	mu.Unlock()
	wg.Wait()
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before || got.Load() < 200 || !mu.TryLock() {
		t.Errorf("%d goroutines are left, %d of 200 or more had it", n-before, got.Load())
	}
}

// A Pod that many read from without a pause is reset all the same, locked or not.
func TestResetOfBusyPod(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		m, f, pod, _ := bootEncryptedPod(t, nil)
		pod.Encrypted = encrypted
		ctx, stop := context.WithCancel(t.Context())
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.streamHandler = func(ExecConfig, io.Reader, io.Writer) bool { time.Sleep(3 * time.Millisecond); return false }
		f.mu.Unlock()
		limit := reapRemoveTimeout
		reapRemoveTimeout = 2 * time.Second
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				for ctx.Err() == nil {
					m.ReadFile(ctx, pod, "/workspace/x", 0, 0)
				}
			})
		}
		time.Sleep(100 * time.Millisecond)
		if encrypted {
			m.SetKeyring(&fakeKeyring{})
		}
		for range 3 {
			if err := m.ResetPodVM(ctx, pod); err != nil {
				t.Errorf("encrypted %v: %v", encrypted, err)
			}
		}
		stop()
		wg.Wait()
		reapRemoveTimeout = limit
	}
}

// Someone gives up just as they get the Mutex. They do not keep it.
func TestWaitMutexGivesUpAtTheEnd(t *testing.T) {
	var mu waitMutex
	mu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- mu.lockWithin(ctx) }()
	time.Sleep(20 * time.Millisecond)
	mu.waitMu.Lock()
	mu.Unlock()
	time.Sleep(20 * time.Millisecond) // it is to be handed over
	cancel()
	time.Sleep(20 * time.Millisecond) // and is not wanted any more
	mu.waitMu.Unlock()
	if err := <-waited; err != nil && !mu.TryLock() {
		t.Error("it is kept")
	}
}
