package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestLimitsOverTheQuotaAreNotStored: a settings request that would take the owner of a
// running Pod over their quota is answered with 429 and the reason, and changes nothing,
// whoever sends it and whatever else it asks for.
func TestLimitsOverTheQuotaAreNotStored(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1,"memory_limit_mb":512}`, http.StatusOK)
	b.sb.limitsErr = fmt.Errorf("%w: aggregate CPU quota exceeded (1.00 + 8.00 > 2.00 cores)", model.ErrUserQuotaExceeded)
	stored := func() model.Pod {
		pod, err := b.st.GetPod(context.Background(), "p1")
		if err != nil {
			t.Fatal(err)
		}
		return pod
	}
	for _, body := range []string{
		`{"display_name":"Two","cpu_limit":8}`,
		`{"display_name":"Two","memory_limit_mb":8192}`,
		`{"display_name":"Two","cpu_limit":8,"bash_approval_policy":{"mode":"all"}}`,
	} {
		answer := b.do("owner", http.MethodPut, "/api/pods/p1", body, http.StatusTooManyRequests)
		if !strings.Contains(string(answer), "aggregate CPU quota exceeded") {
			t.Errorf("%s: %s", body, answer)
		}
		if pod := stored(); pod.CPULimit != 1 || pod.MemoryLimitMB != 512 || pod.DisplayName != "One" || pod.BashApprovalPolicy != nil {
			t.Errorf("%s: stored %+v", body, pod)
		}
	}
	// Other settings do not depend on the quota.
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"Two","cpu_limit":1}`, http.StatusOK)
	if pod := stored(); pod.DisplayName != "Two" {
		t.Errorf("stored %+v", pod)
	}
}

// TestSettingsReachTheSandbox: other settings go to it too, as what it knows of the Pod;
// new limits once only.
func TestSettingsReachTheSandbox(t *testing.T) {
	b := newBootAPI(t)
	for _, tc := range []struct {
		body             string
		changed, applied int
	}{
		{`{"display_name":"Two","idle_reap_seconds":77}`, 0, 1},
		{`{"display_name":"Two","cpu_limit":1}`, 1, 1},
	} {
		b.sb.changedPods, b.sb.appliedPods = nil, nil
		if err := json.Unmarshal(b.do("owner", http.MethodPut, "/api/pods/p1", tc.body, http.StatusOK), &b.pod); err != nil {
			t.Fatal(err)
		}
		if len(b.sb.changedPods) != tc.changed || len(b.sb.appliedPods) != tc.applied {
			t.Fatalf("%s: %d changes, applied %d times", tc.body, len(b.sb.changedPods), len(b.sb.appliedPods))
		}
		if got := b.sb.appliedPods[0]; got.IdleReapSeconds != 77 || got.CPULimit != b.pod.CPULimit {
			t.Errorf("%s: applied %+v", tc.body, got)
		}
	}
}

// TestLimitsOutOfRangeAreNotStored: with no maximum set by the operator.
func TestLimitsOutOfRangeAreNotStored(t *testing.T) {
	b := newBootAPI(t)
	for _, limit := range []string{
		`"memory_limit_mb":9223372036854775807`, `"memory_limit_mb":8796093022208`, `"memory_limit_mb":67108865`, `"memory_limit_mb":-1`,
		`"cpu_limit":1e300`, `"cpu_limit":8193`, `"cpu_limit":-1`,
	} {
		answer := b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One",`+limit+`}`, http.StatusBadRequest)
		if !strings.Contains(string(answer), "unlimited") {
			t.Errorf("%s: %s", limit, answer)
		}
		b.do("owner", http.MethodPost, "/api/pods", `{"slug":"new",`+limit+`}`, http.StatusBadRequest)
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":8192,"memory_limit_mb":67108864}`, http.StatusOK)

	// A backup with such limits is restored without them, and says so.
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":0,"memory_limit_mb":0}`, http.StatusOK)
	b.sb.gate = b.srv
	for _, limits := range []string{`"cpu_percent":2,"memory_mb":9223372036854775807`, `"cpu_percent":1e300,"memory_mb":512`, `"cpu_percent":-1,"memory_mb":512`} {
		rec := b.importAs(context.Background(), "", archive(`{"pod":{`+limits+`}}`, map[string]string{"a.txt": "a"}))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "limits of the backup are not valid") {
			t.Errorf("%s: %d %s", limits, rec.Code, rec.Body)
		}
		if pod, err := b.st.GetPod(context.Background(), "p1"); err != nil || pod.CPULimit != 0 || pod.MemoryLimitMB != 0 {
			t.Errorf("%s: stored %v CPUs, %d MiB (%v)", limits, pod.CPULimit, pod.MemoryLimitMB, err)
		}
	}
}

// TestPodCarriesTheCapsOfItsQuota: next to its limits, which stay 0.
func TestPodCarriesTheCapsOfItsQuota(t *testing.T) {
	b := newBootAPI(t)
	caps := func(what string, raw []byte, cpus, memMB any) {
		t.Helper()
		var pod map[string]any
		if err := json.Unmarshal(raw, &pod); err != nil {
			t.Fatal(err)
		}
		if pod["cpu_limit"] != 0.0 || pod["memory_limit_mb"] != 0.0 || pod["quota_cpu_cap"] != cpus || pod["quota_memory_cap_mb"] != memMB {
			t.Errorf("%s: limits %v, %v; caps %v, %v; want caps %v, %v", what, pod["cpu_limit"], pod["memory_limit_mb"], pod["quota_cpu_cap"], pod["quota_memory_cap_mb"], cpus, memMB)
		}
	}
	all := func(cpus, memMB any) {
		t.Helper()
		var list []json.RawMessage
		if err := json.Unmarshal(b.do("owner", http.MethodGet, "/api/pods", "", http.StatusOK), &list); err != nil || len(list) == 0 {
			t.Fatalf("%v, %d Pods", err, len(list))
		}
		caps("list", list[0], cpus, memMB)
		caps("get", b.do("owner", http.MethodGet, "/api/pods/p1", "", http.StatusOK), cpus, memMB)
		caps("put", b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":0,"memory_limit_mb":0}`, http.StatusOK), cpus, memMB)
	}
	all(nil, nil)
	sent := `"cpu_limit":0,"memory_limit_mb":0,"quota_cpu_cap":7,"quota_memory_cap_mb":7}`
	caps("sent by the client", b.do("owner", http.MethodPost, "/api/pods", `{"slug":"new",`+sent, http.StatusCreated), nil, nil)
	caps("sent by the client", b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One",`+sent, http.StatusOK), nil, nil)
	b.sb.quotaCPUs, b.sb.quotaMemMB = 1.5, 768
	all(1.5, 768.0)
}

// TestUserQuotaOutOfRange: a quota that no Pod could use up, and that overflows as a number
// of bytes, is refused; 0 is none.
func TestUserQuotaOutOfRange(t *testing.T) {
	b := newBootAPI(t)
	if _, err := b.st.EnsureUser(context.Background(), "u-admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	for quota, status := range map[string]int{
		`"max_total_cpus":8193`:                                http.StatusBadRequest,
		`"max_total_cpus":1e300`:                               http.StatusBadRequest,
		`"max_total_memory_mb":67108865`:                       http.StatusBadRequest,
		`"max_total_memory_mb":9223372036854775807`:            http.StatusBadRequest,
		`"max_total_cpus":8192,"max_total_memory_mb":67108864`: http.StatusOK,
		`"max_total_cpus":0,"max_total_memory_mb":0`:           http.StatusOK,
	} {
		b.do("admin", http.MethodPut, "/api/admin/users/"+b.pod.OwnerUserID, "{"+quota+"}", status)
		if status == http.StatusOK {
			status = http.StatusCreated
		}
		b.do("admin", http.MethodPost, "/api/admin/invites", "{"+quota+"}", status)
	}
}

// TestQuotaRefusalNamesPodsToTheirOwnerOnly: in the answer to a settings request and in
// the terminal. An editor of the Pod need not know the owner's others.
func TestQuotaRefusalNamesPodsToTheirOwnerOnly(t *testing.T) {
	b := newBootAPI(t)
	full := &model.UserQuotaError{OwnerUserID: "u-owner", OtherPod: "secret", Reason: "nothing is left", Advice: "stop {pod}"}
	b.sb.limitsErr = fmt.Errorf("limits: %w", full)
	put := func() string {
		return string(b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":8}`, http.StatusTooManyRequests))
	}
	if answer := put(); !strings.Contains(answer, `limits: nothing is left: stop Pod \"secret\"`) {
		t.Errorf("owner: %s", answer)
	}
	full.OwnerUserID = "u-other" // a quota that is not theirs
	if answer := put(); !strings.Contains(answer, "limits: nothing is left: stop another Pod of its owner") {
		t.Errorf("not the quota's owner: %s", answer)
	}

	ts := httptest.NewServer(b.srv)
	defer ts.Close()
	const dialer = "ryan@rymcg.tech" // the user of wsTestDial
	ctx := context.Background()
	if _, err := b.st.EnsureUser(ctx, dialer, "ryan", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	if err := b.st.SetPodMember(ctx, "p1", dialer, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	for owner, want := range map[string]string{"u-owner": "stop another Pod of its owner", dialer: `stop Pod "secret"`} {
		full.OwnerUserID = owner
		b.sb.mu.Lock()
		b.sb.serveErr = fmt.Errorf("start: %w", full)
		b.sb.mu.Unlock()
		_, br := wsTestDial(t, ts.URL, "/api/pods/p1/terminal/ws?mode=start")
		if m := wsReadText(t, br); m["type"] != "error" || m["message"] != "start: nothing is left: "+want {
			t.Errorf("terminal, owner %s: %+v", owner, m)
		}
		wsReadClose(t, br)
	}
}

// TestQuotaChangeReachesOpenPages: the user's pages hear of a new quota, nobody else's, and
// the members of the user's own Pods what it is to those.
func TestQuotaChangeReachesOpenPages(t *testing.T) {
	b := newBootAPI(t)
	ctx := context.Background()
	if _, err := b.st.EnsureUser(ctx, "u-admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	// A Pod of someone else that the owner is a member of has another quota.
	if _, err := b.st.CreatePod(ctx, model.Pod{ID: "p2", Slug: "p2", OwnerUserID: "u-outsider", CreatedBy: "u-outsider", SandboxImage: "ratchet-sandbox:latest"}); err != nil {
		t.Fatal(err)
	}
	if err := b.st.SetPodMember(ctx, "p2", "u-owner", model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	b.sb.quotaCPUs = 1.5
	_, owners, stop := b.hub.SubscribeClient("u-owner")
	defer stop()
	_, others, stop2 := b.hub.SubscribeClient("u-outsider")
	defer stop2()
	put := func(body string) {
		req, done := context.WithCancel(ctx) // as net/http does after the answer
		defer done()
		r := httptest.NewRequestWithContext(req, http.MethodPut, "/api/admin/users/u-owner", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-User", "u-admin")
		rec := httptest.NewRecorder()
		b.srv.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// until reads the events up to the one that says the last change is through.
	until := func(events <-chan model.SSEEvent, last func(model.SSEEvent) bool) (seen []string) {
		deadline := time.After(10 * time.Second)
		for {
			select {
			case ev := <-events:
				if last(ev) {
					return seen
				}
				if ev.Type == "account_quota_updated" || ev.Type == "pod_vm_status" {
					seen = append(seen, ev.Type+" "+ev.PodID)
				}
			case <-deadline:
				t.Fatalf("only %v", seen)
			}
		}
	}
	status := func(ev model.SSEEvent) bool {
		st, ok := ev.Payload.(model.PodVMStatus)
		return ok && ev.PodID == "p1" && st.QuotaCPUCap == 1.5
	}
	for _, body := range []string{`{"max_total_cpus":2}`, `{"max_total_memory_mb":1024}`, `{"max_total_cpus":0,"max_total_memory_mb":0}`} {
		put(body)
		if seen := until(owners, status); !slices.Equal(seen, []string{"account_quota_updated "}) {
			t.Errorf("%s: the owner saw %v before the status of p1", body, seen)
		}
	}
	put(`{"max_total_cpus":0,"display_name":"Same quota"}`)
	b.hub.Publish(model.SSEEvent{Type: "test_end"})
	end := func(ev model.SSEEvent) bool { return ev.Type == "test_end" }
	if seen := until(owners, end); len(seen) != 0 {
		t.Errorf("the quota is the same, but the owner saw %v", seen)
	}
	for _, ev := range until(others, end) {
		if ev != "pod_vm_status p1" { // the bare hub does not know the members
			t.Errorf("someone else saw %q", ev)
		}
	}
}

// TestStoredUserQuotaOutOfRange: one from before there were bounds does not keep an admin
// from changing something else of the user, for the form sends the quotas with everything.
func TestStoredUserQuotaOutOfRange(t *testing.T) {
	b := newBootAPI(t)
	ctx := context.Background()
	if _, err := b.st.EnsureUser(ctx, "u-admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	user, err := b.st.GetUser(ctx, "u-owner")
	if err != nil {
		t.Fatal(err)
	}
	user.MaxTotalCPUs, user.MaxTotalMemoryMB = 9999, 100000000
	if _, err := b.st.UpdateUserAdmin(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body   string
		status int
		cpus   float64
		memMB  int64
	}{
		{`{"role":"admin","max_total_cpus":9999,"max_total_memory_mb":100000000}`, http.StatusOK, 9999, 100000000},
		{`{"disabled":true}`, http.StatusOK, 9999, 100000000},
		{`{"max_total_cpus":9998,"max_total_memory_mb":100000000}`, http.StatusBadRequest, 9999, 100000000},
		{`{"max_total_cpus":9999,"max_total_memory_mb":100000001}`, http.StatusBadRequest, 9999, 100000000},
		{`{"max_total_cpus":2,"max_total_memory_mb":100000000}`, http.StatusOK, 2, 100000000},
		{`{"max_total_cpus":9999}`, http.StatusBadRequest, 2, 100000000},
		{`{"max_total_memory_mb":0}`, http.StatusOK, 2, 0},
	} {
		b.do("admin", http.MethodPut, "/api/admin/users/u-owner", tc.body, tc.status)
		if u, err := b.st.GetUser(ctx, "u-owner"); err != nil || u.MaxTotalCPUs != tc.cpus || u.MaxTotalMemoryMB != tc.memMB {
			t.Errorf("after %s: %v CPUs, %d MiB, %v", tc.body, u.MaxTotalCPUs, u.MaxTotalMemoryMB, err)
		}
	}
}

// TestLimitsNotAppliedIsNotADatabaseError: the user reads that the engine failed, and an
// admin's log says the same.
func TestLimitsNotAppliedIsNotADatabaseError(t *testing.T) {
	b := newBootAPI(t)
	b.serveWith(b.st, b.sb)
	b.sb.limitsErr = fmt.Errorf("%w (docker: HTTP 500)", model.ErrLimitsNotApplied)
	answer := string(b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1}`, http.StatusInternalServerError))
	if !strings.Contains(answer, b.sb.limitsErr.Error()) {
		t.Errorf("answer %s", answer)
	}
	entries := b.logs.List()
	if len(entries) != 1 {
		t.Fatalf("log: %+v", entries)
	}
	if e := entries[0]; e.Source != "sandbox" || e.Level != "warn" || e.PodID != "p1" || e.Details != b.sb.limitsErr.Error() || strings.Contains(e.Message, "atabase") {
		t.Errorf("log: %+v", e)
	}
}

// bodyAfter is a request body that is there once before has run. A handler reads it after the
// Pod.
type bodyAfter struct {
	io.Reader
	before func()
}

func (b *bodyAfter) Read(p []byte) (int, error) {
	if run := b.before; run != nil {
		b.before = nil
		run()
	}
	return b.Reader.Read(p)
}

// TestLimitsSavedMeanwhileStay: a settings request leaves a limit that it does not name as
// it is, also one that another request stores after this one has read the Pod.
func TestLimitsSavedMeanwhileStay(t *testing.T) {
	for _, tc := range []struct {
		body  string
		cpus  float64
		memMB int64
	}{
		{`{"display_name":"Two"}`, 2, 1024},
		{`{"display_name":"Two","cpu_limit":3}`, 3, 1024},
		{`{"display_name":"Two","memory_limit_mb":300}`, 2, 300},
		{`{"display_name":"Two","cpu_limit":3,"memory_limit_mb":300}`, 3, 300},
		{`{"display_name":"Two","cpu_limit":1,"memory_limit_mb":512}`, 2, 1024}, // as it was
		{`{"display_name":"Two","cpu_limit":1,"memory_limit_mb":300}`, 2, 300},
		{`{"display_name":"Two","cpu_limit":3,"memory_limit_mb":512}`, 3, 1024},
		{`{"display_name":"Two","cpu_limit":1,"memory_limit_mb":512,"bash_approval_policy":{"mode":"rules"}}`, 2, 1024},
		{`{"display_name":"Two","bash_approval_policy":{"mode":"rules"}}`, 2, 1024},
		{`{"display_name":"Two","cpu_limit":3,"bash_approval_policy":{"mode":"rules"}}`, 3, 1024},
	} {
		b := newBootAPI(t)
		put := func(body io.Reader) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPut, "/api/pods/p1", body)
			req.Header.Set("X-Forwarded-User", "u-owner")
			rec := httptest.NewRecorder()
			if b.srv.ServeHTTP(rec, req); rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", tc.body, rec.Code, rec.Body)
			}
		}
		put(strings.NewReader(`{"display_name":"One","cpu_limit":1,"memory_limit_mb":512}`))
		put(&bodyAfter{strings.NewReader(tc.body), func() {
			put(strings.NewReader(`{"display_name":"One","cpu_limit":2,"memory_limit_mb":1024}`))
		}})
		pod, err := b.st.GetPod(context.Background(), "p1")
		if err != nil {
			t.Fatal(err)
		}
		if pod.CPULimit != tc.cpus || pod.MemoryLimitMB != tc.memMB || pod.DisplayName != "Two" {
			t.Errorf("%s: stored %v CPUs, %d MiB, %q; want %v, %d", tc.body, pod.CPULimit, pod.MemoryLimitMB, pod.DisplayName, tc.cpus, tc.memMB)
		}
	}
}

// TestLimitsChangedAtTheSameTime: of two requests that each change one limit both count.
func TestLimitsChangedAtTheSameTime(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1,"memory_limit_mb":512}`, http.StatusOK)
	arrived, answered := make(chan struct{}), make(chan int, 1)
	b.sb.onLimits = func(pod model.Pod) {
		if pod.CPULimit != 3 || pod.MemoryLimitMB != 512 {
			close(arrived)
			return
		}
		go func() {
			req := httptest.NewRequest(http.MethodPut, "/api/pods/p1", strings.NewReader(`{"display_name":"One","memory_limit_mb":1024}`))
			req.Header.Set("X-Forwarded-User", "u-owner")
			rec := httptest.NewRecorder()
			b.srv.ServeHTTP(rec, req)
			answered <- rec.Code
		}()
		select {
		case <-arrived: // it did not wait, and knows the old CPUs
			answered <- <-answered // it is stored
		case <-time.After(150 * time.Millisecond):
		}
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":3}`, http.StatusOK)
	if code := <-answered; code != http.StatusOK {
		t.Fatal(code)
	}
	pod, err := b.st.GetPod(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if pod.CPULimit != 3 || pod.MemoryLimitMB != 1024 {
		t.Errorf("stored %v CPUs, %d MiB; want 3, 1024", pod.CPULimit, pod.MemoryLimitMB)
	}
}

// TestApprovalModeDoesNotWaitForTheEngine: while the engine hangs on new limits, whoever
// waits for those does not keep the Pod's approval mode from being changed.
func TestApprovalModeDoesNotWaitForTheEngine(t *testing.T) {
	type waiter struct {
		name  string
		waits bool // until the engine answers
		cpus  float64
		memMB int64
		run   func(b *bootAPI) error
	}
	put := func(b *bootAPI, path, body string) error {
		req := httptest.NewRequest(http.MethodPut, "/api/pods/p1"+path, strings.NewReader(body))
		req.Header.Set("X-Forwarded-User", "u-owner")
		rec := httptest.NewRecorder()
		if b.srv.ServeHTTP(rec, req); rec.Code != http.StatusOK {
			return fmt.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
		return nil
	}
	merge := func(cpus float64, memMB int64) func(b *bootAPI) error {
		return func(b *bootAPI) error {
			return b.srv.MergePodArchiveSettings(context.Background(), "p1", cpus, memMB, "x")
		}
	}
	for _, w := range []waiter{
		{"an import with limits", true, 2, 900, merge(9, 900)},
		{"an import without limits", false, 2, 0, merge(0, 0)},
		{"an import with limits that are not valid", false, 2, 0, merge(-1, 900)},
		{"a memory limit", true, 2, 300, func(b *bootAPI) error { return put(b, "", `{"display_name":"Two","memory_limit_mb":300}`) }},
		{"a memory limit and a mode", true, 2, 300, func(b *bootAPI) error {
			return put(b, "", `{"display_name":"Two","memory_limit_mb":300,"bash_approval_policy":{"mode":"all"}}`)
		}},
		{"a name", false, 2, 0, func(b *bootAPI) error { return put(b, "", `{"display_name":"Two"}`) }},
		{"the web's dialog", false, 2, 0, func(b *bootAPI) error {
			return put(b, "", `{"display_name":"Two","cpu_limit":0,"memory_limit_mb":0}`)
		}},
		{"a mode in the web's dialog", false, 2, 0, func(b *bootAPI) error {
			if err := put(b, "", `{"display_name":"Two","cpu_limit":0,"memory_limit_mb":0,"bash_approval_policy":{"mode":"all"}}`); err != nil {
				return err
			}
			pod, err := b.st.GetPod(context.Background(), "p1")
			if err == nil && (pod.BashApprovalPolicy == nil || pod.BashApprovalPolicy.Mode != "all") {
				err = fmt.Errorf("answered, but the mode is %+v", pod.BashApprovalPolicy)
			}
			return err
		}},
	} {
		t.Run(w.name, func(t *testing.T) {
			b := newBootAPI(t)
			asked, answer := make(chan struct{}), make(chan struct{})
			var once sync.Once
			b.sb.onLimits = func(model.Pod) { once.Do(func() { close(asked); <-answer }) }
			release := sync.OnceFunc(func() { close(answer) })
			defer release()
			start := func(f func() error) chan error {
				done := make(chan error, 1)
				go func() { done <- f() }()
				return done
			}
			ends := func(what string, done chan error) {
				t.Helper()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("%s: %v", what, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("%s waits", what)
				}
			}
			first := start(func() error { return put(b, "", `{"display_name":"One","cpu_limit":2}`) })
			<-asked
			second := start(func() error { return w.run(b) })
			if w.waits {
				select {
				case err := <-second:
					t.Fatalf("did not wait: %v", err)
				case <-time.After(150 * time.Millisecond):
				}
			} else {
				ends(w.name, second)
			}
			ends("the mode", start(func() error { return put(b, "/bash-approval-policy", `{"mode":"all"}`) }))
			pod, err := b.st.GetPod(context.Background(), "p1")
			if err != nil {
				t.Fatal(err)
			}
			if pod.BashApprovalPolicy == nil || pod.BashApprovalPolicy.Mode != "all" {
				t.Errorf("mode %+v", pod.BashApprovalPolicy)
			}
			release()
			ends("the first", first)
			if w.waits {
				ends(w.name, second)
			}
			if pod, err = b.st.GetPod(context.Background(), "p1"); err != nil {
				t.Fatal(err)
			}
			if pod.CPULimit != w.cpus || pod.MemoryLimitMB != w.memMB || pod.BashApprovalPolicy == nil {
				t.Errorf("stored %v CPUs, %d MiB, mode %+v; want %v, %d", pod.CPULimit, pod.MemoryLimitMB, pod.BashApprovalPolicy, w.cpus, w.memMB)
			}
		})
	}
}

// TestDialogLeavesTheLimitsAlone: a save in the web's dialog that changes no limit asks the
// engine for none. One that does stores all or nothing.
func TestDialogLeavesTheLimitsAlone(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1,"memory_limit_mb":512}`, http.StatusOK)
	b.sb.changedPods, b.sb.limitsErr = nil, fmt.Errorf("%w: hung", model.ErrLimitsNotApplied)
	mode := func() string {
		pod, err := b.st.GetPod(context.Background(), "p1")
		if err != nil {
			t.Fatal(err)
		}
		if pod.CPULimit != 1 || pod.MemoryLimitMB != 512 {
			t.Errorf("stored %v CPUs, %d MiB", pod.CPULimit, pod.MemoryLimitMB)
		}
		if pod.BashApprovalPolicy == nil {
			return ""
		}
		return pod.BashApprovalPolicy.Mode
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":2,"memory_limit_mb":512,"bash_approval_policy":{"mode":"all"}}`, http.StatusInternalServerError)
	if got := mode(); got != "" || len(b.sb.changedPods) != 1 {
		t.Errorf("with a new limit: mode %q, %d changes", got, len(b.sb.changedPods))
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1,"memory_limit_mb":512,"bash_approval_policy":{"mode":"all"}}`, http.StatusOK)
	if got := mode(); got != "all" || len(b.sb.changedPods) != 1 {
		t.Errorf("with the limits as stored: mode %q, %d changes", got, len(b.sb.changedPods))
	}
}
