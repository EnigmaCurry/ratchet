package server_test

import (
	"encoding/json"
	"errors"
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
				if want, locked = "locked", true; plain == "unknown" {
					says = ""
				}
			}
			if st := p.VMStatus; st.State != want || st.Error != says || st.Locked != locked || st.PodID != p.ID {
				t.Errorf("%s, %s: %+v, want %s %q", when, p.ID, st, want, says)
			}
		}
	}
	check("it answers", "reaped", "")
	env.sb.statusErr = errors.New("the engine refused") // as in the answer to /top
	check("it fails", "unknown", "the sandbox did not answer in time")
	env.sb.statusErr = foreignErr()
	check("another instance has it", "reaped", foreignErr().Error())
	env.sb.statusErr = nil
	env.sb.onStatus = func() { time.Sleep(25 * time.Millisecond) } // then its ctx is over
	check("it gives up", "unknown", "the sandbox did not answer in time")
	env.sb.onTop = env.sb.onStatus
	for id, want := range map[string]string{"plain": "unknown", "enc": "locked"} {
		var st model.PodVMStatus
		if err := json.Unmarshal(env.do(t, http.MethodGet, "/api/pods/"+id+"/top", "").Body.Bytes(), &st); err != nil || st.State != want {
			t.Errorf("the top of %s: %+v %v", id, st, err)
		}
	}
	save := func(when string) {
		t.Helper()
		events := len(env.hub.events())
		env.put("/api/pods/plain", `{"display_name":"x"}`)
		for _, ev := range env.hub.events()[events:] {
			if ev.Type == "pod_vm_status" {
				t.Errorf("%s: the save tells %+v", when, ev.Payload)
			}
		}
	}
	save("it gives up")
	env.sb.onStatus, env.sb.statusErr = nil, errors.New("the engine refused")
	save("it fails")
}
