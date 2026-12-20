package sandbox

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// countingKeyring counts every key access: measuring a volume must never need
// (or refresh) an encrypted Pod's key.
type countingKeyring struct{ calls atomic.Int32 }

func (k *countingKeyring) GetPodDEK(string) ([]byte, bool) { k.calls.Add(1); return nil, false }
func (k *countingKeyring) TouchPod(string)                 { k.calls.Add(1) }
func (k *countingKeyring) PodLockState(pod model.Pod) (bool, *time.Time) {
	return pod.Encrypted, nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func withVolumeUsageClock(t *testing.T) *testClock {
	t.Helper()
	c := &testClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	prev := volumeUsageNow
	volumeUsageNow = func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
	t.Cleanup(func() { volumeUsageNow = prev })
	return c
}

func setDuration(t *testing.T, p *time.Duration, d time.Duration) {
	t.Helper()
	prev := *p
	*p = d
	t.Cleanup(func() { *p = prev })
}

func addVolume(f *fakeDocker, pods ...model.Pod) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pods {
		f.volumes[PodVolumeName(p)] = true
	}
}

func duRuns(f *fakeDocker) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.duRuns)
}

// blockingDu makes every du wait for release (closed at test cleanup) and
// tracks how many run at once.
type blockingDu struct {
	release chan struct{}
	once    sync.Once
	cur     atomic.Int32
	max     atomic.Int32
	started chan string
}

func newBlockingDu(t *testing.T, f *fakeDocker) *blockingDu {
	b := &blockingDu{release: make(chan struct{}), started: make(chan string, 64)}
	t.Cleanup(b.open)
	f.mu.Lock()
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		n := b.cur.Add(1)
		for {
			m := b.max.Load()
			if n <= m || b.max.CompareAndSwap(m, n) {
				break
			}
		}
		b.started <- c.name
		<-b.release
		b.cur.Add(-1)
		return "8\t/ratchet-volume\n", "", 0
	}
	f.mu.Unlock()
	return b
}

func (b *blockingDu) open() { b.once.Do(func() { close(b.release) }) }

func TestPodVolumeUsageHelperIsPowerlessAndUsesOperatorImage(t *testing.T) {
	m, f := newTestManager(t, "ratchet-sandbox:admin", nil)
	withVolumeUsageClock(t)
	ctx := context.Background()
	// A Pod owner chose both a custom base image and extra packages; both are
	// present on the host, and neither may run the helper.
	pod := testPod("disk")
	pod.SandboxImage = "evil/tenant:latest"
	pod.ExtraPackages = []string{"ripgrep"}
	f.mu.Lock()
	f.images["evil/tenant:latest"] = true
	f.images[PodCustomImageName(pod)] = true
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		return "1363148\t/ratchet-volume\n", "", 0
	}
	f.mu.Unlock()
	addVolume(f, pod)

	got, err := m.PodVolumeUsage(ctx, pod, "alice", false)
	if err != nil {
		t.Fatalf("PodVolumeUsage: %v", err)
	}
	if !got.Exists || got.UsedBytes != 1363148*1024 || got.Partial || got.Cached || got.VolumeName != PodVolumeName(pod) {
		t.Fatalf("unexpected usage: %+v", got)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.duRuns) != 1 {
		t.Fatalf("du runs = %d, want 1", len(f.duRuns))
	}
	h := f.duRuns[0]
	if h.name != PodVolumeUsageHelperName(pod) {
		t.Errorf("du ran in %q, want helper %q", h.name, PodVolumeUsageHelperName(pod))
	}
	if h.image != "ratchet-sandbox:admin" {
		t.Errorf("helper image = %q, want the operator's ratchet-sandbox:admin", h.image)
	}
	if !reflect.DeepEqual(h.entrypoint, []string{"sleep"}) {
		t.Errorf("helper entrypoint = %v, want [sleep] (image ENTRYPOINT replaced)", h.entrypoint)
	}
	wantSleep := strconv.Itoa(int((volumeUsageTimeout + volumeUsageHelperGrace) / time.Second))
	if !reflect.DeepEqual(h.cmd, []string{wantSleep}) {
		t.Errorf("helper cmd = %v, want [%s]", h.cmd, wantSleep)
	}
	if h.user != "1000:1000" {
		t.Errorf("helper user = %q, want 1000:1000", h.user)
	}
	if !reflect.DeepEqual(h.capDrop, []string{"ALL"}) || len(h.capAdd) != 0 {
		t.Errorf("helper caps drop=%v add=%v, want drop=[ALL] add=[]", h.capDrop, h.capAdd)
	}
	if !reflect.DeepEqual(h.securityOpt, []string{"no-new-privileges"}) {
		t.Errorf("helper securityOpt = %v, want [no-new-privileges]", h.securityOpt)
	}
	if !reflect.DeepEqual(h.binds, []string{PodVolumeName(pod) + ":/ratchet-volume:ro"}) {
		t.Errorf("helper binds = %v, want the volume read-only only", h.binds)
	}
	if h.networkMode != "none" || !h.readonlyRootfs || !h.autoRemove || len(h.devices) != 0 {
		t.Errorf("helper not hardened: net=%q rofs=%v autoRemove=%v devices=%v", h.networkMode, h.readonlyRootfs, h.autoRemove, h.devices)
	}
	for _, p := range []string{"/tmp", "/var/tmp", "/run"} {
		if o := h.tmpfs[p]; !strings.Contains(o, "noexec") || !strings.Contains(o, "size=65536") {
			t.Errorf("tmpfs %s = %q, want tiny noexec", p, o)
		}
	}
	if h.shmSize != volumeUsageShmSize || h.memory != volumeUsageMemory {
		t.Errorf("helper shm=%d memory=%d", h.shmSize, h.memory)
	}
	var duExec *fakeExec
	for _, ex := range f.execs {
		if len(ex.cfg.Cmd) > 0 && ex.cfg.Cmd[0] == "du" {
			duExec = ex
		}
	}
	if duExec == nil || duExec.cfg.User != "1000:1000" {
		t.Errorf("du exec user = %+v, want 1000:1000", duExec)
	}
	if _, ok := f.containers[PodVolumeUsageHelperName(pod)]; ok {
		t.Error("helper container was not removed")
	}
	if _, ok := f.containers[PodContainerName(pod)]; ok {
		t.Error("measuring booted the Pod's container")
	}
	for _, img := range f.pulledImages {
		t.Errorf("measuring pulled %q", img)
	}
}

func TestPodVolumeUsageMissingOperatorImageIsUnavailable(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.SandboxImage = "ratchet-sandbox:gone" })
	f.mu.Lock()
	delete(f.images, "ratchet-sandbox:gone")
	f.mu.Unlock()
	pod := testPod("noimg")
	pod.SandboxImage = "ratchet-sandbox:latest" // present, but the Pod's choice: never used
	addVolume(f, pod)
	_, err := m.PodVolumeUsage(context.Background(), pod, "u", false)
	if !errors.Is(err, ErrVolumeUsageUnavailable) || !strings.Contains(err.Error(), "ratchet-sandbox:gone") {
		t.Fatalf("missing image: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pulledImages) != 0 || len(f.duRuns) != 0 {
		t.Fatalf("pulled=%v du=%d, want neither", f.pulledImages, len(f.duRuns))
	}
}

func TestPodVolumeUsageCachesAndRefreshes(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	pod := testPod("cache")
	addVolume(f, pod)

	if _, err := m.PodVolumeUsage(ctx, pod, "u", false); err != nil {
		t.Fatal(err)
	}
	got, err := m.PodVolumeUsage(ctx, pod, "u", false)
	if err != nil || !got.Cached || duRuns(f) != 1 {
		t.Fatalf("second call: usage=%+v err=%v runs=%d, want cached", got, err, duRuns(f))
	}
	clk.advance(volumeUsageMinInterval / 2)
	if got, _ = m.PodVolumeUsage(ctx, pod, "u", true); !got.Cached || duRuns(f) != 1 {
		t.Fatalf("early refresh measured again (runs=%d)", duRuns(f))
	}
	clk.advance(volumeUsageMinInterval)
	if got, _ = m.PodVolumeUsage(ctx, pod, "u", true); got.Cached || duRuns(f) != 2 {
		t.Fatalf("refresh did not measure (cached=%v runs=%d)", got.Cached, duRuns(f))
	}
	clk.advance(volumeUsageTTL)
	if got, _ = m.PodVolumeUsage(ctx, pod, "u", false); got.Cached || duRuns(f) != 3 {
		t.Fatalf("expired cache not re-measured (cached=%v runs=%d)", got.Cached, duRuns(f))
	}
}

func TestPodVolumeUsageRefreshThrottleIsPerUserAcrossPods(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	a, b := testPod("one"), testPod("two")
	addVolume(f, a, b)
	for _, p := range []model.Pod{a, b} {
		if _, err := m.PodVolumeUsage(ctx, p, "alice", false); err != nil {
			t.Fatal(err)
		}
	}
	clk.advance(volumeUsageTTL / 2)
	if got, _ := m.PodVolumeUsage(ctx, a, "alice", true); got.Cached || duRuns(f) != 3 {
		t.Fatalf("first refresh should measure (cached=%v runs=%d)", got.Cached, duRuns(f))
	}
	// Alice cannot get a second fresh measurement right away by switching
	// Pods; the older value comes back honestly marked stale.
	if got, _ := m.PodVolumeUsage(ctx, b, "alice", true); !got.Cached || !got.Stale || duRuns(f) != 3 {
		t.Fatalf("refresh on another Pod bypassed the throttle (cached=%v stale=%v runs=%d)", got.Cached, got.Stale, duRuns(f))
	}
	// Bob has his own budget.
	if got, _ := m.PodVolumeUsage(ctx, b, "bob", true); got.Cached || duRuns(f) != 4 {
		t.Fatalf("another user's refresh should measure (cached=%v runs=%d)", got.Cached, duRuns(f))
	}
}

func TestPodVolumeUsageLockedEncryptedPodNeedsNoKey(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	kr := &countingKeyring{}
	m.SetKeyring(kr)
	pod := testPod("vault")
	pod.Encrypted = true
	addVolume(f, pod)

	got, err := m.PodVolumeUsage(context.Background(), pod, "u", false)
	if err != nil {
		t.Fatalf("PodVolumeUsage locked: %v", err)
	}
	if !got.Exists || !got.Encrypted || got.UsedBytes != 4096 {
		t.Fatalf("unexpected usage: %+v", got)
	}
	if n := kr.calls.Load(); n != 0 {
		t.Fatalf("keyring touched %d times; measuring must not need the key", n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[PodContainerName(pod)]; ok {
		t.Fatal("measuring a locked Pod booted its container")
	}
}

func TestPodVolumeUsageMissingVolumeIsNotCreated(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("fresh")

	got, err := m.PodVolumeUsage(context.Background(), pod, "u", false)
	if err != nil || got.Exists || got.UsedBytes != 0 {
		t.Fatalf("expected Exists=false, got %+v err=%v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumes[PodVolumeName(pod)] || len(f.duRuns) != 0 || len(f.containers) != 0 {
		t.Fatalf("measuring a missing volume created something: vol=%v du=%d containers=%d",
			f.volumes[PodVolumeName(pod)], len(f.duRuns), len(f.containers))
	}
}

func TestPodVolumeUsagePartialErrorsAndOutputCap(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	pod := testPod("odd")
	addVolume(f, pod)
	f.mu.Lock()
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		return "12\t/ratchet-volume\n", "du: cannot read directory '/ratchet-volume/x': Permission denied\n", 1
	}
	f.mu.Unlock()
	got, err := m.PodVolumeUsage(ctx, pod, "u", false)
	if err != nil || !got.Partial || got.UsedBytes != 12*1024 {
		t.Fatalf("partial: usage=%+v err=%v", got, err)
	}

	// No total: an error that names no file from stderr.
	f.mu.Lock()
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		return "", "du: cannot access '/ratchet-volume/secret-plans.txt'\n", 1
	}
	f.mu.Unlock()
	clk.advance(volumeUsageTTL)
	_, err = m.PodVolumeUsage(ctx, pod, "u", true)
	if !errors.Is(err, ErrVolumeUsageUnavailable) || strings.Contains(err.Error(), "secret-plans") {
		t.Fatalf("want unavailable without stderr content, got %v", err)
	}
	// The failure is cached only briefly; a successful refresh keeps the
	// last good value meanwhile served as stale when busy (not tested here).
	before := duRuns(f)
	if _, err = m.PodVolumeUsage(ctx, pod, "u", false); !errors.Is(err, ErrVolumeUsageUnavailable) || duRuns(f) != before {
		t.Fatalf("immediate retry after failure: err=%v runs %d->%d", err, before, duRuns(f))
	}
	clk.advance(volumeUsageMinInterval)
	f.mu.Lock()
	f.duHandler = nil
	f.mu.Unlock()
	if got, err = m.PodVolumeUsage(ctx, pod, "u", false); err != nil || got.UsedBytes != 4096 {
		t.Fatalf("failure cached past the minimum interval: %+v %v", got, err)
	}

	// Megabytes of output are drained but not kept.
	f.mu.Lock()
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		return strings.Repeat("x", 4<<20) + "\n", strings.Repeat("y", 4<<20), 0
	}
	f.mu.Unlock()
	clk.advance(volumeUsageTTL)
	if _, err = m.PodVolumeUsage(ctx, pod, "u", false); !errors.Is(err, ErrVolumeUsageUnavailable) || !strings.Contains(err.Error(), "4194304 bytes on stderr") || len(err.Error()) > 300 {
		t.Fatalf("huge output: %v", err)
	}
	buf := &cappedBuffer{cap: volumeUsageOutputCap}
	_, _ = buf.Write([]byte(strings.Repeat("z", 1<<20)))
	if len(buf.String()) != volumeUsageOutputCap {
		t.Fatalf("cappedBuffer kept %d bytes", len(buf.String()))
	}

	// Volume inspect failure -> unavailable.
	m3, f3 := newTestManager(t, "", nil)
	f3.mu.Lock()
	f3.volumeGetErr = http.StatusForbidden
	f3.mu.Unlock()
	if _, err := m3.PodVolumeUsage(ctx, testPod("denied"), "u", false); !errors.Is(err, ErrVolumeUsageUnavailable) {
		t.Fatalf("inspect failure: %v", err)
	}
}

func TestPodVolumeUsageRetriesNameConflictOnce(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("conflict")
	addVolume(f, pod)
	var conflicts atomic.Int32
	f.mu.Lock()
	f.createHook = func(name string) int {
		if name == PodVolumeUsageHelperName(pod) && conflicts.Add(1) == 1 {
			return http.StatusConflict
		}
		return 0
	}
	f.mu.Unlock()
	if got, err := m.PodVolumeUsage(context.Background(), pod, "u", false); err != nil || !got.Exists {
		t.Fatalf("after one 409: %+v %v", got, err)
	}
}

func TestPodVolumeUsageConcurrentCallersShareOneMeasurement(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("busy")
	addVolume(f, pod)
	b := newBlockingDu(t, f)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.PodVolumeUsage(context.Background(), pod, "u"+strconv.Itoa(i), false)
			errs <- err
		}()
	}
	<-b.started
	time.Sleep(50 * time.Millisecond)
	b.open()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if duRuns(f) != 1 {
		t.Fatalf("du runs = %d, want 1 shared measurement", duRuns(f))
	}
}

func TestPodVolumeUsageGlobalLimit(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	b := newBlockingDu(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		pod := testPod("g" + strconv.Itoa(i))
		addVolume(f, pod)
		wg.Add(1)
		go func(user string) {
			defer wg.Done()
			_, _ = m.PodVolumeUsage(context.Background(), pod, user, false)
		}("user" + strconv.Itoa(i))
	}
	for i := 0; i < volumeUsageGlobalLimit; i++ {
		<-b.started
	}
	time.Sleep(100 * time.Millisecond)
	if n := b.cur.Load(); n != volumeUsageGlobalLimit {
		t.Fatalf("%d helpers running, want the global limit %d", n, volumeUsageGlobalLimit)
	}
	b.open()
	wg.Wait()
	if mx := b.max.Load(); mx > volumeUsageGlobalLimit {
		t.Fatalf("max concurrent helpers = %d > %d", mx, volumeUsageGlobalLimit)
	}
	if duRuns(f) != 5 {
		t.Fatalf("du runs = %d, want all 5 to finish once slots freed", duRuns(f))
	}
}

func TestPodVolumeUsagePerUserLimitAndBusy(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	setDuration(t, &volumeUsageQueueWait, 100*time.Millisecond)
	a, b2 := testPod("pa"), testPod("pb")
	addVolume(f, a, b2)
	ctx := context.Background()

	// Give b2 an earlier result to fall back on.
	if _, err := m.PodVolumeUsage(ctx, b2, "alice", false); err != nil {
		t.Fatal(err)
	}
	clk.advance(volumeUsageTTL)

	b := newBlockingDu(t, f)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.PodVolumeUsage(ctx, a, "alice", false)
	}()
	<-b.started

	// Alice's second measurement cannot start while her first runs: the
	// earlier value comes back marked stale.
	got, err := m.PodVolumeUsage(ctx, b2, "alice", false)
	if err != nil || !got.Stale || !got.Cached || got.UsedBytes != 4096 {
		t.Fatalf("busy with an earlier value: %+v %v", got, err)
	}
	// With nothing to fall back on: busy.
	c := testPod("pc")
	addVolume(f, c)
	if _, err := m.PodVolumeUsage(ctx, c, "alice", false); !errors.Is(err, ErrVolumeUsageBusy) {
		t.Fatalf("want ErrVolumeUsageBusy, got %v", err)
	}
	// Another user is not held up by Alice.
	userDone := make(chan error, 1)
	go func() { _, err := m.PodVolumeUsage(ctx, c, "bob", false); userDone <- err }()
	select {
	case name := <-b.started:
		if name != PodVolumeUsageHelperName(c) {
			t.Fatalf("unexpected helper %q", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bob's measurement did not start while alice's ran")
	}
	if b.max.Load() != 2 {
		t.Fatalf("max concurrent = %d, want 2 (one per user)", b.max.Load())
	}
	b.open()
	<-done
	if err := <-userDone; err != nil {
		t.Fatal(err)
	}
}

func TestPodVolumeUsageWaiterHonoursContext(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("slow")
	addVolume(f, pod)
	b := newBlockingDu(t, f)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.PodVolumeUsage(context.Background(), pod, "u", false)
	}()
	<-b.started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := m.PodVolumeUsage(ctx, pod, "u2", false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter: %v, want deadline exceeded", err)
	}
	b.open()
	<-done
}

func TestPodVolumeUsageTimeoutRemovesHelper(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	setDuration(t, &volumeUsageTimeout, 200*time.Millisecond)
	pod := testPod("hung")
	addVolume(f, pod)
	newBlockingDu(t, f)

	start := time.Now()
	_, err := m.PodVolumeUsage(context.Background(), pod, "u", false)
	if !errors.Is(err, ErrVolumeUsageUnavailable) {
		t.Fatalf("hung du: %v", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("timeout took %v", el)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[PodVolumeUsageHelperName(pod)]; ok {
		t.Fatal("helper left behind after timeout")
	}
}

func TestPodRemovalDuringHelperCreateDoesNotLeaveVolume(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("race")
	addVolume(f, pod)
	inCreate := make(chan struct{})
	release := make(chan struct{})
	f.mu.Lock()
	f.createHook = func(name string) int {
		if name == PodVolumeUsageHelperName(pod) {
			close(inCreate)
			<-release
		}
		return 0
	}
	f.mu.Unlock()

	measured := make(chan error, 1)
	go func() { _, err := m.PodVolumeUsage(context.Background(), pod, "u", false); measured <- err }()
	<-inCreate // the measurement inspected the volume and is creating its helper

	removed := make(chan struct{})
	go func() {
		_ = m.RemovePodResources(context.Background(), pod, true)
		close(removed)
	}()
	select {
	case <-removed:
		t.Fatal("removal did not wait for the in-flight measurement")
	case <-time.After(150 * time.Millisecond):
	}
	close(release) // the engine finishes the create (auto-creating nothing new: the volume exists)
	<-removed
	if err := <-measured; err == nil {
		t.Log("measurement finished before cancellation took effect")
	}

	f.mu.Lock()
	vol := f.volumes[PodVolumeName(pod)]
	_, helper := f.containers[PodVolumeUsageHelperName(pod)]
	f.mu.Unlock()
	if vol || helper {
		t.Fatalf("after removal: volume=%v helper=%v, want neither", vol, helper)
	}
	// A late request must not re-create it either.
	got, err := m.PodVolumeUsage(context.Background(), pod, "u", true)
	if err != nil || got.Exists {
		t.Fatalf("after removal: %+v %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumes[PodVolumeName(pod)] {
		t.Fatal("a measurement after removal re-created the volume")
	}
}

func TestPodRemovalCancelsRunningMeasurement(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	pod := testPod("cut")
	addVolume(f, pod)
	b := newBlockingDu(t, f)
	measured := make(chan error, 1)
	go func() { _, err := m.PodVolumeUsage(context.Background(), pod, "u", false); measured <- err }()
	<-b.started

	start := time.Now()
	if err := m.RemovePodResources(context.Background(), pod, true); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("removal waited %v for a hung du", el)
	}
	if err := <-measured; err == nil {
		t.Fatal("cancelled measurement reported success")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumes[PodVolumeName(pod)] {
		t.Fatal("volume not removed")
	}
	if _, ok := f.containers[PodVolumeUsageHelperName(pod)]; ok {
		t.Fatal("helper survived Pod removal")
	}
}

func TestParseDuKiB(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"1024\t/ratchet-volume\n", 1024, true},
		{"du: warning\n0\t/ratchet-volume", 0, true},
		{"", 0, false},
		{"abc\t/ratchet-volume", 0, false},
		{"12\t/elsewhere", 0, false},
		{"-5\t/ratchet-volume", 0, false},
	}
	for _, c := range cases {
		got, ok := parseDuKiB(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("parseDuKiB(%q) = %d,%v want %d,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestPodRemovalWhileMeasurementQueuedIsPromptAndCreatesNothing(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	a, q := testPod("held"), testPod("queued")
	addVolume(f, a, q)
	var created []string
	f.mu.Lock()
	f.createHook = func(name string) int { created = append(created, name); return 0 }
	f.mu.Unlock()
	b := newBlockingDu(t, f)
	held := make(chan struct{})
	go func() { defer close(held); _, _ = m.PodVolumeUsage(context.Background(), a, "alice", false) }()
	<-b.started // alice's only slot is busy

	queued := make(chan error, 1)
	go func() { _, err := m.PodVolumeUsage(context.Background(), q, "alice", false); queued <- err }()
	time.Sleep(100 * time.Millisecond) // q's measurement is waiting for alice's slot

	start := time.Now()
	if err := m.RemovePodResources(context.Background(), q, true); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("removal took %v while a measurement was queued", el)
	}
	select {
	case err := <-queued:
		if !errors.Is(err, ErrVolumeUsageUnavailable) {
			t.Fatalf("queued measurement: %v, want unavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued measurement was not cancelled")
	}
	b.open() // alice's slot frees: the cancelled measurement must not resume
	<-held
	time.Sleep(100 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range created {
		if n == PodVolumeUsageHelperName(q) {
			t.Fatal("a helper was created for the removed Pod")
		}
	}
	if f.volumes[PodVolumeName(q)] {
		t.Fatal("removed Pod's volume exists")
	}
}

func TestPodVolumeUsageBusyViewerDoesNotHoldBackOthers(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	shared, other := testPod("shared"), testPod("other")
	addVolume(f, shared, other)
	if _, err := m.PodVolumeUsage(ctx, shared, "owner", false); err != nil {
		t.Fatal(err)
	}
	b := newBlockingDu(t, f)
	var bg sync.WaitGroup
	defer bg.Wait() // the test opens b before returning
	bg.Add(2)
	go func() { defer bg.Done(); _, _ = m.PodVolumeUsage(ctx, other, "viewer", false) }()
	<-b.started // the viewer's slot is busy

	// The viewer's refresh of the shared Pod queues behind its own slot...
	clk.advance(volumeUsageMinInterval)
	go func() { defer bg.Done(); _, _ = m.PodVolumeUsage(ctx, shared, "viewer", true) }()
	time.Sleep(50 * time.Millisecond)
	// ...yet the owner's look at the cached value does not wait for it.
	start := time.Now()
	got, err := m.PodVolumeUsage(ctx, shared, "owner", false)
	if err != nil || !got.Cached || got.Stale || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("cache hit waited %v: %+v %v", time.Since(start), got, err)
	}

	// Once the cache expires, the owner joins the queued measurement and
	// lends it the owner's free slot: it runs now, not after the viewer's.
	clk.advance(volumeUsageTTL)
	done := make(chan model.PodVolumeUsage, 1)
	go func() { r, _ := m.PodVolumeUsage(ctx, shared, "owner", false); done <- r }()
	select {
	case name := <-b.started:
		if name != PodVolumeUsageHelperName(shared) {
			t.Fatalf("unexpected helper %q", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the owner was held back by the viewer's busy slot")
	}
	b.open()
	r := <-done
	if r.Stale || r.Cached || !r.Exists {
		t.Fatalf("owner got %+v, want a fresh measurement", r)
	}
}

func TestPodVolumeUsageForgetsIdleState(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	gone := testPod("gone")
	if got, err := m.PodVolumeUsage(ctx, gone, "u", false); err != nil || got.Exists {
		t.Fatalf("%+v %v", got, err)
	}
	present := testPod("present")
	addVolume(f, present)
	if _, err := m.PodVolumeUsage(ctx, present, "u", false); err != nil {
		t.Fatal(err)
	}
	if err := m.RemovePodResources(ctx, present, true); err != nil {
		t.Fatal(err)
	}
	// A request racing the removal finds no volume; that result is kept
	// only briefly and swept once it expires.
	if got, err := m.PodVolumeUsage(ctx, present, "u", false); err != nil || got.Exists {
		t.Fatalf("after removal: %+v %v", got, err)
	}
	clk.advance(volumeUsageNoVolumeTTL)
	if _, err := m.PodVolumeUsage(ctx, testPod("probe"), "u", false); err != nil {
		t.Fatal(err)
	}
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	if _, ok := m.volUsage[podKey(testPod("probe"))]; !ok || len(m.volUsage) != 1 {
		t.Fatalf("volume usage state kept for %d Pods, want only the probe's", len(m.volUsage))
	}
	if len(m.volUsageUser) != 0 {
		t.Fatalf("user slots left for %d users", len(m.volUsageUser))
	}
}

func TestPodVolumeUsageCachesNoVolumeBriefly(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	clk := withVolumeUsageClock(t)
	ctx := context.Background()
	p := testPod("unbooted")
	calls := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.inspectCalls }
	if got, err := m.PodVolumeUsage(ctx, p, "u", false); err != nil || got.Exists || got.Cached {
		t.Fatalf("first: %+v %v", got, err)
	}
	if got, _ := m.PodVolumeUsage(ctx, p, "u", true); got.Exists || !got.Cached || calls() != 1 {
		t.Fatalf("within the no-volume TTL: %+v inspects=%d, want cached and 1", got, calls())
	}
	clk.advance(volumeUsageNoVolumeTTL)
	addVolume(f, p) // the Pod booted meanwhile
	if got, err := m.PodVolumeUsage(ctx, p, "u", false); err != nil || !got.Exists || calls() != 2 {
		t.Fatalf("after the TTL: %+v %v inspects=%d", got, err, calls())
	}
}

// The same user joins its own queued flight (two tabs, or a refresh racing
// the pane load) and so lends the leader's own slot object: every reference
// must still be dropped.
func TestPodVolumeUsageSelfJoinReleasesSlotRefs(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	withVolumeUsageClock(t)
	ctx := context.Background()
	p := testPod("self")
	addVolume(f, p)
	f.mu.Lock()
	f.inspectDelay = 200 * time.Millisecond
	f.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = m.PodVolumeUsage(ctx, p, "u", false) }()
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()
	if duRuns(f) != 1 {
		t.Fatalf("du runs = %d, want 1 shared", duRuns(f))
	}
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	if s := m.volUsageUser["u"]; s != nil {
		t.Fatalf("user slot left: refs=%d len(ch)=%d", s.refs, len(s.ch))
	}
	if n := len(m.volUsageGlobal); n != 0 {
		t.Fatalf("global slots held: %d", n)
	}
}

// Random concurrent requests, refreshes and removals (adapted from the
// checker's stress test): afterwards no slot, reference or flight is left,
// never more than the global limit of du ran at once, and (without removals)
// never two flights for one Pod (no concurrent inspects of one volume).
func stressPodVolumeUsage(t *testing.T, withRemovals bool) {
	m, f := newTestManager(t, "", nil)
	setDuration(t, &volumeUsageQueueWait, 200*time.Millisecond)
	setDuration(t, &volumeUsageRemovalWait, 2*time.Second)
	// A du counts as running only while its helper exists: a real engine
	// kills du when the helper is force-removed, which the measurement does
	// before it gives back its global slot. The fake du notices removal only
	// at its next poll (and an exec start can even reach it after removal),
	// so a plain counter would still count a du the engine had killed.
	// running and maxCur are guarded by f.mu, which removal also takes.
	var maxCur int
	running := map[*fakeContainer]int{}
	f.mu.Lock()
	f.inspectDelay = 2 * time.Millisecond
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) {
		f.mu.Lock()
		if f.containers[c.name] != c {
			f.mu.Unlock()
			return "", "helper removed", 137
		}
		running[c]++
		n := 0
		for x, k := range running {
			if f.containers[x.name] == x {
				n += k
			}
		}
		maxCur = max(maxCur, n)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			if running[c]--; running[c] == 0 {
				delete(running, c)
			}
			f.mu.Unlock()
		}()
		// Like a real engine, du ends when its helper is removed.
		end := time.Now().Add(time.Duration(rand.Intn(20)) * time.Millisecond)
		for time.Now().Before(end) {
			f.mu.Lock()
			alive := f.containers[c.name] == c
			f.mu.Unlock()
			if !alive {
				break
			}
			time.Sleep(time.Millisecond)
		}
		return "8\t/ratchet-volume\n", "", 0
	}
	f.mu.Unlock()
	var wg sync.WaitGroup
	for w := 0; w < 24; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < 60; i++ {
				p := testPod(fmt.Sprintf("p%d", r.Intn(6)))
				switch r.Intn(10) {
				case 0:
					if withRemovals {
						_ = m.RemovePodResources(context.Background(), p, true)
					}
				case 1:
					addVolume(f, p)
				default:
					c, cancel := context.WithTimeout(context.Background(), time.Duration(r.Intn(100))*time.Millisecond)
					_, _ = m.PodVolumeUsage(c, p, fmt.Sprintf("u%d", r.Intn(5)), r.Intn(2) == 0)
					cancel()
				}
			}
		}(w)
	}
	wg.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for {
		m.volUsageMu.Lock()
		busy, inflight := len(m.volUsageGlobal), 0
		for _, st := range m.volUsage {
			st.mu.Lock()
			if st.inflight != nil {
				inflight++
			}
			st.mu.Unlock()
		}
		m.volUsageMu.Unlock()
		if busy == 0 && inflight == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still busy: global=%d inflight=%d", busy, inflight)
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.volUsageMu.Lock()
	for u, s := range m.volUsageUser {
		t.Errorf("user %s slot entry left: refs=%d units=%d", u, s.refs, len(s.ch))
	}
	m.volUsageMu.Unlock()
	// With removals, a cancelled flight's inspect can still be running on
	// the (fake) engine when the next flight's starts, so only check without.
	f.mu.Lock()
	if maxCur > volumeUsageGlobalLimit {
		t.Errorf("%d du at once, limit %d", maxCur, volumeUsageGlobalLimit)
	}
	if !withRemovals && f.inspectMax > 1 {
		t.Errorf("two flights for one Pod (concurrent inspects: %d)", f.inspectMax)
	}
	f.mu.Unlock()
}

func TestPodVolumeUsageStress(t *testing.T)                { stressPodVolumeUsage(t, true) }
func TestPodVolumeUsageStressWithoutRemovals(t *testing.T) { stressPodVolumeUsage(t, false) }
