package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// request asks as the user, from any goroutine.
func (b *bootAPI) request(user, method, path string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("X-Forwarded-User", "u-"+user)
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	return rec
}

func (b *bootAPI) addAdmin() {
	b.t.Helper()
	if _, err := b.st.EnsureUser(context.Background(), "u-admin", "admin", model.UserRoleAdmin); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bootAPI) stored(podID string) model.Pod {
	b.t.Helper()
	pod, err := b.st.GetPod(context.Background(), podID)
	if err != nil {
		b.t.Fatal(err)
	}
	return pod
}

// beforeWrites is a store that calls hook before each write of a Pod's settings.
type beforeWrites struct {
	*failingClearStore
	hook func()
}

func (s *beforeWrites) EditPod(ctx context.Context, id string, edit func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	s.hook()
	return s.failingClearStore.EditPod(ctx, id, edit)
}

func (s *beforeWrites) SetPodSandboxImage(ctx context.Context, id, image, by string) (model.Pod, error) {
	s.hook()
	return s.failingClearStore.SetPodSandboxImage(ctx, id, image, by)
}

func (s *beforeWrites) ReorderPodsForUser(ctx context.Context, userID string, ids []string) error {
	s.hook()
	return s.failingClearStore.ReorderPodsForUser(ctx, userID, ids)
}

// podWriter is a request that changes settings of a Pod.
type podWriter struct {
	name, user, method, path, body string // %s: the Pod's id
	lock                           string // what it holds while it writes: who needs it too waits
}

// podWriters has every request that changes settings of a Pod, PUT /api/pods/{id} once for
// each. No two write the same value.
var podWriters = []podWriter{
	{"name", "owner", "PUT", "/api/pods/%s", `{"display_name":"Two"}`, ""},
	{"cpus", "owner", "PUT", "/api/pods/%s", `{"cpu_limit":2}`, "limits"},
	{"memory", "owner", "PUT", "/api/pods/%s", `{"memory_limit_mb":2048}`, "limits"},
	{"env", "owner", "PUT", "/api/pods/%s", `{"env":{"A":"put"}}`, ""},
	{"no env", "owner", "PUT", "/api/pods/%s", `{"env":{}}`, ""},
	{"packages", "owner", "PUT", "/api/pods/%s", `{"extra_packages":["put"]}`, ""},
	{"no packages", "owner", "PUT", "/api/pods/%s", `{"extra_packages":[]}`, ""},
	{"egress", "owner", "PUT", "/api/pods/%s", `{"egress_policy":{"mode":"standard","allow_hosts":[]}}`, ""},
	{"policy", "owner", "PUT", "/api/pods/%s", `{"bash_approval_policy":{"mode":"all"}}`, "policy"},
	{"skills", "owner", "PUT", "/api/pods/%s", `{"disabled_skills":["put"]}`, ""},
	{"ssh", "owner", "PUT", "/api/pods/%s", `{"ssh_enabled":false}`, ""},
	{"speech", "owner", "PUT", "/api/pods/%s", `{"speech_enabled":false}`, ""},
	{"idle", "owner", "PUT", "/api/pods/%s", `{"idle_reap_seconds":77}`, ""},
	{"position", "owner", "PUT", "/api/pods/%s", `{"sort_order":77}`, ""},
	{"image", "admin", "PUT", "/api/pods/%s", `{"sandbox_image":"example.org/put:1"}`, ""},
	{"privileged", "admin", "PUT", "/api/pods/%s", `{"privileged":false}`, ""},
	{"messages", "admin", "PUT", "/api/pods/%s", `{"allow_privileged_messages":false}`, ""},
	{"messengers", "admin", "PUT", "/api/pods/%s", `{"allowed_privileged_pods":["put"]}`, ""},
	{"firewall", "owner", "PUT", "/api/pods/%s/firewall", `{"mode":"offline"}`, ""},
	{"approval policy", "owner", "PUT", "/api/pods/%s/bash-approval-policy", `{"mode":"rules","rules":[{"pattern":"put *","action":"ask"}]}`, "policy"},
	{"build", "owner", "POST", "/api/pods/%s/packages/build", `{"packages":["built"]}`, ""},
	{"rebuild", "owner", "POST", "/api/pods/%s/packages/build", `{}`, ""},
	{"image reset", "owner", "POST", "/api/pods/%s/sandbox-image/reset", `{}`, ""},
	{"image set", "admin", "PUT", "/api/admin/pods/%s/sandbox-image", `{"sandbox_image":"example.org/admin:1"}`, ""},
	{"image approve", "admin", "POST", "/api/admin/pods/%s/sandbox-image/approve", `{"sandbox_image":"example.org/first:1"}`, ""},
	{"order", "owner", "PUT", "/api/pods/order", `{"pod_ids":["%s"]}`, ""},
	{"import", "owner", "POST", "/api/pods/%s/workspace/import", archive(`{"pod":{"env":{"A":"archive"},"extra_packages":["archive"],`+
		`"egress_policy":{"mode":"strict"},"disabled_skills":["archive"],"cpu_limit":1.5,"memory_limit_mb":1500}}`, map[string]string{"a.txt": "a"}), "all"},
}

// TestNoSettingIsLost: of two requests that change settings of a Pod at the same time each
// keeps what the other stored. The first waits before it reads its body, which is after it
// read the Pod, or before one of its writes, and the second is done meanwhile. The Pod is
// then as if one had come after the other: mostly the second first, but the first if what it
// asks for was there already when it came, or was written before the second.
func TestNoSettingIsLost(t *testing.T) {
	const parts = 6 // at the same time: it is slow with the race detector
	for part := range parts {
		t.Run(fmt.Sprint(part), func(t *testing.T) {
			t.Parallel()
			noSettingIsLost(t, func(i int) bool { return i%parts == part })
		})
	}
}

// noSettingIsLost tries the writers whose index is mine as the first.
func noSettingIsLost(t *testing.T, mine func(i int) bool) {
	b := newBootAPI(t)
	b.addAdmin()
	st := &beforeWrites{b.fst, func() {}}
	b.serveWith(st, b.sb)
	ctx := context.Background()
	full := model.Pod{DisplayName: "One", ExtraPackages: []string{"first"}, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeStrict},
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "rules"}, Env: map[string]string{"A": "first"}, DisabledSkills: []string{"first"},
		Privileged: true, AllowPrivilegedMessages: true, AllowedPrivilegedPods: []string{"first"}, IdleReapSeconds: 60, CPULimit: 1, MemoryLimitMB: 1024,
		SSHEnabled: true, SpeechEnabled: true, SortOrder: 50}
	empty := model.Pod{DisplayName: "One", IdleReapSeconds: 60, SortOrder: 50}

	pods := 0
	// run returns the Pod after do, which gets its id, and the answers of the requests.
	run := func(start model.Pod, do func(id string)) (after model.Pod) {
		t.Helper()
		pods++
		start.ID = fmt.Sprintf("m%d", pods)
		pod := b.newPod(start)
		if err := b.st.SetPodMember(ctx, pod.ID, "u-admin", model.PodRoleOwner); err != nil {
			t.Fatal(err)
		}
		if _, err := b.st.SetPodSandboxImage(ctx, pod.ID, "example.org/first:1", ""); err != nil {
			t.Fatal(err)
		}
		do(pod.ID)
		after = b.stored(pod.ID)
		if err := b.st.DeletePod(ctx, pod.ID); err != nil {
			t.Fatal(err)
		}
		after.ID, after.Slug, after.CreatedAt = "", "", time.Time{}
		return after
	}
	send := func(w podWriter, id string, meanwhile func()) int {
		body := &bodyAfter{strings.NewReader(strings.ReplaceAll(w.body, "%s", id)), meanwhile}
		return b.request(w.user, w.method, strings.ReplaceAll(w.path, "%s", id), body).Code
	}

	cases, pairs := 0, 0
	for name, start := range map[string]model.Pod{"full": full, "empty": empty} {
		untouched := run(start, func(string) {})
		for i, w := range podWriters {
			if !mine(i) {
				continue
			}
			var code int
			alone := run(start, func(id string) { code = send(w, id, nil) })
			fills := strings.HasPrefix(w.name, "no ") || w.name == "import" || slices.Contains([]string{"ssh", "speech", "privileged", "messages"}, w.name)
			if want := w.name != "rebuild" && !(fills && (name == "full") == (w.name == "import")); code != 200 || reflect.DeepEqual(alone, untouched) == want {
				t.Errorf("%s: %s: %d, changed the Pod: %v, want %v", name, w.name, code, !want, want)
			}
		}
		for i, first := range podWriters {
			if !mine(i) {
				continue
			}
			for _, second := range podWriters {
				if first.name == second.name || name == "empty" && first.name != "import" && second.name != "import" {
					continue
				}
				pairs++
				var wantCodes, codes [2]int
				want := run(start, func(id string) {
					wantCodes[1] = send(second, id, nil)
					wantCodes[0] = send(first, id, nil)
				})
				inOrder := func(got model.Pod) bool {
					var c [2]int
					return reflect.DeepEqual(got, run(start, func(id string) {
						c[0] = send(first, id, nil)
						c[1] = send(second, id, nil)
					})) && c == codes
				}
				check := func(when string, got model.Pod) {
					t.Helper()
					cases++
					if (!reflect.DeepEqual(got, want) || codes != wantCodes) && !inOrder(got) {
						g, _ := json.Marshal(got)
						w, _ := json.Marshal(want)
						t.Errorf("%s: %s, and %s %s: answers %v, want %v\n got %s (image by %q)\nwant %s (image by %q)",
							name, first.name, second.name, when, codes, wantCodes, g, got.SandboxImageSetBy, w, want.SandboxImageSetBy)
					}
				}
				// The reset reads none. The import writes long after it, and the fake lets nobody
				// else in while it reads.
				if first.name != "image reset" && first.name != "import" {
					check("before it reads its body", run(start, func(id string) {
						codes[0] = send(first, id, func() { codes[1] = send(second, id, nil) })
					}))
				}
				if first.lock != "" && (first.lock == second.lock || second.lock == "all") || first.lock == "all" && second.lock != "" {
					continue // the second would wait for the first
				}
				for nth, more := 1, true; more; nth++ {
					more = false
					got := run(start, func(id string) {
						writes := 0
						st.hook = func() {
							if writes++; writes == nth {
								more = true
								codes[1] = send(second, id, nil)
							}
						}
						codes[0] = send(first, id, nil)
						st.hook = func() {}
					})
					if more {
						check(fmt.Sprintf("before its write %d", nth), got)
					}
				}
			}
		}
	}
	if cases < pairs {
		t.Errorf("only %d cases of %d pairs", cases, pairs)
	}
	t.Logf("%d cases of %d pairs", cases, pairs)
}

// TestHungSaveOverwritesNothing: new limits wait for the engine, and what is saved in the
// meantime stays, also what the waiting request's page sent along as it knew it.
func TestHungSaveOverwritesNothing(t *testing.T) {
	const page = `{"display_name":"p1","env":{"A":"old"},"extra_packages":["old"],"egress_policy":{"mode":"standard"},` +
		`"privileged":false,"allow_privileged_messages":false,"allowed_privileged_pods":[],"disabled_skills":[]`
	for _, body := range []string{`{"cpu_limit":2}`, page + `,"cpu_limit":2}`} {
		b := newBootAPI(t)
		b.addAdmin()
		b.do("owner", "PUT", "/api/pods/p1", page+"}", 200)
		asked, free, answer := make(chan struct{}), make(chan struct{}), make(chan int)
		b.sb.onLimits = func(model.Pod) {
			close(asked)
			<-free
		}
		go func() { answer <- b.request("owner", "PUT", "/api/pods/p1", strings.NewReader(body)).Code }()
		<-asked
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200)
		b.do("owner", "PUT", "/api/pods/p1", `{"env":{"A":"new"},"display_name":"New","disabled_skills":["x"]}`, 200)
		b.do("owner", "POST", "/api/pods/p1/packages/build", `{"packages":["new"]}`, 200)
		if err := b.st.SetPodMember(context.Background(), "p1", "u-admin", model.PodRoleOwner); err != nil {
			t.Fatal(err)
		}
		b.do("admin", "PUT", "/api/pods/p1", `{"privileged":true,"allow_privileged_messages":true,"allowed_privileged_pods":["y"]}`, 200)
		want := b.stored("p1")
		want.CPULimit = 2
		close(free)
		if code := <-answer; code != 200 {
			t.Fatal(code)
		}
		if got := b.stored("p1"); !reflect.DeepEqual(got, want) || got.EgressPolicy.Mode != "offline" || got.Env["A"] != "new" || !got.Privileged {
			t.Errorf("%s\n got %+v\nwant %+v", body, got, want)
		}
	}
}

// TestAbsentSettingsAreUnchanged: a request changes only what it names, and an empty value is
// a value.
func TestAbsentSettingsAreUnchanged(t *testing.T) {
	b := newBootAPI(t)
	b.addAdmin()
	if err := b.st.SetPodMember(context.Background(), "p1", "u-admin", model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}
	b.do("admin", "PUT", "/api/pods/p1", `{"display_name":"One","env":{"A":"1"},"extra_packages":["jq"],"egress_policy":{"mode":"strict"},`+
		`"bash_approval_policy":{"mode":"all"},"disabled_skills":["x"],"privileged":true,"allow_privileged_messages":true,"allowed_privileged_pods":["y"],`+
		`"idle_reap_seconds":90,"cpu_limit":1,"memory_limit_mb":512,"ssh_enabled":true,"speech_enabled":true,"sort_order":7,"sandbox_image":"example.org/a:1"}`, 200)
	want := b.stored("p1")
	if want.SandboxImageSetBy != "u-admin" || !want.Privileged || want.SortOrder != 7 || !want.SpeechEnabled {
		t.Fatalf("%+v", want)
	}
	is := func(what string) {
		t.Helper()
		if got := b.stored("p1"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", what, got, want)
		}
	}
	for _, body := range []string{`{}`, `{"display_name":null,"env":null,"extra_packages":null,"egress_policy":null,"bash_approval_policy":null,"disabled_skills":null,` +
		`"privileged":null,"allow_privileged_messages":null,"allowed_privileged_pods":null,"cpu_limit":null,"memory_limit_mb":null,"ssh_enabled":null,"speech_enabled":null}`,
		`{"idle_reap_seconds":0,"sort_order":0,"sandbox_image":""}`} {
		for _, user := range []string{"admin", "owner"} {
			b.do(user, "PUT", "/api/pods/p1", body, 200)
			is(user + " " + body)
		}
	}
	b.do("owner", "PUT", "/api/pods/p1", `{"display_name":" ","env":{},"extra_packages":[],"disabled_skills":[],"cpu_limit":0,"memory_limit_mb":0,"ssh_enabled":false}`, 200)
	want.DisplayName, want.Env, want.ExtraPackages, want.DisabledSkills, want.CPULimit, want.MemoryLimitMB, want.SSHEnabled = "p1", b.stored("p1").Env, nil, b.stored("p1").DisabledSkills, 0, 0, false
	is("emptied")
	if len(want.Env)+len(want.DisabledSkills) != 0 {
		t.Errorf("kept %v, %v", want.Env, want.DisabledSkills)
	}
	b.do("admin", "PUT", "/api/pods/p1", `{"privileged":false,"allow_privileged_messages":false,"allowed_privileged_pods":[]}`, 200)
	if got := b.stored("p1"); got.Privileged || got.AllowPrivilegedMessages || len(got.AllowedPrivilegedPods) != 0 {
		t.Errorf("not emptied: %+v", got)
	}
}

// TestWhoChangesPrivilege: only an admin changes whether a Pod is privileged. A request of its
// owner to make it so is refused and changes nothing; one to end it, which a page sends that
// does not offer the setting, saves the rest. Who may message the Pod is the owner's to say.
func TestWhoChangesPrivilege(t *testing.T) {
	b := newBootAPI(t)
	b.addAdmin()
	if err := b.st.SetPodMember(context.Background(), "p1", "u-admin", model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}
	put := func(user, body string, code int, want model.Pod) {
		t.Helper()
		raw := b.do(user, "PUT", "/api/pods/p1", body, code)
		if got := b.stored("p1"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s\n got %+v\nwant %+v", user, body, got, want)
		}
		var answer model.Pod
		if code == http.StatusOK && (json.Unmarshal(raw, &answer) != nil || answer.Privileged != want.Privileged || answer.DisplayName != want.DisplayName) {
			t.Errorf("%s: %s: answered %s", user, body, raw)
		}
	}
	want := b.stored("p1")
	put("owner", `{"display_name":"no","privileged":true}`, http.StatusForbidden, want)
	want.DisplayName = "a"
	put("owner", `{"display_name":"a","privileged":false}`, http.StatusOK, want)
	want.Privileged = true
	want.PrivilegedRestartNeeded = true
	put("admin", `{"privileged":true}`, http.StatusOK, want)
	for _, body := range []string{`{"display_name":"b"}`, `{"display_name":"c","privileged":false}`, `{"display_name":"d","privileged":true}`} {
		want.DisplayName = body[17:18]
		put("owner", body, http.StatusOK, want)
	}
	want.AllowPrivilegedMessages, want.AllowedPrivilegedPods = true, []string{"y"}
	put("owner", `{"privileged":false,"allow_privileged_messages":true,"allowed_privileged_pods":["y"]}`, http.StatusOK, want)
	want.AllowPrivilegedMessages, want.AllowedPrivilegedPods = false, []string{}
	put("owner", `{"allow_privileged_messages":false,"allowed_privileged_pods":[]}`, http.StatusOK, want)
	want.Privileged = false
	want.PrivilegedRestartNeeded = false
	put("admin", `{"privileged":false}`, http.StatusOK, want)
}

// firewallHook is a sandbox that calls hook with each firewall policy to apply.
type firewallHook struct {
	*bootFakeSandbox
	hook      func(ctx context.Context, pod model.Pod) error
	takenBack []string
	reset     bool   // PodFirewallTakenBack wants one
	again     error  // of PodFirewallTakenBack
	rules     string // the mode that the container has, if managed
	st        model.Store
	loaded    func()       // called by a managed one between the engine's work and its answer
	limits    func() error // called before a change of the limits is saved, and can refuse it
}

func (f *firewallHook) ChangePodLimits(ctx context.Context, pod model.Pod, save func(context.Context) (model.Pod, error)) (model.Pod, error) {
	if f.limits != nil {
		if err := f.limits(); err != nil {
			return model.Pod{}, err
		}
	}
	return f.bootFakeSandbox.ChangePodLimits(ctx, pod, save)
}

func (f *firewallHook) PodFirewallTakenBack(ctx context.Context, pod model.Pod, failed *model.PodEgressPolicy) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takenBack = append(f.takenBack, "back to "+pod.EgressPolicy.Mode+" from "+failed.Mode)
	if ctx.Err() != nil {
		f.takenBack = append(f.takenBack, "too late")
	}
	if f.st != nil {
		if stored, err := f.st.GetPod(ctx, pod.ID); err != nil || !model.EqualEgressPolicy(stored.EgressPolicy, pod.EgressPolicy) {
			return false, err
		}
		f.rules = pod.EgressPolicy.Mode
	}
	return f.reset, f.again
}

func (f *firewallHook) ApplyPodFirewall(ctx context.Context, pod model.Pod) (bool, bool, error) {
	return true, false, f.hook(ctx, pod)
}

// firewallPaths are the two requests that change the firewall, with their body for a mode.
var firewallPaths = map[string]string{"/api/pods/p1/firewall": `{"mode":"%s"}`, "/api/pods/p1": `{"egress_policy":{"mode":"%s"}}`}

func (b *bootAPI) firewallIs(what, mode string) {
	b.t.Helper()
	if got := b.stored("p1").EgressPolicy; got == nil && mode != "" || got != nil && got.Mode != mode {
		b.t.Errorf("%s: stored %+v, want %q", what, got, mode)
	}
}

// TestFailedFirewallsGoBack: requests that store a policy and then fail to apply it, or not,
// in every order. The Pod ends with the policy that was applied last, and if none was with
// the one from before them all; only what the requests themselves stored is taken back.
func TestFailedFirewallsGoBack(t *testing.T) {
	type step struct {
		who int
		ok  bool
	}
	for path, body := range firewallPaths {
		for _, tc := range []struct {
			modes []string // stored in this order
			ends  []step
			want  string
		}{
			{[]string{"offline"}, []step{{0, false}}, "strict"},
			{[]string{"offline"}, []step{{0, true}}, "offline"},
			{[]string{"offline", "offline"}, []step{{1, true}, {0, false}}, "offline"},
			{[]string{"offline", "offline"}, []step{{0, true}, {1, false}}, "offline"},
			{[]string{"offline", "offline"}, []step{{0, false}, {1, true}}, "offline"},
			{[]string{"offline", "offline"}, []step{{0, false}, {1, false}}, "strict"},
			{[]string{"offline", "offline"}, []step{{1, false}, {0, false}}, "strict"},
			{[]string{"standard", "offline"}, []step{{0, false}, {1, false}}, "strict"},
			{[]string{"standard", "offline"}, []step{{1, false}, {0, false}}, "strict"},
			{[]string{"standard", "offline"}, []step{{1, true}, {0, false}}, "offline"},
			{[]string{"offline", "standard"}, []step{{0, true}, {1, false}}, "offline"},
			{[]string{"standard", "offline", "standard"}, []step{{1, false}, {0, false}, {2, false}}, "strict"},
			{[]string{"standard", "offline", "standard"}, []step{{1, true}, {0, false}, {2, false}}, "offline"},
			{[]string{"standard", "offline", "standard"}, []step{{2, false}, {1, true}, {0, false}}, "offline"},
		} {
			b := newBootAPI(t)
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
			sb := &firewallHook{bootFakeSandbox: b.sb}
			b.serveWith(b.fst, sb)
			arrived := make(chan chan error)
			sb.hook = func(context.Context, model.Pod) error {
				answer := make(chan error)
				arrived <- answer
				return <-answer
			}
			var engine []chan error
			var answers []chan *httptest.ResponseRecorder
			for _, mode := range tc.modes {
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- b.request("owner", "PUT", path, strings.NewReader(fmt.Sprintf(body, mode))) }()
				select {
				case e := <-arrived:
					engine, answers = append(engine, e), append(answers, answer)
				case rec := <-answer:
					t.Fatalf("%s %v: %s was not applied, answered %d %s", path, tc.modes, mode, rec.Code, rec.Body)
				}
			}
			what := fmt.Sprintf("%s %v %v", path, tc.modes, tc.ends)
			last := len(tc.modes) - 1
			for _, end := range tc.ends {
				if end.ok {
					engine[end.who] <- nil
				} else {
					engine[end.who] <- errors.New("no engine")
				}
				rec := <-answers[end.who]
				if want := map[bool]int{true: 200, false: 500}[end.ok]; rec.Code != want {
					t.Errorf("%s: %d answered %d %s", what, end.who, rec.Code, rec.Body)
				}
				// The one stored last says that it was taken back by saying nothing else.
				stays := "changed by another request, which stays"
				if tc.modes[end.who] == tc.modes[last] {
					stays = "the policy stays stored, since another request has sent the same one"
				}
				if says := strings.Contains(rec.Body.String(), stays); end.who == last && says || end.who < last && end == tc.ends[0] && says == end.ok {
					t.Errorf("%s: %d answered %s", what, end.who, rec.Body)
				}
			}
			b.firewallIs(what, tc.want)
			// Nothing of them is left over: a new one that fails goes back to that.
			sb.hook = func(context.Context, model.Pod) error { return errors.New("no engine") }
			b.do("owner", "PUT", path, fmt.Sprintf(body, map[string]string{"strict": "offline", "offline": "standard"}[tc.want]), 500)
			b.firewallIs(what+", and another", tc.want)
		}
	}
}

// TestFailedFirewallGoesBackToTheOneBefore: that is what was stored when the request was
// saved, not when it came, and also when its client has left. If the store does not take it
// back, the answer says so.
func TestFailedFirewallGoesBackToTheOneBefore(t *testing.T) {
	for path, body := range firewallPaths {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
		st, sb := &beforeWrites{b.fst, func() {}}, &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(st, sb)
		sb.hook = func(_ context.Context, pod model.Pod) error {
			if pod.EgressPolicy.Mode == model.EgressModeOffline {
				return nil
			}
			return errors.New("no engine")
		}
		rec := b.request("owner", "PUT", path, &bodyAfter{strings.NewReader(fmt.Sprintf(body, "strict")), func() {
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200)
		}})
		if rec.Code != 500 {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
		b.firewallIs(path+": stored after it came", "offline")

		ctx, leave := context.WithCancel(context.Background())
		sb.hook = func(ctx context.Context, _ model.Pod) error {
			leave()
			return ctx.Err()
		}
		if code := b.put(ctx, path, fmt.Sprintf(body, "strict")); code == 200 {
			t.Errorf("%s: %d although its client left", path, code)
		}
		b.firewallIs(path+": the client left", "offline")
		if want := "[back to offline from strict back to offline from strict]"; fmt.Sprint(sb.takenBack) != want {
			t.Errorf("%s: the sandbox was told %v, want %s", path, sb.takenBack, want)
		}

		sb.hook = func(context.Context, model.Pod) error {
			b.fst.failEdit.Store(true)
			return errors.New("no engine")
		}
		if raw := b.do("owner", "PUT", path, fmt.Sprintf(body, "strict"), 500); !strings.Contains(string(raw), "could not be taken back") {
			t.Errorf("%s: %s", path, raw)
		}
		b.fst.failEdit.Store(false)
		b.firewallIs(path+": the store failed", "strict")
		sb.hook = func(context.Context, model.Pod) error { return errors.New("no engine") }
		b.do("owner", "PUT", path, fmt.Sprintf(body, "standard"), 500)
		b.firewallIs(path+": the next one", "strict")
	}
}

// TestFailedFirewallThatStaysForgotten: a policy that failed is nothing to go back to, also if
// the store could not take it back when its request ended.
func TestFailedFirewallThatStaysForgotten(t *testing.T) {
	for path, body := range firewallPaths {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(b.fst, sb)
		in, gate := make(chan struct{}), make(chan struct{})
		sb.hook = func(_ context.Context, pod model.Pod) error {
			if pod.EgressPolicy.Mode == model.EgressModeStandard {
				close(in)
				<-gate
				return errors.New("no engine")
			}
			b.fst.failEdit.Store(true)
			close(gate)
			return errors.New("no engine")
		}
		first := make(chan int)
		go func() {
			first <- b.request("owner", "PUT", path, strings.NewReader(fmt.Sprintf(body, "standard"))).Code
		}()
		<-in
		ended := sb.hook
		sb.hook = func(ctx context.Context, pod model.Pod) error {
			err := ended(ctx, pod)
			if code := <-first; code != 500 {
				t.Errorf("%s: the first answered %d", path, code)
			}
			b.fst.failEdit.Store(false)
			return err
		}
		b.do("owner", "PUT", path, fmt.Sprintf(body, "offline"), 500)
		b.firewallIs(path, "strict")
	}
}

// TestFirewallThatWasOvertaken: a request whose policy is not the stored one any more when it
// is applied is no success, and takes nothing back.
func TestFirewallThatWasOvertaken(t *testing.T) {
	for path, body := range firewallPaths {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(b.fst, sb)
		sb.hook = func(_ context.Context, pod model.Pod) error {
			if pod.EgressPolicy.Mode == model.EgressModeStandard {
				b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200)
				return model.ErrFirewallChanged // as the sandbox manager says then
			}
			return nil
		}
		b.do("owner", "PUT", path, fmt.Sprintf(body, "standard"), http.StatusConflict)
		b.firewallIs(path, "offline")
		if len(sb.takenBack) != 0 {
			t.Errorf("%s: the sandbox was told %v", path, sb.takenBack)
		}
	}
}

// errLost is from an engine that did what it was asked.
var errLost = errors.New("no answer")

// managed makes the sandbox answer as the manager does: a policy that is not the stored one is
// refused, and any other goes to engine.
func (f *firewallHook) managed(b *bootAPI, engine func(mode string) error) {
	f.st = b.st
	f.hook = func(_ context.Context, pod model.Pod) error {
		err := engine(pod.EgressPolicy.Mode)
		if stored, serr := b.st.GetPod(context.Background(), pod.ID); serr != nil {
			return serr
		} else if !model.EqualEgressPolicy(stored.EgressPolicy, pod.EgressPolicy) {
			return model.ErrFirewallChanged
		}
		if err == nil || err == errLost {
			f.mu.Lock()
			f.rules = pod.EgressPolicy.Mode
			f.mu.Unlock()
		}
		if f.loaded != nil {
			f.loaded()
		}
		return err
	}
}

// TestUnchangedFirewallOvertakesNothing: a request with the policy that is stored applies it,
// but one that changes it meanwhile holds, is not interrupted, and is no failure of the other.
func TestUnchangedFirewallOvertakesNothing(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
	sb := &firewallHook{bootFakeSandbox: b.sb}
	b.serveWith(b.fst, sb)
	var applied []string
	apply := func(mode string) error {
		applied = append(applied, mode)
		return nil
	}
	sb.managed(b, apply)
	const page = `{"cpu_limit":%d,"env":{},"extra_packages":[],"egress_policy":{"mode":"%s"},"disabled_skills":[]}`
	b.do("owner", "PUT", "/api/pods/p1", fmt.Sprintf(page, 2, "standard"), 200)
	if fmt.Sprint(applied) != "[standard]" {
		t.Errorf("applied %v", applied)
	}
	// One that waits for the engine to take its limits while the policy changes.
	applied = nil
	b.sb.onLimits = func(model.Pod) { b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200) }
	b.do("owner", "PUT", "/api/pods/p1", fmt.Sprintf(page, 3, "standard"), 200)
	if fmt.Sprint(applied) != "[offline]" || len(b.sb.resetPods) != 0 {
		t.Errorf("applied %v, reset %v", applied, b.sb.resetPods)
	}
	b.firewallIs("changed before it was saved", "offline")
	// And one that is saved, and waits to apply its policy.
	b.sb.onLimits = nil
	sb.managed(b, func(mode string) error {
		if mode == "offline" {
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		}
		return nil
	})
	b.do("owner", "PUT", "/api/pods/p1", fmt.Sprintf(page, 3, "offline"), 200)
	if len(b.sb.resetPods) != 0 {
		t.Errorf("reset %v", b.sb.resetPods)
	}
	b.firewallIs("changed after it was saved", "strict")
	if n := b.srv.OpenFirewallWrites(); n != 0 {
		t.Errorf("%d open", n)
	}
}

// TestResentFirewallIsApplied: a policy that is stored but was not applied, because neither
// the engine nor the store did what they should, is applied when the user sends it again.
func TestResentFirewallIsApplied(t *testing.T) {
	for path, body := range firewallPaths {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(b.fst, sb)
		asked := 0
		sb.managed(b, func(string) error { asked++; b.fst.failEdit.Store(asked == 1); return errors.New("no engine") })
		for range 2 { // the second time only the engine fails
			b.do("owner", "PUT", path, fmt.Sprintf(body, "offline"), 500)
			b.fst.failEdit.Store(false)
			b.firewallIs(path, "offline")
		}
		sb.managed(b, func(string) error { asked++; return nil })
		b.do("owner", "PUT", path, fmt.Sprintf(body, "offline"), 200)
		if asked != 3 {
			t.Errorf("%s: applied %d times, want 3", path, asked)
		}
	}
}

// TestAcceptedFirewallHolds: requests by both routes overlap at random, with policies that are
// often the stored one, and end in any order, applied or not, or applied but told otherwise.
// Some change a limit too, which can be refused before anything of theirs is saved.
// The Pod ends with the policy of the last one, in the order of the store, that was answered
// 200, and with the one from before them if none was. One whose policy was stored already
// counts from when it came. Whenever none is left, the container has the stored policy.
func TestAcceptedFirewallHolds(t *testing.T) {
	b := newBootAPI(t)
	sb := &firewallHook{bootFakeSandbox: b.sb}
	b.serveWith(b.fst, sb)
	type call struct {
		mode   string
		limits chan error // not nil: it waits for these
		engine chan error
		answer chan bool // not nil: the engine has done its part
		code   chan int
	}
	arrived := make(chan chan error)
	modes := []string{"standard", "strict", "offline"}
	paths := []string{"/api/pods/p1/firewall", "/api/pods/p1"}
	seen := map[int]int{} // answers
	asking := make(chan chan error)
	sb.limits = func() error {
		answer := make(chan error)
		asking <- answer
		return <-answer
	}
	loaded := make(chan chan bool)
	sb.loaded = func() {
		answer := make(chan bool)
		loaded <- answer
		<-answer
	}
	memory := 1000
	for seed := range int64(2000) {
		rnd := rand.New(rand.NewSource(seed))
		modes, results := modes, []error{nil, nil, errors.New("no engine"), errLost}
		limits, requests := []error{nil, model.ErrUserQuotaExceeded}, 6
		short := seed%2 > 0 // nothing works, and pages send what two others have stored
		if short {
			modes, results, limits, requests = modes[:2], results[2:], limits[1:], 3+rnd.Intn(2)
		}
		want := modes[rnd.Intn(len(modes))]
		sb.hook = func(context.Context, model.Pod) error { return nil }
		b.do("owner", "PUT", paths[0], fmt.Sprintf(firewallPaths[paths[0]], want), 200)
		sb.rules = want
		sb.managed(b, func(string) error {
			answer := make(chan error)
			arrived <- answer
			return <-answer
		})
		var stored, open []*call // in this order; a resent one from when it came
		var trace []string
		last := map[*call]int{}
		begun := 0
		limiting := false // at most one: another waits for it
		rest := func() {
			if mode := b.stored("p1").EgressPolicy.Mode; len(open) == 0 && sb.rules != mode {
				t.Errorf("seed %d %v: stored %s, the container has %s", seed, trace, mode, sb.rules)
			}
		}
		// next waits for c to come to the sandbox, or to its end.
		next := func(c *call, resent bool, refused int) {
			select {
			case c.limits = <-asking:
				limiting = true
				open = append(open, c)
				trace = append(trace, fmt.Sprintf("%s waits for its limits", c.mode))
			case c.engine = <-arrived:
				if !resent {
					stored = append(stored, c)
				}
				open = append(open, c)
				trace = append(trace, fmt.Sprintf("store %d %s", slices.Index(stored, c), c.mode))
			case code := <-c.code:
				seen[-code]++
				last[c] = code
				trace = append(trace, fmt.Sprintf("%d at once, store %d %s", code, slices.Index(stored, c), c.mode))
				if code != refused && (code != 200 || !resent) {
					t.Errorf("seed %d %v: %s answered %d at once", seed, trace, c.mode, code)
				}
				rest()
			}
		}
		finish := func() {
			i := rnd.Intn(len(open))
			c := open[i]
			open = slices.Delete(open, i, i+1)
			if c.limits != nil {
				answer, refused := limits[rnd.Intn(len(limits))], 0
				if answer != nil {
					refused = 429
				}
				c.limits <- answer
				c.limits, limiting = nil, false
				next(c, slices.Contains(stored, c), refused)
				return
			}
			if c.answer == nil {
				result := results[rnd.Intn(len(results))]
				c.engine <- result
				select {
				case c.answer = <-loaded:
					open = append(open, c)
					trace = append(trace, fmt.Sprintf("engine for store %d: %v", slices.Index(stored, c), result))
					return
				case last[c] = <-c.code: // the policy was changed before
				}
			} else {
				close(c.answer)
				last[c] = <-c.code
			}
			seen[last[c]]++
			trace = append(trace, fmt.Sprintf("%d of store %d %s", last[c], slices.Index(stored, c), c.mode))
			rest()
		}
		var begin func(others int)
		begin = func(others int) {
			c := &call{mode: modes[rnd.Intn(len(modes))], code: make(chan int, 1)}
			path := paths[rnd.Intn(2)]
			if now := b.stored("p1").EgressPolicy.Mode; short {
				path = paths[min(begun/2, 1)]
				c.mode = map[bool]string{true: now, false: modes[(slices.Index(modes, now)+1)%2]}[begun >= 2]
			}
			begun++
			sent := fmt.Sprintf(firewallPaths[path], c.mode)
			limited := path == paths[1] && !limiting && rnd.Intn(4) > 0
			if limited {
				limiting = true
				memory++
				sent = fmt.Sprintf(`{"memory_limit_mb":%d,"egress_policy":{"mode":"%s"}}`, memory, c.mode)
			}
			read, save := make(chan bool), make(chan bool)
			body := &bodyAfter{strings.NewReader(sent), func() { read <- true; <-save }}
			go func() { c.code <- b.request("owner", "PUT", path, body).Code }()
			<-read // it has the Pod as it is now
			resent := path == paths[1] && b.stored("p1").EgressPolicy.Mode == c.mode
			if resent {
				stored = append(stored, c)
			}
			for range others {
				if len(open) > 0 && rnd.Intn(2) == 0 {
					finish()
				}
				if rnd.Intn(2) == 0 {
					begin(0)
				}
			}
			close(save)
			refused := 0
			if resent && others > 0 {
				refused = 409
			}
			next(c, resent, refused)
			if limited && c.limits == nil { // refused before that
				limiting = false
			}
		}
		for started := 0; started < requests || len(open) > 0; {
			if started < requests && (len(open) == 0 || rnd.Intn(2) == 0) {
				others := max(0, rnd.Intn(8)-4)
				begin(others)
				started += 1 + others
				continue
			}
			finish()
		}
		for _, c := range stored {
			if last[c] == 200 {
				want = c.mode
			}
		}
		b.firewallIs(fmt.Sprintf("seed %d %v", seed, trace), want)
		if n := b.srv.OpenFirewallWrites(); n != 0 {
			t.Errorf("seed %d %v: %d open", seed, trace, n)
		}
	}
	if seen[200] == 0 || seen[409] == 0 || seen[500] == 0 || seen[-200] == 0 || seen[-409] == 0 || seen[-429] == 0 {
		t.Errorf("answers %v", seen)
	}
}

// TestRefusedResendRestoresTheRules: a policy is loaded, but its request is told otherwise.
// Two others have sent the one from before again by then: one cannot apply it, and the other
// is refused before it has tried. The container gets the stored policy all the same.
func TestRefusedResendRestoresTheRules(t *testing.T) {
	for _, tc := range []struct {
		what  string
		again error
		says  string
		code  int
	}{
		{"refused", nil, "", 429},
		{"refused, and the engine is gone", errors.New("gone"), "could not be applied again: gone", 429},
		{"its client leaves", nil, "", 500},
	} {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb, rules: "strict"}
		b.serveWith(b.fst, sb)
		arrived := make(chan chan error)
		var told atomic.Bool
		sb.managed(b, func(string) error { answer := make(chan error); arrived <- answer; return <-answer })
		change := func(mode string) (engine chan error, code chan int) {
			code = make(chan int, 1)
			go func() {
				code <- b.request("owner", "PUT", "/api/pods/p1/firewall", strings.NewReader(`{"mode":"`+mode+`"}`)).Code
			}()
			return <-arrived, code
		}
		lost := make(chan chan bool)
		sb.loaded = func() {
			if sb.rules == "standard" && !told.Swap(true) {
				answer := make(chan bool)
				lost <- answer
				<-answer
			}
		}
		first, firstCode := change("standard")
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		first <- errLost
		answer := <-lost
		second, secondCode := change("strict")
		sb.limits = func() error { // the third is registered
			answer <- true
			second <- errors.New("no engine")
			if a, b := <-firstCode, <-secondCode; a != 500 || b != 500 {
				t.Errorf("%s: answered %d and %d", tc.what, a, b)
			}
			if sb.rules != "standard" {
				t.Fatalf("%s: the container has %s", tc.what, sb.rules)
			}
			sb.again = tc.again
			if tc.code == 429 {
				return model.ErrUserQuotaExceeded
			}
			leave()
			return nil
		}
		req := httptest.NewRequest("PUT", "/api/pods/p1", strings.NewReader(`{"cpu_limit":2,"egress_policy":{"mode":"strict"}}`)).WithContext(ctx)
		req.Header.Set("X-Forwarded-User", "u-owner")
		rec := httptest.NewRecorder()
		b.srv.ServeHTTP(rec, req)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.says) {
			t.Errorf("%s: answered %d %s", tc.what, rec.Code, rec.Body)
		}
		b.firewallIs(tc.what, "strict")
		if sb.rules != "strict" || fmt.Sprint(sb.takenBack) != "[back to strict from strict]" || b.srv.OpenFirewallWrites() != 0 {
			t.Errorf("%s: the container has %s, told %v, %d open", tc.what, sb.rules, sb.takenBack, b.srv.OpenFirewallWrites())
		}
	}
}

// TestResentFirewallCountsFromWhenItCame: one request stores offline and waits for the engine,
// and another sends it along. That one holds offline when the first fails, also if a third has
// stored standard before it was saved, and fails too.
func TestResentFirewallCountsFromWhenItCame(t *testing.T) {
	type waiting struct {
		mode   string
		answer chan error
	}
	const body = `{"display_name":"Two","egress_policy":{"mode":"offline"}}`
	setup := func() (b *bootAPI, sb *firewallHook, arrived chan waiting, change func(mode string) chan int) {
		b = newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
		sb, arrived = &firewallHook{bootFakeSandbox: b.sb}, make(chan waiting)
		b.serveWith(b.fst, sb)
		sb.managed(b, func(mode string) error {
			w := waiting{mode, make(chan error)}
			arrived <- w
			return <-w.answer
		})
		return b, sb, arrived, func(mode string) chan int {
			code := make(chan int, 1)
			go func() {
				code <- b.request("owner", "PUT", "/api/pods/p1/firewall", strings.NewReader(`{"mode":"`+mode+`"}`)).Code
			}()
			return code
		}
	}
	broken := errors.New("no engine")

	b, sb, arrived, change := setup()
	first := change("offline")
	a := <-arrived
	var third chan int
	var c waiting
	rec := b.request("owner", "PUT", "/api/pods/p1", &bodyAfter{strings.NewReader(body), func() {
		third = change("standard")
		c = <-arrived
	}})
	a.answer <- broken
	firstCode := <-first
	c.answer <- broken
	if thirdCode := <-third; rec.Code != 200 || firstCode != 500 && firstCode != 409 || thirdCode != 500 {
		t.Errorf("answered %d, %d and %d", firstCode, rec.Code, thirdCode)
	}
	b.firewallIs("both others failed", "offline")
	if sb.rules != "offline" {
		t.Errorf("the container has %s", sb.rules)
	}

	// The second is applied after the third was stored, before the others end: it is told 200,
	// so its policy is the one that these leave, also in the container.
	b, sb, arrived, change = setup()
	first = change("offline")
	a = <-arrived
	secondCode := make(chan int, 1)
	go func() {
		secondCode <- b.request("owner", "PUT", "/api/pods/p1", strings.NewReader(body)).Code
	}()
	second := <-arrived
	third = change("standard")
	c = <-arrived
	second.answer <- nil
	codes := []int{<-secondCode}
	a.answer <- nil
	codes = append(codes, <-first)
	c.answer <- broken
	if codes = append(codes, <-third); !slices.Equal(codes, []int{200, 409, 500}) {
		t.Errorf("answered %v", codes)
	}
	b.firewallIs("the second was overtaken", "offline")
	if sb.rules != "offline" {
		t.Errorf("the second was overtaken: the container has %s", sb.rules)
	}

	// The first one failed before the second was read to its end.
	b, _, arrived, change = setup()
	first = change("offline")
	a = <-arrived
	rec = b.request("owner", "PUT", "/api/pods/p1", &bodyAfter{strings.NewReader(body), func() {
		a.answer <- broken
		<-first
	}})
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "nothing was saved") || b.stored("p1").DisplayName == "Two" {
		t.Errorf("answered %d %s, stored %q", rec.Code, rec.Body, b.stored("p1").DisplayName)
	}
	b.firewallIs("taken back before it came", "standard")

	// It failed while the second waited, which is then refused, or its save fails.
	for _, refused := range []bool{true, false} {
		b, sb, arrived, change = setup()
		first = change("offline")
		a = <-arrived
		if refused {
			b.sb.limitsErr = model.ErrUserQuotaExceeded
		}
		b.sb.onLimits = func(model.Pod) {
			a.answer <- broken
			<-first
			b.firewallIs("held", "offline")
			b.fst.failEdit.Store(!refused)
		}
		raw := b.do("owner", "PUT", "/api/pods/p1", `{"cpu_limit":2,"egress_policy":{"mode":"offline"}}`, map[bool]int{true: 429, false: 500}[refused])
		if refused {
			b.firewallIs("refused", "standard")
			if sb.rules != "standard" || len(sb.takenBack) != 1 {
				t.Errorf("the container has %q, the sandbox was told %v", sb.rules, sb.takenBack)
			}
		} else if !strings.Contains(string(raw), "could not be taken back either") {
			t.Errorf("answered %s", raw)
		}
		if n := b.srv.OpenFirewallWrites(); n != 0 {
			t.Errorf("%d open", n)
		}
	}
}

// TestResentFirewallIsOlderThanLaterOnes: a request sends the stored policy along, and is read
// to its end only after others have changed it. It counts from when it came also if the last
// of them stored the same policy again, or one before the last one failed.
func TestResentFirewallIsOlderThanLaterOnes(t *testing.T) {
	broken := errors.New("no engine")
	for _, tc := range []struct {
		what  string
		first []error // for offline
	}{
		{"changed", []error{nil}},
		{"changed after a failure", []error{broken, nil}},
	} {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(b.fst, sb)
		last, answer, code := make(chan bool), make(chan error), make(chan int, 1)
		rec := b.request("owner", "PUT", "/api/pods/p1", &bodyAfter{strings.NewReader(`{"display_name":"Two","egress_policy":{"mode":"standard"}}`), func() {
			for _, err := range tc.first {
				sb.managed(b, func(string) error { return err })
				b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, map[bool]int{true: 200, false: 500}[err == nil])
			}
			var asked atomic.Bool
			sb.managed(b, func(string) error {
				if asked.Swap(true) {
					return nil // for the request that is read here
				}
				last <- true
				return <-answer
			})
			go func() {
				code <- b.request("owner", "PUT", "/api/pods/p1/firewall", strings.NewReader(`{"mode":"standard"}`)).Code
			}()
			<-last
		}})
		answer <- broken
		if c := <-code; rec.Code != 200 || c != 500 || b.stored("p1").DisplayName != "Two" {
			t.Errorf("%s: answered %d %s, the last one %d", tc.what, rec.Code, rec.Body, c)
		}
		b.firewallIs(tc.what, "offline")
		if sb.rules != "offline" || b.srv.OpenFirewallWrites() != 0 {
			t.Errorf("%s: the container has %s, %d open", tc.what, sb.rules, b.srv.OpenFirewallWrites())
		}
	}
}

// beforeReads calls before with the number of each GetPod, from 1.
type beforeReads struct {
	model.Store
	reads  atomic.Int32
	before func(n int32)
}

func (s *beforeReads) GetPod(ctx context.Context, id string) (model.Pod, error) {
	s.before(s.reads.Add(1))
	return s.Store.GetPod(ctx, id)
}

// TestFirewallStoredAsARequestArrives: a policy is stored just before the n-th time that a
// request that sends the same one reads the Pod. The request is answered 200 and its policy
// stays, whether it found it stored or not.
func TestFirewallStoredAsARequestArrives(t *testing.T) {
	for n := int32(1); ; n++ {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
		sb, st := &firewallHook{bootFakeSandbox: b.sb}, &beforeReads{Store: b.fst}
		b.serveWith(st, sb)
		began, answer, code := make(chan bool), make(chan error), make(chan int, 1)
		var asked, sent, over atomic.Bool
		sb.managed(b, func(string) error {
			if !sent.Load() || asked.Swap(true) {
				return nil // for the request that is read here
			}
			began <- true
			return <-answer
		})
		st.before = func(i int32) {
			if i == n && !over.Load() && !sent.Swap(true) {
				go func() {
					code <- b.request("owner", "PUT", "/api/pods/p1/firewall", strings.NewReader(`{"mode":"offline"}`)).Code
				}()
				<-began
			}
		}
		rec := b.request("owner", "PUT", "/api/pods/p1", strings.NewReader(`{"egress_policy":{"mode":"offline"}}`))
		over.Store(true)
		if !sent.Load() {
			if n < 3 {
				t.Errorf("%d reads", n-1)
			}
			return
		}
		answer <- errors.New("no engine")
		if first := <-code; rec.Code != 200 || first != 500 {
			t.Errorf("read %d: answered %d %s, the first %d", n, rec.Code, rec.Body, first)
		}
		b.firewallIs(fmt.Sprintf("read %d", n), "offline")
	}
}

// TestDeletedPodLeavesNoFirewallWrites: nothing is kept about the policies of a deleted Pod,
// also if one of its requests ends after that.
func TestDeletedPodLeavesNoFirewallWrites(t *testing.T) {
	for _, engine := range []error{nil, errors.New("no engine")} {
		b := newBootAPI(t)
		sb := &firewallHook{bootFakeSandbox: b.sb}
		b.serveWith(b.fst, sb)
		for _, err := range []error{nil, errors.New("no engine")} {
			sb.hook = func(context.Context, model.Pod) error { return err }
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, map[bool]int{true: 200, false: 500}[err == nil])
		}
		began, answer, done := make(chan bool), make(chan error), make(chan bool)
		sb.hook = func(context.Context, model.Pod) error { began <- true; return <-answer }
		go func() {
			b.request("owner", "PUT", "/api/pods/p1/firewall", strings.NewReader(`{"mode":"offline"}`))
			close(done)
		}()
		<-began
		if n := b.srv.FirewallWritePods(); n != 1 {
			t.Errorf("%d Pods before", n)
		}
		b.do("owner", "DELETE", "/api/pods/p1", "", 204)
		answer <- engine
		<-done
		if n := b.srv.FirewallWritePods(); n != 0 {
			t.Errorf("engine %v: %d Pods after", engine, n)
		}
	}
}

// TestAbortedSaveHoldsNoFirewall: a request that ends in a panic is not waited for.
func TestAbortedSaveHoldsNoFirewall(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200)
	b.sb.onLimits = func(model.Pod) { panic("limits") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		b.request("owner", "PUT", "/api/pods/p1", strings.NewReader(`{"cpu_limit":2,"egress_policy":{"mode":"offline"}}`))
	}()
	if n := b.srv.OpenFirewallWrites(); n != 0 {
		t.Errorf("%d open", n)
	}
}

// TestRestoredFirewallIsApplied: when a policy is taken back, the container gets the one from
// before, by a reset if it must, and if that fails the answer and the log say so.
func TestRestoredFirewallIsApplied(t *testing.T) {
	for path, body := range firewallPaths {
		for _, again := range []error{nil, errors.New("still no engine")} {
			b := newBootAPI(t)
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
			sb := &firewallHook{bootFakeSandbox: b.sb, reset: again == nil, again: again}
			b.serveWith(b.fst, sb)
			sb.hook = func(context.Context, model.Pod) error { return errors.New("no engine") }
			raw := string(b.do("owner", "PUT", path, fmt.Sprintf(body, "standard"), 500))
			if says := strings.Contains(raw, "stored again, but could not be applied again: still no engine"); says != (again != nil) {
				t.Errorf("%s, %v: answered %s", path, again, raw)
			}
			if resets := len(b.sb.resetPods); resets != map[bool]int{true: 1, false: 0}[again == nil] {
				t.Errorf("%s, %v: reset %v", path, again, b.sb.resetPods)
			}
		}
	}
}

// TestSameFirewallOvertaken: a request for the firewall alone is no success if its policy is
// replaced before it is applied, also if it was the stored one.
func TestSameFirewallOvertaken(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 200)
	sb := &firewallHook{bootFakeSandbox: b.sb}
	b.serveWith(b.fst, sb)
	sb.managed(b, func(mode string) error {
		if mode == "offline" {
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		}
		return nil
	})
	b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 409)
	b.firewallIs("at the end", "strict")
}

// TestNewNameGoesToMatrix, also if the firewall policy that came with it fails.
func TestNewNameGoesToMatrix(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"standard"}`, 200)
	bridge := matrix.New(config.Config{}, b.st, nil, nil)
	sb := &firewallHook{bootFakeSandbox: b.sb, hook: func(context.Context, model.Pod) error { return errors.New("no engine") }}
	b.srv = server.New(server.Deps{Cfg: config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: t.TempDir(), SandboxImage: "ratchet-sandbox:latest"},
		Store: b.fst, Sandbox: sb, Vault: b.vt, Hub: b.hub, Matrix: bridge, AuthMiddleware: auth.Middleware("X-Forwarded-User", ""), UserFromContext: auth.UserFromContext})
	kicks := func() int { return reflect.ValueOf(bridge).Elem().FieldByName("kick").Len() }
	b.do("owner", "PUT", "/api/pods/p1", `{"idle_reap_seconds":77}`, 200)
	if kicks() != 0 {
		t.Error("kicked for another setting")
	}
	b.do("owner", "PUT", "/api/pods/p1", `{"display_name":"Two","egress_policy":{"mode":"offline"}}`, 500)
	if kicks() != 1 {
		t.Error("not kicked for the name")
	}
}

// TestRefusedFirewallIsForgotten: one that the store did not save is not waited for. One that
// was stored before it, and fails, still goes back.
func TestRefusedFirewallIsForgotten(t *testing.T) {
	for path, body := range firewallPaths {
		for _, mode := range []string{"offline", "standard"} { // the stored one, and another
			b := newBootAPI(t)
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
			sb := &firewallHook{bootFakeSandbox: b.sb}
			b.serveWith(b.fst, sb)
			sb.hook = func(context.Context, model.Pod) error {
				b.fst.failLate.Store(true)
				b.do("owner", "PUT", path, fmt.Sprintf(body, mode), 500)
				b.fst.failLate.Store(false)
				return errors.New("no engine")
			}
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"offline"}`, 500)
			b.firewallIs(path+" "+mode, "strict")
			if n := b.srv.OpenFirewallWrites(); n != 0 {
				t.Errorf("%s %s: %d open", path, mode, n)
			}
		}
	}
}

// limitsNotApplied is a sandbox whose engine does not take the limits that it stored.
type limitsNotApplied struct{ *bootFakeSandbox }

func (f *limitsNotApplied) ChangePodLimits(ctx context.Context, pod model.Pod, save func(context.Context) (model.Pod, error)) (model.Pod, error) {
	pod, err := save(ctx)
	return pod, errors.Join(err, model.ErrLimitsNotApplied)
}

// TestStoredFirewallIsNotWaitedFor: a policy that is stored and stays is no open one, also if
// its request ends before it is applied.
func TestStoredFirewallIsNotWaitedFor(t *testing.T) {
	b := newBootAPI(t)
	b.serveWith(b.fst, &limitsNotApplied{b.sb})
	b.do("owner", "PUT", "/api/pods/p1", `{"cpu_limit":2,"egress_policy":{"mode":"offline"}}`, 500)
	b.firewallIs("limits not applied", "offline")
	if n := b.srv.OpenFirewallWrites(); n != 0 {
		t.Errorf("%d open", n)
	}
	if calls := b.sb.firewallCalls; len(calls) != 1 || calls[0].EgressPolicy.Mode != "offline" {
		t.Errorf("applied %+v", calls)
	}
}

// otherLimits is a sandbox that applies the limits asked for, and then, as the real one does,
// those that were stored if they are others. The engine takes these as engine says.
type otherLimits struct {
	*firewallHook
	engine func() error
}

func (f *otherLimits) ChangePodLimits(ctx context.Context, pod model.Pod, save func(context.Context) (model.Pod, error)) (model.Pod, error) {
	updated, err := save(ctx)
	if err != nil || updated.CPULimit == pod.CPULimit && updated.MemoryLimitMB == pod.MemoryLimitMB {
		return updated, err
	}
	return updated, f.engine()
}

// otherWriter is a store in which a change of the CPU limit finds another memory limit, as if
// that was stored just before.
type otherWriter struct{ *lostStore }

func (s *otherWriter) EditPod(ctx context.Context, id string, edit func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	memory := int64(900)
	return s.lostStore.EditPod(ctx, id, func(cur model.Pod) (model.PodChange, error) {
		change, err := edit(cur)
		if change.CPULimit != nil && change.MemoryLimitMB == nil {
			change.MemoryLimitMB = &memory
		}
		return change, err
	})
}

// TestPolicyAfterFailedLimits: a new approval policy that is stored with limits that the engine
// does not take is settled too: the owner is asked about the start-up files.
func TestPolicyAfterFailedLimits(t *testing.T) {
	b := newBootAPI(t)
	b.sb.set("c1", nil, shFile("echo hi"))
	sb := &otherLimits{&firewallHook{bootFakeSandbox: b.sb}, func() error { return errors.New("no limits") }}
	b.serveWith(&otherWriter{&lostStore{failingClearStore: b.fst}}, sb)
	b.do("owner", "PUT", "/api/pods/p1", `{"cpu_limit":1.5,"bash_approval_policy":{"mode":"all"}}`, 500)
	if n := len(b.list("p1").Approvals); n != 1 {
		t.Errorf("asked about %d files", n)
	}
}

// shownPod is the Pod of the last pod_updated of events, which other windows show, or nil.
func shownPod(events <-chan model.SSEEvent) (pod *model.Pod) {
	for len(events) > 0 {
		if ev := <-events; ev.Type == "pod_updated" {
			p := ev.Payload.(model.Pod)
			pod = &p
		}
	}
	return pod
}

// TestFirewallAfterFailedLimits: another limit is stored while a request changes limits and
// firewall, and the engine does not take the two together. The rest of the request is applied
// all the same: the container has the stored policy, and the answer names all that failed.
func TestFirewallAfterFailedLimits(t *testing.T) {
	const (
		all    = "everything was saved, but the limits were not applied: "
		both   = "all but the firewall policy was saved, but the limits were not applied: %s; the firewall policy was not applied either: no rules"
		body   = `{"display_name":"Two","cpu_limit":1.5,"egress_policy":{"mode":"offline"}}`
		resent = `{"display_name":"Two","cpu_limit":1.5,"egress_policy":{"mode":"strict"}}`
	)
	noLimits := errors.New("no limits")
	quota := &model.UserQuotaError{OwnerUserID: "u-owner", Reason: "too much beside " + model.OtherPodMark, Advice: "stop it", OtherPod: "mine"}
	for _, tc := range []struct {
		name, body         string
		limitsErr, fireErr error
		lost               bool // the Pod, while the engine is asked
		code               int
		says, mode         string
	}{
		{"limits", body, noLimits, nil, false, 500, all + "no limits", "offline"},
		{"both", body, noLimits, errors.New("no rules"), false, 500, fmt.Sprintf(both, "no limits"), "strict"},
		{"both, resent", resent, noLimits, errors.New("no rules"), false, 500, fmt.Sprintf(both, "no limits"), "strict"},
		{"quota", body, quota, nil, false, 429, all + `too much beside Pod "mine": stop it`, "offline"},
		{"quota, both", body, quota, errors.New("no rules"), false, 429, fmt.Sprintf(both, `too much beside Pod "mine": stop it`), "strict"},
		{"other instance", body, fmt.Errorf("p1: %w", sandbox.ErrForeignInstance), nil, false, 409, all + "p1: " + sandbox.ErrForeignInstance.Error(), "offline"},
		{"lost", body, noLimits, nil, true, 404, "not found", "offline"},
		{"lost, both", body, noLimits, errors.New("no rules"), true, 404, "not found", "strict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBootAPI(t)
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
			st := &lostStore{failingClearStore: b.fst}
			sb := &otherLimits{firewallHook: &firewallHook{bootFakeSandbox: b.sb, rules: "strict"}}
			sb.managed(b, func(string) error { return tc.fireErr })
			sb.engine = func() error {
				if tc.lost {
					st.lost = "u-owner"
				}
				return tc.limitsErr
			}
			b.serveWith(&otherWriter{lostStore: st}, sb)
			events, stop := b.hub.Subscribe()
			defer stop()
			var answer struct{ Error string }
			if err := json.Unmarshal(b.do("owner", "PUT", "/api/pods/p1", tc.body, tc.code), &answer); err != nil || answer.Error != tc.says {
				t.Errorf("answered %q, %v\nwant %q", answer.Error, err, tc.says)
			}
			if shown := shownPod(events); shown == nil || shown.DisplayName != "Two" || shown.CPULimit != 1.5 || shown.MemoryLimitMB != 900 || shown.EgressPolicy == nil || shown.EgressPolicy.Mode != tc.mode {
				t.Errorf("other windows are shown %+v", shown)
			}
			b.firewallIs("stored", tc.mode)
			if sb.rules != tc.mode {
				t.Errorf("the container has %q, want %q", sb.rules, tc.mode)
			}
			if pod := b.stored("p1"); pod.DisplayName != "Two" || pod.CPULimit != 1.5 || pod.MemoryLimitMB != 900 {
				t.Errorf("stored %q, %v CPUs, %d MiB", pod.DisplayName, pod.CPULimit, pod.MemoryLimitMB)
			}
			if n := b.srv.OpenFirewallWrites(); n != 0 {
				t.Errorf("%d open", n)
			}
		})
	}
}

// TestFailedFirewallNamesWhatWasSaved: the answer says that the other settings are saved, if
// the request had any, and what became of the policy. The sandbox is told when it went back.
func TestFailedFirewallNamesWhatWasSaved(t *testing.T) {
	const rest = "the other settings were saved, but the firewall policy was not applied: "
	for _, tc := range []struct {
		body  string
		err   error
		code  int
		says  string
		saved bool
	}{
		{`{"display_name":"Two","cpu_limit":2,"egress_policy":{"mode":"offline"}}`, errors.New("no engine"), 500, rest + "no engine", true},
		{`{"display_name":"Two","cpu_limit":2,"egress_policy":{"mode":"offline"}}`, model.ErrFirewallChanged, 409, rest + model.ErrFirewallChanged.Error(), true},
		{`{"display_name":"Two","cpu_limit":2,"egress_policy":{"mode":"strict"}}`, errors.New("no engine"), 500, rest + "no engine", true},
		{`{"egress_policy":{"mode":"offline"}}`, errors.New("no engine"), 500, "failed to apply pod firewall: no engine", false},
		{`{"egress_policy":{"mode":"offline"}}`, model.ErrFirewallChanged, 409, "failed to apply pod firewall: " + model.ErrFirewallChanged.Error(), false},
	} {
		b := newBootAPI(t)
		b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
		sb := &firewallHook{bootFakeSandbox: b.sb, hook: func(context.Context, model.Pod) error { return tc.err }}
		b.serveWith(b.fst, sb)
		events, stop := b.hub.Subscribe()
		defer stop()
		var answer struct{ Error string }
		if err := json.Unmarshal(b.do("owner", "PUT", "/api/pods/p1", tc.body, tc.code), &answer); err != nil || answer.Error != tc.says {
			t.Errorf("%s, %v: answered %q, %v", tc.body, tc.err, answer.Error, err)
		}
		if p := shownPod(events); p == nil || (p.DisplayName == "Two") != tc.saved || (p.CPULimit == 2) != tc.saved || p.EgressPolicy == nil || p.EgressPolicy.Mode != "strict" {
			t.Errorf("%s, %v: other windows are shown %+v", tc.body, tc.err, p)
		}
		if pod := b.stored("p1"); (pod.DisplayName == "Two") != tc.saved || (pod.CPULimit == 2) != tc.saved {
			t.Errorf("%s: stored %q, %v CPUs", tc.body, pod.DisplayName, pod.CPULimit)
		}
		var sent struct {
			Policy model.PodEgressPolicy `json:"egress_policy"`
		}
		_ = json.Unmarshal([]byte(tc.body), &sent)
		if want := "[back to strict from " + sent.Policy.Mode + "]"; fmt.Sprint(sb.takenBack) != want {
			t.Errorf("%s: the sandbox was told %v, want %s", tc.body, sb.takenBack, want)
		}
	}
}

// TestFirewallErrorIsForAnOwner: the engine can have taken long, and who has lost the Pod
// since is not told what it said.
func TestFirewallErrorIsForAnOwner(t *testing.T) {
	for path, body := range map[string]string{
		"/api/pods/p1":          `{"display_name":"Two","egress_policy":{"mode":"offline"}}`,
		"/api/pods/p1/firewall": `{"mode":"offline"}`,
	} {
		for _, tc := range []struct {
			how  string
			code int
			says string
		}{{"lost", 404, "not found"}, {"disabled", 403, "account is disabled"}, {"unknown", 500, "no store"}} {
			b := newBootAPI(t)
			b.do("owner", "PUT", "/api/pods/p1/firewall", `{"mode":"strict"}`, 200)
			st := &lostStore{failingClearStore: b.fst}
			b.serveWith(st, &firewallHook{bootFakeSandbox: b.sb, hook: func(context.Context, model.Pod) error {
				switch tc.how {
				case "lost":
					st.lost = "u-owner"
				case "disabled":
					if _, err := b.st.UpdateUserAdmin(t.Context(), model.User{ID: "u-owner", Role: model.UserRoleUser, Disabled: true}); err != nil {
						t.Error(err)
					}
				case "unknown":
					st.err = errors.New("no store")
				}
				return errors.New("no engine")
			}})
			var answer struct{ Error string }
			if err := json.Unmarshal(b.do("owner", "PUT", path, body, tc.code), &answer); err != nil || !strings.Contains(answer.Error, tc.says) || strings.Contains(answer.Error, "engine") {
				t.Errorf("%s, %s: answered %q, %v", path, tc.how, answer.Error, err)
			}
		}
	}
}

// TestPodLockedMeanwhile: a setting that needs the Pod unlocked is not stored if it was locked
// after the request came.
func TestPodLockedMeanwhile(t *testing.T) {
	for _, r := range [][3]string{
		{"PUT", "", `{"egress_policy":{"mode":"offline"}}`},
		{"PUT", "", `{"display_name":"Two","extra_packages":["jq"]}`},
		{"PUT", "/firewall", `{"mode":"offline"}`},
		{"POST", "/packages/build", `{"packages":["jq"]}`},
	} {
		b := newBootAPI(t)
		st := &beforeWrites{b.fst, func() {}}
		b.serveWith(st, b.sb)
		pod := b.newPod(model.Pod{ID: "enc", Encrypted: true})
		b.vt.UnlockPodWithDEK(pod, make([]byte, 32))
		want := b.stored("enc")
		st.hook = func() { b.vt.LockPod("enc") }
		rec := b.request("owner", r[0], "/api/pods/enc"+r[1], strings.NewReader(r[2]))
		if ok := rec.Code == http.StatusLocked || r[0] == "POST" && strings.Contains(rec.Body.String(), model.ErrPodLocked.Error()); !ok {
			t.Errorf("%v: %d %s", r, rec.Code, rec.Body)
		}
		b.vt.UnlockPodWithDEK(pod, make([]byte, 32))
		if got := b.stored("enc"); !reflect.DeepEqual(got, want) {
			t.Errorf("%v:\n got %+v\nwant %+v", r, got, want)
		}
	}
}
