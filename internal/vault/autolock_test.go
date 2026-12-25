package vault

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// autoLockHarness has a Vault with a clock of its own, and notes the order of what is
// called. calls has "lock p" for the rest of a lock and "cancel p" for BeforeUnlock's.
type autoLockHarness struct {
	*Vault
	t     *testing.T
	past  atomic.Int64
	mu    sync.Mutex
	calls []string
	lock  func(podID string) error // called in onLock
}

func newAutoLockHarness(t *testing.T) *autoLockHarness {
	h := &autoLockHarness{Vault: New(), t: t}
	start := time.Now()
	h.nowFn = func() time.Time { return start.Add(time.Duration(h.past.Load())) }
	h.BeforeUnlock(func(_ context.Context, podID string) error {
		h.note("cancel " + podID)
		return nil
	})
	return h
}

func (h *autoLockHarness) note(call string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, call)
}

func (h *autoLockHarness) noted() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func (h *autoLockHarness) want(what string, calls ...string) {
	h.t.Helper()
	if got := h.noted(); !slices.Equal(got, calls) {
		h.t.Errorf("%s: %q, want %q", what, got, calls)
	}
}

func (h *autoLockHarness) unlock(ctx context.Context, podID string) error {
	_, err := h.unlockPodWithDEKAndOrigin(ctx, model.Pod{ID: podID, Encrypted: true, AutoLockSeconds: 60}, bytes.Repeat([]byte{1}, 32), "", "", h.readPod)
	return err
}

func (h *autoLockHarness) usable(podID string) bool {
	_, ok := h.PeekPodDEK(podID)
	return ok
}

// start starts the auto-locker. It fails the test if a Pod is unlocked during its lock.
func (h *autoLockHarness) start(interval time.Duration) {
	h.OnLock(func(podID string) error {
		h.note("lock " + podID)
		var err error
		if h.lock != nil {
			err = h.lock(podID)
		}
		if h.usable(podID) {
			h.t.Errorf("%s was unlocked while its lock was going on", podID)
		}
		return err
	})
	h.StartAutoLocker(h.t.Context(), interval)
}

// open unlocks the Pods for the first time and forgets the calls of that.
func (h *autoLockHarness) open(podIDs ...string) {
	h.t.Helper()
	for _, id := range podIDs {
		if err := h.unlock(h.t.Context(), id); err != nil {
			h.t.Fatal(err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = nil
}

func (h *autoLockHarness) expire() { h.past.Add(int64(time.Minute)) }

func soon(t *testing.T, what string, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: still waiting", what)
		return nil
	}
}

func async(fn func() error) <-chan error {
	c := make(chan error, 1)
	go func() { c <- fn() }()
	return c
}

// An unlock that comes after the time is over and before the auto-locker first ends what
// still runs in the Pod.
func TestUnlockBeforeAutoLocker(t *testing.T) {
	for _, noticed := range []bool{false, true} {
		h := newAutoLockHarness(t)
		h.start(time.Hour)
		h.open("p")
		h.expire()
		if noticed {
			h.TouchPod("p")
		}
		if err := h.unlock(t.Context(), "p"); err != nil || !h.usable("p") {
			t.Errorf("%v, usable %v", err, h.usable("p"))
		}
		h.want("unlock", "lock p", "cancel p")
		h.lockExpired(t.Context()).Wait()
		h.want("the auto-locker after it", "lock p", "cancel p")
	}
}

// A lock that could not be finished is neither forgotten nor passed over by an unlock.
func TestAutoLockFails(t *testing.T) {
	h := newAutoLockHarness(t)
	fail := errors.New("disk I/O error")
	h.lock = func(string) error { return fail }
	h.start(time.Hour)
	h.open("p")
	h.expire()
	h.lockExpired(t.Context()).Wait()
	if err := h.unlock(t.Context(), "p"); !errors.Is(err, ErrStaysLocked) || !errors.Is(err, fail) || h.usable("p") {
		t.Errorf("%v, usable %v; want the Pod to stay locked", err, h.usable("p"))
	}
	h.want("failed", "lock p", "lock p")
	h.lock = nil
	h.lockExpired(t.Context()).Wait()
	h.lockExpired(t.Context()).Wait()
	h.want("then finished once", "lock p", "lock p", "lock p")
	if err := h.unlock(t.Context(), "p"); err != nil {
		t.Error(err)
	}
}

// The auto-locker is slow with one Pod. Another one that is unlocked meanwhile is not
// touched when its turn comes, and the first is not unlocked before its lock is finished.
func TestUnlockDuringAutoLocker(t *testing.T) {
	h := newAutoLockHarness(t)
	h.lockSlots = make(chan struct{}, 1) // so that b has to wait
	began, goOn := make(chan string, 1), make(chan struct{})
	var slow atomic.Bool
	h.lock = func(podID string) error {
		if slow.CompareAndSwap(false, true) {
			began <- podID
			<-goOn
		}
		return nil
	}
	h.start(time.Millisecond)
	h.open("a", "b")
	h.expire()
	first := <-began
	other := map[string]string{"a": "b", "b": "a"}[first]

	if err := soon(t, "unlock of the other Pod", async(func() error { return h.unlock(t.Context(), other) })); err != nil || !h.usable(other) {
		t.Errorf("%v, usable %v", err, h.usable(other))
	}
	ctx, cancel := context.WithCancel(t.Context())
	gaveUp := async(func() error { return h.unlock(ctx, first) })
	stays := async(func() error { return h.unlock(t.Context(), first) })
	time.Sleep(20 * time.Millisecond)
	if h.usable(first) {
		t.Error("unlocked in the middle of its lock")
	}
	cancel()
	if err := soon(t, "unlock that was given up", gaveUp); !errors.Is(err, ErrStaysLocked) || !errors.Is(err, context.Canceled) {
		t.Errorf("given up: %v", err)
	}
	close(goOn)
	if err := soon(t, "unlock of the first Pod", stays); err != nil {
		t.Error(err)
	}
	time.Sleep(20 * time.Millisecond) // some more rounds
	h.want("in all", "lock "+first, "lock "+other, "cancel "+other, "cancel "+first)
	if !h.usable("a") || !h.usable("b") {
		t.Error("a Pod is locked again")
	}
}

// An unlock that waits, here for the database, holds up neither that of another Pod nor
// the auto-locker, and ends with its request.
func TestUnlockWaitsAlone(t *testing.T) {
	h := newAutoLockHarness(t)
	h.start(time.Hour)
	h.open("b")
	h.expire()
	inCancel := make(chan struct{}, 1)
	h.BeforeUnlock(func(ctx context.Context, podID string) error {
		if podID != "a" {
			return nil
		}
		inCancel <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := async(func() error { return h.unlock(ctx, "a") })
	<-inCancel
	soon(t, "auto-locker", async(func() error { h.lockExpired(t.Context()).Wait(); return nil }))
	h.want("auto-locker", "lock b")
	if err := soon(t, "unlock of b", async(func() error { return h.unlock(t.Context(), "b") })); err != nil || !h.usable("b") {
		t.Errorf("b: %v", err)
	}
	cancel()
	if err := soon(t, "unlock of a", a); !errors.Is(err, ErrStaysLocked) || h.usable("a") {
		t.Errorf("a: %v, usable %v", err, h.usable("a"))
	}
}

// A longer time does not bring back a key whose time is over, also if nobody has noticed.
func TestLongerAutoLockAfterExpiry(t *testing.T) {
	h := newAutoLockHarness(t)
	h.open("p")
	h.UpdatePodAutoLock("p", 90)
	h.expire()
	if !h.usable("p") {
		t.Error("locked too early")
	}
	h.expire()
	h.UpdatePodAutoLock("p", 3600)
	if h.usable("p") {
		t.Error("the key can be used again without an unlock")
	}
}

// A Pod is changed or deleted while its unlock waits for the auto-locker, or goes on. The
// unlock does not go by the Pod as it was when it began.
func TestPodChangesDuringUnlock(t *testing.T) {
	for _, when := range []string{"while it waits", "after it has read the Pod again"} {
		for _, deleted := range []bool{false, true} {
			h := newAutoLockHarness(t)
			stored := model.Pod{ID: "p", Encrypted: true, AutoLockSeconds: 60}
			var gone, err error
			h.ReadPodWith(func(context.Context, string) (model.Pod, error) { return stored, gone })
			change := func() {
				if deleted {
					h.LockPod("p") // as the server does, before and after
					gone = model.ErrNotFound
					h.ForgetPod("p")
				} else {
					stored.AutoLockSeconds = 5
					h.UpdatePodAutoLock("p", 5)
				}
			}
			h.start(time.Hour)
			h.open("p")
			h.expire()
			if when == "while it waits" {
				inLock, goOn := make(chan struct{}), make(chan struct{})
				h.lock = func(string) error {
					close(inLock)
					<-goOn
					return nil
				}
				locker := async(func() error { h.lockExpired(t.Context()).Wait(); return nil })
				<-inLock
				unlock := async(func() error { return h.unlock(t.Context(), "p") })
				time.Sleep(20 * time.Millisecond)
				change()
				close(goOn)
				soon(t, "auto-locker", locker)
				err = soon(t, "unlock", unlock)
			} else {
				h.BeforeUnlock(func(context.Context, string) error { change(); return nil })
				err = h.unlock(t.Context(), "p")
			}
			if deleted {
				if !errors.Is(err, ErrStaysLocked) || !errors.Is(err, model.ErrNotFound) || h.usable("p") {
					t.Errorf("deleted %s: %v, usable %v", when, err, h.usable("p"))
				}
				continue
			}
			if err != nil || !h.usable("p") {
				t.Errorf("%s: %v, usable %v", when, err, h.usable("p"))
			}
			h.past.Add(int64(5 * time.Second))
			if h.usable("p") {
				t.Errorf("changed %s: usable after the new time", when)
			}
		}
	}
}

// Whoever read the Pod before its time was made shorter does not make it longer again.
func TestOlderPodKeepsAutoLockTime(t *testing.T) {
	h := newAutoLockHarness(t)
	h.open("p")
	h.UpdatePodAutoLock("p", 5)
	h.PodLockState(model.Pod{ID: "p", Encrypted: true, AutoLockSeconds: 60})
	h.past.Add(int64(5 * time.Second))
	if h.usable("p") {
		t.Error("usable after the new time")
	}
}

// The lock of one Pod hangs. All others are locked in the same round, a few at a time, and
// the hung one is not begun again.
func TestHungLockHoldsUpNoOther(t *testing.T) {
	h := newAutoLockHarness(t)
	var now, most atomic.Int32
	goOn := make(chan struct{})
	h.lock = func(podID string) error {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		defer now.Add(-1)
		if podID == "p7" {
			<-goOn
		}
		time.Sleep(time.Millisecond)
		return nil
	}
	h.start(time.Hour)
	var ids []string
	for i := range 100 {
		ids = append(ids, fmt.Sprintf("p%d", i))
	}
	h.open(ids...)
	h.expire()
	first := h.lockExpired(t.Context())
	left := func() []string {
		h.Vault.mu.Lock()
		defer h.Vault.mu.Unlock()
		return slices.Collect(maps.Keys(h.due))
	}
	for end := time.Now().Add(10 * time.Second); len(left()) > 1 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if got := left(); !slices.Equal(got, []string{"p7"}) {
		t.Errorf("%d Pods left, want only the hung one", len(got))
	}
	h.lockExpired(t.Context()).Wait()
	close(goOn)
	first.Wait()
	if n := len(h.noted()); n != 100 || len(left()) != 0 {
		t.Errorf("%d locks for 100 Pods, %v left", n, left())
	}
	if n := most.Load(); n < 2 || n > maxLockWork {
		t.Errorf("%d locks at once, want at most %d", n, maxLockWork)
	}
}

// A lock that is asked for while the Pod is unlocked again, or its last lock is finished,
// waits for that. The unlock fails, and what is left to do is done once.
func TestLockDuringUnlock(t *testing.T) {
	for _, at := range []string{"before the key is set", "finishing the last lock"} {
		h := newAutoLockHarness(t)
		h.start(time.Hour)
		h.open("p")
		h.expire()
		inside, goOn := make(chan struct{}, 1), make(chan struct{})
		stop := func() { inside <- struct{}{}; <-goOn }
		if at == "before the key is set" {
			h.BeforeUnlock(func(context.Context, string) error { stop(); return nil })
		} else {
			var once atomic.Bool
			h.lock = func(string) error {
				if once.CompareAndSwap(false, true) {
					stop()
				}
				return nil
			}
		}
		unlock := async(func() error { return h.unlock(t.Context(), "p") })
		<-inside
		lock := async(func() error { return h.LockPodAndFinish("p") })
		for asked := false; !asked; time.Sleep(time.Millisecond) {
			h.Vault.mu.Lock()
			asked = h.locks == 2 // the first is the end of its time
			h.Vault.mu.Unlock()
		}
		close(goOn)
		if err := soon(t, "unlock", unlock); !errors.Is(err, ErrStaysLocked) {
			t.Errorf("%s: unlocked: %v", at, err)
		}
		if err := soon(t, "lock", lock); err != nil || h.usable("p") {
			t.Errorf("%s: %v, usable %v", at, err, h.usable("p"))
		}
		if len(h.SweepExpired()) != 0 {
			t.Errorf("%s: something is left to do", at)
		}
		if err := h.unlock(t.Context(), "p"); err != nil {
			t.Errorf("%s: %v", at, err)
		}
	}
}

// An unlock that is asked for during a lock waits for its end, and is not touched by it.
func TestUnlockDuringLock(t *testing.T) {
	h := newAutoLockHarness(t)
	inside, goOn := make(chan struct{}), make(chan struct{})
	h.lock = func(string) error { close(inside); <-goOn; return nil }
	h.start(time.Hour)
	h.open("p")
	lock := async(func() error { return h.LockPodAndFinish("p") })
	<-inside
	if h.usable("p") {
		t.Error("the key is still there")
	}
	unlock := async(func() error { return h.unlock(t.Context(), "p") })
	time.Sleep(20 * time.Millisecond)
	if h.usable("p") {
		t.Error("unlocked in the middle of the lock")
	}
	close(goOn)
	if err := errors.Join(soon(t, "lock", lock), soon(t, "unlock", unlock)); err != nil || !h.usable("p") {
		t.Errorf("%v, usable %v", err, h.usable("p"))
	}
	h.want("in all", "lock p", "cancel p")
}

// What an earlier process left in an encrypted Pod is ended before the first unlock, or at
// the start, but never in a Pod that is unlocked by then.
func TestLockedAtStart(t *testing.T) {
	h := newAutoLockHarness(t)
	h.lockSlots = make(chan struct{}, 1)
	began, goOn := make(chan string, 1), make(chan struct{})
	h.lock = func(podID string) error {
		if len(h.noted()) == 1 {
			began <- podID
			<-goOn
		}
		return nil
	}
	h.open("early")
	h.LockedAtStart([]model.Pod{{ID: "a", Encrypted: true}, {ID: "b", Encrypted: true}, {ID: "plain"}, {ID: "early", Encrypted: true}})
	h.start(time.Hour)
	first := <-began
	other := map[string]string{"a": "b", "b": "a"}[first]
	if err := soon(t, "unlock", async(func() error { return h.unlock(t.Context(), other) })); err != nil {
		t.Error(err)
	}
	close(goOn)
	for end := time.Now().Add(10 * time.Second); len(h.SweepExpired()) > 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	h.want("in all", "lock "+first, "lock "+other, "cancel "+other)
	if !h.usable(other) || !h.usable("early") {
		t.Error("an unlocked Pod was locked")
	}
}

// An unlock waits for another one or for a lock. Then the Pod is locked, again. The unlock
// began before that, so it fails; one that begins afterwards does not.
func TestLockEndsWaitingUnlock(t *testing.T) {
	for _, waitsFor := range []string{"unlock", "auto-lock", "lock"} {
		for name, lock := range map[string]func(h *autoLockHarness) error{
			"lock":     func(h *autoLockHarness) error { return h.LockPodAndFinish("p") },
			"expiry":   func(h *autoLockHarness) error { h.expire(); return nil },
			"deletion": func(h *autoLockHarness) error { h.LockPod("p"); return nil },
			"deleted":  func(h *autoLockHarness) error { h.ForgetPod("p"); return nil },
		} {
			if name == "expiry" && waitsFor != "unlock" {
				continue // it is locked already
			}
			t.Run(name+" while it waits for "+waitsFor, func(t *testing.T) {
				h := newAutoLockHarness(t)
				inside, goOn := make(chan struct{}, 9), make(chan struct{})
				wait := func() { inside <- struct{}{}; <-goOn }
				h.start(time.Hour)
				h.open("p")
				var first <-chan error
				switch waitsFor {
				case "unlock":
					h.ReadPodWith(func(context.Context, string) (model.Pod, error) {
						wait()
						return model.Pod{ID: "p", Encrypted: true, AutoLockSeconds: 60}, nil
					})
					first = async(func() error { return h.unlock(t.Context(), "p") })
				case "auto-lock":
					h.lock = func(string) error { wait(); return nil }
					h.expire()
					first = async(func() error { h.lockExpired(t.Context()).Wait(); return nil })
				case "lock":
					h.lock = func(string) error { wait(); return nil }
					first = async(func() error { return h.LockPodAndFinish("p") })
				}
				<-inside
				ctx := h.UnlockBegins(t.Context())
				unlock := async(func() error { return h.unlock(ctx, "p") })
				time.Sleep(10 * time.Millisecond) // it waits
				before := h.usable("p")
				locked := async(func() error { return lock(h) })
				for end := time.Now().Add(5 * time.Second); before && h.usable("p") && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				time.Sleep(10 * time.Millisecond)
				close(goOn)
				err := soon(t, "unlock", unlock)
				if !errors.Is(err, ErrStaysLocked) || h.usable("p") {
					t.Errorf("%v, usable %v; want it to stay locked", err, h.usable("p"))
				}
				if err := soon(t, name, locked); err != nil {
					t.Error(err)
				}
				if err := soon(t, waitsFor, first); waitsFor == "unlock" && !errors.Is(err, ErrStaysLocked) {
					t.Errorf("the unlock that it waited for: %v", err)
				}
				if err := h.unlock(t.Context(), "p"); err != nil || !h.usable("p") {
					t.Errorf("an unlock after that: %v", err)
				}
			})
		}
	}
}

// Locks, unlocks, deletions and expiries in any order: once a lock has returned, a key that
// can be used is that of an unlock that began after the call of the lock.
func TestLockNeedsNewUnlock(t *testing.T) {
	h := newAutoLockHarness(t)
	h.lock = func(string) error {
		time.Sleep(time.Duration(rand.IntN(100)) * time.Microsecond)
		if rand.IntN(5) == 0 {
			return errors.New("engine is down")
		}
		return nil
	}
	h.OnLock(h.lock)
	var clock, wrong, usable atomic.Int64
	var locked [3]atomic.Int64 // when the last lock was called that has returned
	check := func(i int) {
		after := locked[i].Load()
		dek, ok := h.PeekPodDEK(fmt.Sprint("p", i))
		if !ok {
			return
		}
		usable.Add(1)
		if began := int64(binary.BigEndian.Uint64(dek)); began < after {
			wrong.Add(1)
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1500 {
				i := rand.IntN(len(locked))
				pod := model.Pod{ID: fmt.Sprint("p", i), Encrypted: true, AutoLockSeconds: 60}
				switch n := rand.IntN(20); {
				case n < 12:
					ctx := h.UnlockBegins(t.Context())
					dek := make([]byte, 32)
					binary.BigEndian.PutUint64(dek, uint64(clock.Add(1)))
					time.Sleep(time.Duration(rand.IntN(50)) * time.Microsecond)
					h.unlockPodWithDEKAndOrigin(ctx, pod, dek, "", "", nil)
				case n < 18:
					called := clock.Add(1)
					if n == 17 {
						h.ForgetPod(pod.ID)
					} else {
						h.LockPodAndFinish(pod.ID)
					}
					for old := locked[i].Load(); old < called && !locked[i].CompareAndSwap(old, called); old = locked[i].Load() {
					}
				case n == 18:
					h.expire()
				default:
					h.lockExpired(t.Context()).Wait()
				}
				check(i)
			}
		})
	}
	wg.Wait()
	if wrong.Load() > 0 || usable.Load() < 100 {
		t.Errorf("%d of %d times the key of an unlock that began before the lock", wrong.Load(), usable.Load())
	}
}

// A lock that fails for long is logged at first, every 10 minutes, and when it is finished.
func TestFailingLockIsLoggedNowAndThen(t *testing.T) {
	h := newAutoLockHarness(t)
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)
	fail := errors.New("engine is down")
	h.lock = func(string) error { return fail }
	h.start(time.Hour)
	h.open("p", "q", "deleted")
	h.expire()
	want := func(what string, failures, finished int) {
		t.Helper()
		f, d := strings.Count(logged.String(), "engine is down"), strings.Count(logged.String(), "finished now")
		if f != failures || d != finished {
			t.Errorf("%s: %d failures and %d ends logged, want %d and %d", what, f, d, failures, finished)
		}
	}
	for range 4 * 25 { // every 15 seconds for 25 minutes
		h.lockExpired(t.Context()).Wait()
		h.past.Add(int64(15 * time.Second))
	}
	want("while it fails", 3*3, 0)
	h.ForgetPod("deleted")
	h.lock = nil
	h.lockExpired(t.Context()).Wait()
	want("when it works again", 3*3, 2)
	h.lock = func(string) error { return fail }
	h.LockPodAndFinish("p")
	h.lockExpired(t.Context()).Wait()
	want("the next time", 3*3+1, 2)
	h.lock = nil
	if err := h.unlock(t.Context(), "p"); err != nil {
		t.Error(err)
	}
	want("finished by an unlock", 3*3+1, 3)
}
