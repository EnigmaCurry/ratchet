package actor

import (
	"context"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type topSandbox struct {
	model.SandboxManager
	st model.PodVMStatus
}

func (s *topSandbox) PodTop(context.Context, model.Pod) (model.PodVMStatus, error) { return s.st, nil }

// TestKeptPodTopIsForgotten: the last list of a Pod's processes stays for a while only, and not
// once the Pod is locked, has stopped, or is forgotten.
func TestKeptPodTopIsForgotten(t *testing.T) {
	defer func(d time.Duration) { podTopKept = d }(podTopKept)
	podTopKept = time.Hour
	sb, pod := &topSandbox{}, model.Pod{ID: "p"}
	kept := func(st model.PodVMStatus) bool {
		sb.st = st
		<-AskPodTop(t.Context(), sb, pod, true).Done()
		return KeptPodTop(sb, "p").Has
	}
	list := model.PodVMStatus{State: "active", Processes: []model.ProcessInfo{{PID: 7}}}
	locked := list
	locked.Locked = true
	for _, next := range []model.PodVMStatus{{State: "reaped"}, locked} {
		if !kept(list) || kept(next) {
			t.Errorf("not kept, or still there after %+v", next)
		}
	}
	kept(list)
	ForgetPodTop(sb, "p")
	if KeptPodTop(sb, "p").Has {
		t.Error("not forgotten")
	}
	podTopKept = 20 * time.Millisecond
	kept(list)
	for wait := 0; ; wait++ {
		if !KeptPodTop(sb, "p").Has {
			break
		} else if wait > 500 {
			t.Fatal("it stays")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
