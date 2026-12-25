package actor

import (
	"context"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// PodStatusTimeout bounds how long PodStatusSoon waits for the sandbox, and a request for the
// processes of a Pod.
var PodStatusTimeout = 2 * time.Second

// PodTopTimeout ends the gathering of a Pod's processes. The sandbox has a shorter limit of its
// own for the script in the container, which can take seconds in a busy one.
var PodTopTimeout = 45 * time.Second

// podTopKept is how long the last list of a Pod's processes is kept for those who wait for a
// newer one, which can take as long as the sandbox's limit.
var podTopKept = time.Minute

// podStatusCall is a question to the sandbox that several can wait for.
type podStatusCall struct {
	ctx     context.Context
	pod     model.Pod
	timeout time.Duration
	done    chan struct{}
	st      model.PodVMStatus
	err     error
	// Guarded by podStatusCalls, of a question for the processes: since it began, one was
	// killed, or the Pod was locked or deleted (ForgetPodTop).
	beforeKill, dropped bool
}

type podStatusKey struct {
	sandbox model.SandboxManager
	podID   string
	top     bool // asks for the processes too
}

// podStatusCalls are the questions that wait for an answer, at most one of a kind of each Pod:
// the sandbox can hang whatever its ctx says.
var podStatusCalls = struct {
	sync.Mutex
	of   map[podStatusKey]*podStatusQueue
	kept map[podStatusKey]*keptPodTop
}{of: map[podStatusKey]*podStatusQueue{}, kept: map[podStatusKey]*keptPodTop{}}

type podStatusQueue struct {
	running, next *podStatusCall // next is nil while nobody waits for one
}

type keptPodTop struct {
	st         model.PodVMStatus
	at         time.Time
	has        bool // st and at are set
	beforeKill bool // a process was killed since st began to be gathered
	err        error
	errAt      time.Time
	told       bool
	forget     *time.Timer
}

// PodStatusSoon asks sandbox for the state of pod. ok is false without an answer in time. Those
// who ask while a question runs share the next one, as the answer to one asked before they
// saved something could be about what was before.
func PodStatusSoon(ctx context.Context, sandbox model.SandboxManager, pod model.Pod) (st model.PodVMStatus, ok bool, err error) {
	timeout := PodStatusTimeout
	call := askPodStatus(ctx, podStatusKey{sandbox, pod.ID, false}, pod, timeout, true)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.st, true, call.err
	case <-timer.C:
	case <-ctx.Done():
	}
	return model.PodVMStatus{}, false, nil
}

// PodCall is a question to the sandbox that runs, or waits for one that does.
type PodCall struct{ call *podStatusCall }

// Done is closed when there is a Result.
func (c PodCall) Done() <-chan struct{} { return c.call.done }

func (c PodCall) Result() (model.PodVMStatus, error) { return c.call.st, c.call.err }

// AskPodStatus asks for the state of pod, for who only wants to know whether the sandbox
// answers: a question that runs already will do.
func AskPodStatus(ctx context.Context, sandbox model.SandboxManager, pod model.Pod) PodCall {
	return PodCall{askPodStatus(ctx, podStatusKey{sandbox, pod.ID, false}, pod, PodStatusTimeout, false)}
}

// AskPodTop has the processes of pod gathered, and does not wait for them: one gathering of a
// Pod runs at a time, whoever asks. It is the one that runs already, or with later one that
// begins after now, as after a kill: what began before is then no longer current.
func AskPodTop(ctx context.Context, sandbox model.SandboxManager, pod model.Pod, later bool) PodCall {
	return PodCall{askPodStatus(ctx, podStatusKey{sandbox, pod.ID, true}, pod, PodTopTimeout, later)}
}

// Current is whether the Result can be told as of now: not if a process was killed or the
// Pod locked or deleted since the question began.
func (c PodCall) Current() bool {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	return !c.call.beforeKill && !c.call.dropped
}

// LastPodTop is what is kept of the gatherings of a Pod's processes.
type LastPodTop struct {
	Status     model.PodVMStatus // of the last one that succeeded
	Age        time.Duration
	Has        bool  // there is a Status
	BeforeKill bool  // a process was killed since it began
	Err        error // of the last one, if it failed
	ErrAge     time.Duration
	NewErr     bool // nobody was told Err by KeptPodTop before
}

// KeptPodTop is what is kept of a Pod. Nothing of it is older than podTopKept.
func KeptPodTop(sandbox model.SandboxManager, podID string) (last LastPodTop) {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	kept := podStatusCalls.kept[podStatusKey{sandbox, podID, true}]
	if kept == nil {
		return last
	}
	if age := time.Since(kept.at); kept.has && age < podTopKept {
		last.Status, last.Age, last.Has, last.BeforeKill = kept.st, age, true, kept.beforeKill
	}
	if age := time.Since(kept.errAt); kept.err != nil && age < podTopKept {
		last.Err, last.ErrAge, last.NewErr = kept.err, age, !kept.told
		kept.told = true
	}
	return last
}

// ForgetPodTop drops it, and what the gathering that runs will answer: the processes of a
// locked or deleted Pod are not to stay in memory.
func ForgetPodTop(sandbox model.SandboxManager, podID string) {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	key := podStatusKey{sandbox, podID, true}
	keepPodTop(key, nil)
	if q := podStatusCalls.of[key]; q != nil {
		q.running.dropped = true
	}
}

// keepPodTop is called with podStatusCalls locked.
func keepPodTop(key podStatusKey, kept *keptPodTop) {
	if old := podStatusCalls.kept[key]; old != nil {
		old.forget.Stop()
		delete(podStatusCalls.kept, key)
	}
	if kept == nil {
		return
	}
	podStatusCalls.kept[key] = kept
	kept.forget = time.AfterFunc(podTopKept, func() {
		podStatusCalls.Lock()
		defer podStatusCalls.Unlock()
		if podStatusCalls.kept[key] == kept {
			delete(podStatusCalls.kept, key)
		}
	})
}

// keepAnswer is called with podStatusCalls locked.
func keepAnswer(key podStatusKey, call *podStatusCall) {
	switch now := time.Now(); {
	case call.dropped:
	case call.err != nil:
		kept := &keptPodTop{err: call.err, errAt: now}
		if old := podStatusCalls.kept[key]; old != nil && old.has && now.Sub(old.at) < podTopKept {
			kept.st, kept.at, kept.has, kept.beforeKill = old.st, old.at, true, old.beforeKill
		}
		keepPodTop(key, kept)
	case call.st.Locked || (call.st.State != "active" && call.st.State != "idle_grace"):
		keepPodTop(key, nil)
	default:
		keepPodTop(key, &keptPodTop{st: call.st, at: now, has: true, beforeKill: call.beforeKill})
	}
}

// askPodStatus returns the question of key that runs. With later, or if none runs whose answer
// is still wanted, it is one that is yet to begin.
func askPodStatus(ctx context.Context, key podStatusKey, pod model.Pod, timeout time.Duration, later bool) *podStatusCall {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	ctx = context.WithoutCancel(ctx)
	fresh := &podStatusCall{ctx: ctx, pod: pod, timeout: timeout, done: make(chan struct{})}
	q := podStatusCalls.of[key]
	if key.top && later {
		if kept := podStatusCalls.kept[key]; kept != nil {
			kept.beforeKill = true
		}
		if q != nil {
			q.running.beforeKill = true
		}
	}
	switch {
	case q == nil:
		podStatusCalls.of[key] = &podStatusQueue{running: fresh}
		go answerPodStatus(key, fresh)
		return fresh
	case !later && !q.running.beforeKill && !q.running.dropped:
		return q.running
	case q.next == nil:
		q.next = fresh
	default:
		q.next.ctx, q.next.pod, q.next.timeout = ctx, pod, timeout // the latest copy
	}
	return q.next
}

// answerPodStatus answers call, and then the next ones until nobody waits.
func answerPodStatus(key podStatusKey, call *podStatusCall) {
	for call != nil {
		ctx, cancel := context.WithTimeout(call.ctx, call.timeout)
		if !key.top {
			call.st, call.err = key.sandbox.PodStatus(ctx, call.pod)
		} else if call.st, call.err = key.sandbox.PodTop(ctx, call.pod); call.err == nil {
			call.err = ctx.Err() // it leaves out the processes that it had no time for
		}
		cancel()
		podStatusCalls.Lock()
		if key.top {
			keepAnswer(key, call)
		}
		close(call.done)
		q := podStatusCalls.of[key]
		if call, q.running, q.next = q.next, q.next, nil; call == nil {
			delete(podStatusCalls.of, key)
		}
		podStatusCalls.Unlock()
	}
}

// SetQuotaCaps puts into pod the caps that it has only because of its owner's quota. Without
// an answer of sandbox in time they are left out: the page then keeps those that it has.
func SetQuotaCaps(ctx context.Context, sandbox model.SandboxManager, pod *model.Pod) {
	if sandbox == nil {
		return
	}
	if st, ok, err := PodStatusSoon(ctx, sandbox, *pod); ok && err == nil {
		pod.QuotaCPUCap, pod.QuotaMemoryCapMB = st.QuotaCPUCap, st.QuotaMemoryCapMB
	}
}
