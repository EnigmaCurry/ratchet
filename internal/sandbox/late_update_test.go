package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// lateEngine makes the bench's engine carry out the next update of a container only when
// land is called. Until then the caller gets no answer or, with breaks, a lost connection.
// asked is closed when the engine has the update.
func (b *limitsBench) lateEngine(breaks bool) (asked chan struct{}, land func()) {
	b.t.Helper()
	next, goOn, landed := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	next <- struct{}{}
	asked = make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/update") {
			select {
			case <-next:
				body, _ := io.ReadAll(r.Body)
				later := r.Clone(context.Background())
				later.Body = io.NopCloser(bytes.NewReader(body))
				carryOut := func() {
					<-goOn
					b.f.ServeHTTP(httptest.NewRecorder(), later)
					close(landed)
				}
				close(asked)
				if breaks {
					go carryOut()
					panic(http.ErrAbortHandler)
				}
				carryOut()
				return
			default:
			}
		}
		b.f.ServeHTTP(w, r)
	}))
	b.t.Cleanup(func() { release(); srv.Close() }) // which waits for the update
	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		b.t.Fatal(err)
	}
	b.m.docker = dc
	return asked, func() { release(); <-landed }
}

// answered waits until the engine's answers to the given-up updates of pod are in.
func (b *limitsBench) answered(pod model.Pod) {
	b.t.Helper()
	b.m.runningMu.Lock()
	late := b.m.runningPods[podKey(pod)].late
	b.m.runningMu.Unlock()
	for _, l := range late {
		select {
		case <-l.done:
		case <-time.After(10 * time.Second):
			b.t.Fatal("the update has no end")
		}
	}
}

// TestLateUpdateIsCounted: an update that was given up can be carried out later, also
// after the Pod was used again and its container still had the old limits. Until it is
// known what became of it, the Pod counts with the larger ones. The container then gets
// those back that are stored.
func TestLateUpdateIsCounted(t *testing.T) {
	ctx := context.Background()
	limit, settle := reapRemoveTimeout, brokenSettle
	t.Cleanup(func() { reapRemoveTimeout, brokenSettle = limit, settle })
	for name, c := range map[string]struct {
		from, to podCaps
		leaves   bool    // the client, before the engine's time is up
		breaks   bool    // the connection
		most     float64 // for the other Pod, while it is open what became of the update
		mostMB   int64
	}{
		"raise":                    {from: podCaps{1, 1024}, to: podCaps{3, 3072}, most: 1, mostMB: 1024},
		"raise, client leaves":     {from: podCaps{1, 1024}, to: podCaps{3, 3072}, leaves: true, most: 1, mostMB: 1024},
		"raise, connection breaks": {from: podCaps{1, 1024}, to: podCaps{3, 3072}, breaks: true, most: 1, mostMB: 1024},
		"raise of one":             {from: podCaps{1, 1024}, to: podCaps{3, 1024}, most: 1, mostMB: 3072},
		"lower":                    {from: podCaps{3, 3072}, to: podCaps{0.5, 512}, most: 1, mostMB: 1024},
	} {
		for _, settles := range []string{"use", "reaper"} {
			t.Run(name+", then "+settles, func(t *testing.T) {
				brokenSettle = time.Hour
				b := newLimitsBench(t)
				b.quota = UserQuota{MaxTotalCPUs: 4, MaxTotalMemoryMB: 4096}
				b.a = withLimits(b.a, c.from.cpus, c.from.memoryMB)
				b.b = withLimits(b.b, 0, 0)
				b.start(b.a)
				b.m.BeginTurn(b.a.ID)
				asked, land := b.lateEngine(c.breaks)
				client, leave := context.WithCancel(ctx)
				defer leave()
				if c.leaves {
					go func() { <-asked; leave() }()
				}
				if !c.leaves {
					reapRemoveTimeout = 200 * time.Millisecond
				}
				_, err := b.m.ChangePodLimits(client, withLimits(b.a, c.to.cpus, c.to.memoryMB), func(context.Context) (model.Pod, error) {
					t.Error("stored")
					return b.a, nil
				})
				reapRemoveTimeout = limit
				if !errors.Is(err, model.ErrLimitsNotApplied) {
					t.Fatal(err)
				}
				look := func() {
					if settles == "use" {
						b.start(b.a)
					} else {
						b.m.reapPod(ctx, b.m.getPodState(podKey(b.a)))
					}
				}
				b.start(b.a) // whose container still has the old limits
				look()
				b.start(b.b)
				b.has("beside the open update", b.b, c.most, c.mostMB)
				b.reset(b.b)

				land()
				b.answered(b.a)
				if c.breaks {
					look()
					b.start(b.b)
					b.has("the engine can still be at it", b.b, c.most, c.mostMB)
					b.reset(b.b)
					brokenSettle = 0
				}
				look()
				b.has("settled", b.a, c.from.cpus, c.from.memoryMB)
				b.start(b.b)
				b.has("beside what it has", b.b, 4-c.from.cpus, 4096-c.from.memoryMB)
				// Nor does it count for longer.
				b.reset(b.b)
				if _, err := b.change(b.a, 0.25, 256); err != nil {
					t.Fatal(err)
				}
				b.start(b.b)
				b.has("after the next change", b.b, 3.75, 3840)
			})
		}
	}
}

// TestLateUpdateOfOneLimit: the other one counts as the container has it.
func TestLateUpdateOfOneLimit(t *testing.T) {
	limit := reapRemoveTimeout
	t.Cleanup(func() { reapRemoveTimeout = limit })
	for _, to := range []podCaps{{1.5, 512}, {1, 768}} {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		_, land := b.lateEngine(false)
		reapRemoveTimeout = 200 * time.Millisecond
		if _, err := b.change(b.a, to.cpus, to.memoryMB); !errors.Is(err, model.ErrLimitsNotApplied) {
			t.Error(err)
		}
		reapRemoveTimeout = limit
		b.start(b.a)
		open := withLimits(b.b, 0, 0)
		b.start(open)
		if to.cpus > 1 {
			b.has("late CPUs", open, 2-to.cpus, 1024-512)
		} else {
			b.has("late memory", open, 2-1, 1024-to.memoryMB)
		}
		land()
	}
}

// TestPlaceOfAFailedChangeIsGivenBack: the engine refused new limits and then did not say
// which ones the container has. The reaper finds out, also for a Pod that was counted only
// then: nothing had to be while its owner had no quota.
func TestPlaceOfAFailedChangeIsGivenBack(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		b := newLimitsBench(t)
		b.start(b.a)
		quota := b.quota
		if restarted {
			b.quota = UserQuota{}
			b.m = b.restartedManager()
		}
		b.failedChangeIsSettled()
		b.quota = quota
		b.start(b.b)
	}
}

func (b *limitsBench) failedChangeIsSettled() {
	t := b.t
	t.Helper()
	b.m.BeginTurn(b.a.ID)
	refused := false
	b.f.requestHook = func(method, path string) int {
		refused = refused || strings.HasSuffix(path, "/update")
		if refused && strings.Contains(path, "/containers/") {
			return http.StatusInternalServerError
		}
		return 0
	}
	if stored, err := b.change(b.a, 2, 1024); !errors.Is(err, model.ErrLimitsNotApplied) || stored {
		t.Fatalf("%v, stored %v", err, stored)
	}
	b.counts("not known", b.a, 2, 1024)
	b.f.mu.Lock()
	b.f.requestHook = nil
	b.f.mu.Unlock()
	b.m.reapPod(context.Background(), b.m.getPodState(podKey(b.a)))
	b.counts("known again", b.a, 1, 512)
	if u, _ := b.counted(b.a); u.pod.CPULimit != 1 || u.pod.MemoryLimitMB != 512 {
		t.Errorf("counted as a Pod with limits that it did not get: %v, %d", u.pod.CPULimit, u.pod.MemoryLimitMB)
	}
}

// TestUpdateForNobodyIsNotSent: one whose time is over before it is sent leaves nothing
// open, so the Pod need not count with it.
func TestUpdateForNobodyIsNotSent(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	b.f.requestHook = func(_, path string) int {
		t.Errorf("the engine is asked: %s", path)
		return 0
	}
	over, end := context.WithCancel(context.Background())
	end()
	late, err := b.m.docker.UpdateContainerResources(over, containerOf(b.m, b.a), ContainerResourcesUpdate{NanoCPUs: 2e9})
	if late != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("late %v, %v", late, err)
	}
	b.has("as before", b.a, 1, 512)
}

// TestSettledAsAnotherEntry: what an inspection of the container says is not entered in an
// entry that was made during it, such as that of a Pod which was dropped and counted again.
func TestSettledAsAnotherEntry(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	cid := containerOf(b.m, b.a)
	b.m.runningMu.Lock()
	u := b.m.runningPods[podKey(b.a)]
	u.unsettled = true
	b.m.runningPods[podKey(b.a)] = u
	b.m.runningMu.Unlock()
	b.f.requestHook = func(_, path string) int {
		if strings.HasSuffix(path, "/json") {
			b.m.clearRunningPod(b.a)
			b.m.recordRunningPod(b.a, cid, podCaps{1.5, 700})
		}
		return 0
	}
	ps := b.m.getPodState(podKey(b.a))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	b.m.settleCapsLocked(context.Background(), ps, b.a)
	b.counts("the new entry", b.a, 1.5, 700)
}
