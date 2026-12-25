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
			if body := get(p); !strings.Contains(body, pod.ID) || !strings.Contains(body, `"state":"unknown"`) || strings.Contains(body, `"state":"reaped"`) {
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

// TestStatusWithoutAnswerIsUnknown: a sandbox that gives up when its time is over tells as
// little as one that hangs. The lock, which the server knows, is told all the same.
func TestStatusWithoutAnswerIsUnknown(t *testing.T) {
	defer func(d time.Duration) { actor.PodStatusTimeout = d }(actor.PodStatusTimeout)
	actor.PodStatusTimeout = 20 * time.Millisecond
	env := newStaleEnv(t)
	for _, pod := range []model.Pod{{ID: "plain", Slug: "plain", CreatedBy: "ryan"}, {ID: "enc", Slug: "enc", CreatedBy: "ryan", Encrypted: true}} {
		if _, err := env.st.CreatePod(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when, plain, message string) {
		t.Helper()
		var list []model.PodWithDetails
		if err := json.Unmarshal(env.do(t, http.MethodGet, "/api/pods", "").Body.Bytes(), &list); err != nil || len(list) != 2 {
			t.Fatal(list, err)
		}
		for _, id := range []string{"plain", "enc"} {
			var one model.PodWithDetails
			if err := json.Unmarshal(env.do(t, http.MethodGet, "/api/pods/"+id, "").Body.Bytes(), &one); err != nil {
				t.Fatal(err)
			}
			list = append(list, one)
		}
		for _, p := range list {
			want, says, locked := plain, message, false
			if p.ID == "enc" {
				want, says, locked = "locked", "", true
			}
			if st := p.VMStatus; st.State != want || st.Error != says || st.Locked != locked || st.PodID != p.ID {
				t.Errorf("%s, %s: %+v, want %s %q", when, p.ID, st, want, says)
			}
		}
	}
	check("it answers", "reaped", "")
	env.sb.onStatus = func() { time.Sleep(25 * time.Millisecond) } // then its ctx is over
	check("it gives up", "unknown", "the sandbox did not answer in time")
	events := len(env.hub.events())
	env.put("/api/pods/plain", `{"display_name":"x"}`)
	for _, ev := range env.hub.events()[events:] {
		if ev.Type == "pod_vm_status" {
			t.Errorf("the save tells %+v", ev.Payload)
		}
	}
}

// TestHungTopIsUnknown: the live top asks every 2 s. While the sandbox hangs each request is
// answered, one question waits, and a status question is not held up by it.
func TestHungTopIsUnknown(t *testing.T) {
	defer func(d time.Duration) { actor.PodStatusTimeout = d }(actor.PodStatusTimeout)
	actor.PodStatusTimeout = time.Minute
	env := newStaleEnv(t)
	for _, pod := range []model.Pod{{ID: "plain", Slug: "plain", CreatedBy: "ryan"}, {ID: "enc", Slug: "enc", CreatedBy: "ryan", Encrypted: true}} {
		if _, err := env.st.CreatePod(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
	}
	env.sb.topStatus = model.PodVMStatus{PodID: "plain", State: "active", TmuxActive: true, Processes: []model.ProcessInfo{{PID: 7}}}
	ask := func(method, path string) (st model.PodVMStatus) {
		t.Helper()
		rec := env.do(t, method, path, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return st
	}
	const top, kill = "/api/pods/plain/top", "/api/pods/plain/processes/7/kill"
	if st := ask(http.MethodGet, top); st.State != "active" || len(st.Processes) != 1 {
		t.Fatalf("%+v", st)
	}
	hang := make(chan struct{})
	var mu sync.Mutex
	asked, most := 0, 0
	env.sb.onTop = func() {
		mu.Lock()
		asked++
		most = max(most, asked)
		mu.Unlock()
		<-hang
		mu.Lock()
		asked--
		mu.Unlock()
	}
	actor.PodStatusTimeout = 20 * time.Millisecond
	events := len(env.hub.events())
	for range 5 {
		for _, st := range []model.PodVMStatus{ask(http.MethodGet, top), ask(http.MethodPost, kill)} {
			if st.State != model.PodStateUnknown || st.Error == "" || st.PodID != "plain" {
				t.Fatalf("%+v", st)
			}
		}
	}
	if st := ask(http.MethodGet, "/api/pods/enc/top"); st.State != "locked" || !st.Locked || st.Error != "" {
		t.Errorf("the lock: %+v", st)
	}
	for _, ev := range env.hub.events()[events:] {
		if ev.Type == "pod_vm_status" {
			t.Errorf("the kill tells %+v", ev.Payload)
		}
	}
	actor.PodStatusTimeout = time.Minute
	if body := env.do(t, http.MethodGet, "/api/pods/plain", "").Body.String(); !strings.Contains(body, `"state":"reaped"`) {
		t.Errorf("the status waits for the top: %s", body)
	}
	close(hang)
	if st := ask(http.MethodGet, top); st.State != "active" {
		t.Errorf("after it answers: %+v", st)
	}
	mu.Lock()
	if most != 2 { // one of each Pod
		t.Errorf("%d questions at a time", most)
	}
	mu.Unlock()
	// One that ends because its time is over has left out what it had no time for.
	env.sb.onTop = func() { time.Sleep(25 * time.Millisecond) }
	actor.PodStatusTimeout = 20 * time.Millisecond
	if st := ask(http.MethodGet, top); st.State != model.PodStateUnknown {
		t.Errorf("without its processes: %+v", st)
	}
}
