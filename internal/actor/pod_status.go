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
	st     model.PodVMStatus
	at     time.Time
	forget *time.Timer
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
// begins after now.
func AskPodTop(ctx context.Context, sandbox model.SandboxManager, pod model.Pod, later bool) PodCall {
	return PodCall{askPodStatus(ctx, podStatusKey{sandbox, pod.ID, true}, pod, PodTopTimeout, later)}
}

// KeptPodTop is the last answer with the processes of a Pod, if it is not too old.
func KeptPodTop(sandbox model.SandboxManager, podID string) (st model.PodVMStatus, age time.Duration, ok bool) {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	kept := podStatusCalls.kept[podStatusKey{sandbox, podID, true}]
	if kept == nil {
		return st, 0, false
	}
	return kept.st, time.Since(kept.at), true
}

// ForgetPodTop drops it: the processes of a locked Pod are not to stay in memory.
func ForgetPodTop(sandbox model.SandboxManager, podID string) {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	keepPodTop(podStatusKey{sandbox, podID, true}, nil)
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

// askPodStatus returns the question of key that runs. With later, or if none runs, it is one
// that is yet to begin.
func askPodStatus(ctx context.Context, key podStatusKey, pod model.Pod, timeout time.Duration, later bool) *podStatusCall {
	podStatusCalls.Lock()
	defer podStatusCalls.Unlock()
	ctx = context.WithoutCancel(ctx)
	fresh := &podStatusCall{ctx: ctx, pod: pod, timeout: timeout, done: make(chan struct{})}
	q := podStatusCalls.of[key]
	switch {
	case q == nil:
		podStatusCalls.of[key] = &podStatusQueue{running: fresh}
		go answerPodStatus(key, fresh)
		return fresh
	case !later:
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
		if key.top && call.err == nil {
			var kept *keptPodTop
			if len(call.st.Processes) > 0 && !call.st.Locked {
				kept = &keptPodTop{st: call.st, at: time.Now()}
			}
			keepPodTop(key, kept)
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
