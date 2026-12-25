package actor

import (
	"context"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// PodStatusTimeout bounds how long PodStatusSoon and PodTopSoon wait for the sandbox.
var PodStatusTimeout = 2 * time.Second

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

// podStatusCalls are the questions that wait for an answer, at most one of a kind of each Pod: the
// sandbox can hang whatever its ctx says. Those who ask meanwhile share the next one, as
// the answer to one asked before they saved something could be about what was before.
var podStatusCalls = struct {
	sync.Mutex
	next map[podStatusKey]*podStatusCall // with a nil value while nobody waits for a next one
}{next: map[podStatusKey]*podStatusCall{}}

// PodStatusSoon asks sandbox for the state of pod. ok is false without an answer in time.
func PodStatusSoon(ctx context.Context, sandbox model.SandboxManager, pod model.Pod) (st model.PodVMStatus, ok bool, err error) {
	return askPodStatus(ctx, podStatusKey{sandbox, pod.ID, false}, pod)
}

// PodTopSoon is PodStatusSoon with fresh figures and the processes.
func PodTopSoon(ctx context.Context, sandbox model.SandboxManager, pod model.Pod) (st model.PodVMStatus, ok bool, err error) {
	return askPodStatus(ctx, podStatusKey{sandbox, pod.ID, true}, pod)
}

func askPodStatus(ctx context.Context, key podStatusKey, pod model.Pod) (st model.PodVMStatus, ok bool, err error) {
	timeout := PodStatusTimeout
	podStatusCalls.Lock()
	call, running := podStatusCalls.next[key]
	if call == nil {
		call = &podStatusCall{done: make(chan struct{})}
		if running {
			podStatusCalls.next[key] = call
		} else {
			podStatusCalls.next[key] = nil
		}
	}
	call.ctx, call.pod, call.timeout = context.WithoutCancel(ctx), pod, timeout // the latest copy
	podStatusCalls.Unlock()
	if !running {
		go answerPodStatus(key, call)
	}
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
		close(call.done)
		podStatusCalls.Lock()
		if call = podStatusCalls.next[key]; call != nil {
			podStatusCalls.next[key] = nil
		} else {
			delete(podStatusCalls.next, key)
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
