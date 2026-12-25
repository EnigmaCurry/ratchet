package server_test

import (
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestHungSandboxDoesNotPileUp: while a Pod's sandbox hangs, each save and list waits for a
// moment, and one question waits for the sandbox.
func TestHungSandboxDoesNotPileUp(t *testing.T) {
	defer func(d time.Duration) { actor.PodStatusTimeout = d }(actor.PodStatusTimeout)
	actor.PodStatusTimeout = 50 * time.Millisecond
	env := newStaleEnv(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	var mu sync.Mutex
	asked, most := 0, 0
	env.sb.quotaCPUs = 1.5
	env.sb.onStatus = func() {
		mu.Lock()
		asked++
		most = max(most, asked)
		mu.Unlock()
		<-hang
		mu.Lock()
		asked--
		mu.Unlock()
	}
	path := "/api/pods/" + pod.ID
	get := func(path string) string { return env.do(t, http.MethodGet, path, "").Body.String() }
	env.put(path, `{"display_name":"x"}`) // starts what is started once
	goroutines, start := runtime.NumGoroutine(), time.Now()
	events := len(env.hub.events())
	for range 10 {
		for _, p := range []string{path, path + "/bash-approval-policy"} {
			if rec := env.put(p, `{"mode":"all","display_name":"x"}`); rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", p, rec.Code, rec.Body)
			}
		}
		for _, p := range []string{"/api/pods", path} {
			if body := get(p); !strings.Contains(body, pod.ID) {
				t.Fatalf("%s: %s", p, body)
			}
		}
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("40 requests took %v", d)
	}
	if n := runtime.NumGoroutine() - goroutines; n > 10 {
		t.Errorf("%d more goroutines", n)
	}
	for _, ev := range env.hub.events()[events:] {
		if ev.Type == "pod_vm_status" {
			t.Error("the save tells a state that nobody knows")
		}
	}
	close(hang)
	var list []model.PodWithDetails
	for range 100 { // the answer to the question that hung comes first
		if err := json.Unmarshal([]byte(get("/api/pods")), &list); err != nil {
			t.Fatal(err)
		}
		if list[0].QuotaCPUCap == 1.5 {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if most != 1 || list[0].QuotaCPUCap != 1.5 {
		t.Errorf("%d questions at a time, then %v CPUs", most, list[0].QuotaCPUCap)
	}
}
