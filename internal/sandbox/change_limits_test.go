package sandbox

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestLimitsChangedDuringALongStart: a change that waits for a start for longer than it may
// take itself is applied, and only then answered.
func TestLimitsChangedDuringALongStart(t *testing.T) {
	shortWaits(t)
	for name, l := range map[string]struct {
		cpus, wantCPUs float64
		memMB, wantMem int64
	}{
		"lowered": {0.5, 0.5, 256, 256},
		"raised":  {2, 2, 1024, 1024},
		"cleared": {0, 2, 0, 1024},
	} {
		t.Run(name, func(t *testing.T) {
			b := newLimitsBench(t)
			making, goOn := make(chan struct{}), make(chan struct{})
			b.f.createHook = func(name string) int {
				if name == PodContainerName(b.a) {
					close(making)
					<-goOn
				}
				return 0
			}
			started, changed := make(chan error, 1), make(chan error, 1)
			go func() { started <- b.m.EnsurePodResources(context.Background(), b.a) }()
			<-making
			go func() {
				_, err := b.change(b.a, l.cpus, l.memMB)
				changed <- err
			}()
			select {
			case err := <-changed:
				t.Errorf("answered during the start: %v", err)
			case <-time.After(reapRemoveTimeout + 100*time.Millisecond): // the time that must not count
			}
			close(goOn)
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			if err := <-changed; err != nil {
				t.Error(err)
			}
			b.has("after the start", withLimits(b.a, l.cpus, l.memMB), l.wantCPUs, l.wantMem)
		})
	}
}

// TestLimitsAreStoredOnlyIfApplied: and applied only if they can be stored.
func TestLimitsAreStoredOnlyIfApplied(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("the disk is full")
	t.Run("not stored", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		for _, l := range []podCaps{{2, 1024}, {0.5, 256}, {0, 0}, {2, 256}} {
			next := withLimits(b.a, l.cpus, l.memoryMB)
			if _, err := b.m.ChangePodLimits(ctx, next, func(context.Context) (model.Pod, error) {
				// What it gives up is not free yet.
				if err := b.m.EnsurePodResources(ctx, withLimits(b.b, 1.5, 512)); !errors.Is(err, model.ErrUserQuotaExceeded) {
					t.Errorf("%v: another Pod took its place: %v", l, err)
				}
				return model.Pod{}, broken
			}); !errors.Is(err, broken) {
				t.Error(err)
			}
			b.has("put back", b.a, 1, 512)
			if u, _ := b.counted(b.a); u.pod.CPULimit != 1 || containerOf(b.m, b.a) == "" {
				t.Errorf("%v: counted as %+v", l, u.pod)
			}
		}
		b.start(b.b)
	})
	t.Run("the client leaves", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		client, leave := context.WithCancel(ctx)
		if _, err := b.m.ChangePodLimits(client, withLimits(b.a, 2, 1024), func(ctx context.Context) (model.Pod, error) {
			leave()
			return model.Pod{}, ctx.Err()
		}); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		b.has("put back", b.a, 1, 512)
	})
	t.Run("the engine hangs", func(t *testing.T) {
		shortWaits(t)
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		hangingEngine(t, b.m, b.f, func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/update") }).Store(true)
		if stored, err := b.change(b.a, 2, 512); !errors.Is(err, model.ErrLimitsNotApplied) || stored {
			t.Errorf("%v, stored %v", err, stored)
		}
		b.counts("it can still do it", b.a, 2, 512)
		b.start(b.a)
		b.counts("used again", b.a, 1, 512)
	})
	t.Run("the connection breaks", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		lost := hangingEngine(t, b.m, b.f, func(r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/update") {
				panic(http.ErrAbortHandler)
			}
			return false
		})
		lost.Store(true)
		if stored, err := b.change(b.a, 2, 512); err == nil || stored {
			t.Errorf("%v, stored %v", err, stored)
		}
		b.counts("it can still do it", b.a, 2, 512)
		b.refused("beside it", b.b, "CPU quota exceeded")
		lost.Store(false)
		b.start(b.a)
		b.counts("used again", b.a, 1, 512)
	})
	t.Run("the engine refuses", func(t *testing.T) {
		for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound} {
			b := newLimitsBench(t)
			b.start(b.a)
			b.m.BeginTurn(b.a.ID)
			b.f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, "/update") {
					return status
				}
				return 0
			}
			_, err := b.change(b.a, 2, 1024)
			if !errors.Is(err, model.ErrLimitsNotApplied) || errors.Is(err, ErrNotFound) { // which would be about the Pod
				t.Errorf("%d: %v", status, err)
			}
			b.has("refused", b.a, 1, 512)
			if u, _ := b.counted(b.a); u.pod.CPULimit != 1 || u.pod.MemoryLimitMB != 512 {
				t.Errorf("%d: counted as a Pod with limits that it did not get: %v, %d", status, u.pod.CPULimit, u.pod.MemoryLimitMB)
			}
		}
	})
	t.Run("not stored, the status", func(t *testing.T) {
		for name, want := range map[string]podCaps{"put back": {1, 512}, "not put back": {2, 1024}} {
			b := newLimitsBench(t)
			b.start(b.a)
			b.m.BeginTurn(b.a.ID)
			var shown []podCaps
			b.m.SetVMStatusCallback(func(st model.PodVMStatus) {
				shown = append(shown, podCaps{st.CPULimit, st.MemoryLimitMB})
			})
			if _, err := b.m.ChangePodLimits(ctx, withLimits(b.a, 2, 1024), func(context.Context) (model.Pod, error) {
				if name == "not put back" {
					b.f.mu.Lock()
					defer b.f.mu.Unlock()
					b.f.requestHook = func(_, path string) int {
						if strings.HasSuffix(path, "/update") {
							return http.StatusInternalServerError
						}
						return 0
					}
				}
				return model.Pod{}, broken
			}); !errors.Is(err, broken) {
				t.Error(err)
			}
			b.has(name, b.a, want.cpus, want.memoryMB)
			if len(shown) == 0 || shown[len(shown)-1] != want {
				t.Errorf("%s: shown %v, want %v at last", name, shown, want)
			}
		}
	})
	t.Run("others than asked for", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		stored := withLimits(b.a, 0.5, 256)
		if _, err := b.m.ChangePodLimits(ctx, withLimits(b.a, 1.5, 768), func(context.Context) (model.Pod, error) { return stored, nil }); err != nil {
			t.Error(err)
		}
		b.has("as stored", stored, 0.5, 256)
	})
}

// TestOtherLimitsStored: if others were stored than those asked for, as something else changed
// one meanwhile, these are applied. If the engine fails then, the caller learns what is stored.
func TestOtherLimitsStored(t *testing.T) {
	for _, fails := range []bool{false, true} {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		other := withLimits(b.a, 1.5, 900)
		got, err := b.m.ChangePodLimits(context.Background(), withLimits(b.a, 1.5, 512), func(context.Context) (model.Pod, error) {
			b.f.mu.Lock()
			defer b.f.mu.Unlock()
			b.f.requestHook = func(_, path string) int {
				if fails && strings.HasSuffix(path, "/update") {
					return http.StatusInternalServerError
				}
				return 0
			}
			return other, nil
		})
		if (err != nil) != fails || errors.Is(err, model.ErrLimitsNotApplied) { // which says that nothing is stored
			t.Errorf("fails %v: %v", fails, err)
		}
		if got.ID != other.ID || got.CPULimit != 1.5 || got.MemoryLimitMB != 900 {
			t.Errorf("fails %v: returned %v CPUs, %d MiB", fails, got.CPULimit, got.MemoryLimitMB)
		}
		if !fails {
			b.has("applied", other, 1.5, 900)
		}
	}
}
