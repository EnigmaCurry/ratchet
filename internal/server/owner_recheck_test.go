package server_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// One who loses a Pod while their change of its settings waits for another change does not
// change it any more.
func TestChangeThatWaitedNeedsOwnerStill(t *testing.T) {
	const all = `{"mode": "all"}`
	policy := func(h *lockHarness) func() { return h.srv.HoldPodPolicy("q") }
	for name, tc := range map[string]struct {
		path, body string
		hold       func(*lockHarness) func()
	}{
		"policy":                  {"/bash-approval-policy", all, policy},
		"policy with the setting": {"", `{"bash_approval_policy": ` + all + `}`, policy},
		"limits":                  {"", `{"cpu_limit": 1}`, func(h *lockHarness) func() { return h.srv.HoldPodLimits("q") }},
	} {
		for _, role := range []model.PodRole{model.PodRoleOwner, model.PodRoleEditor, ""} {
			t.Run(name+", then "+string(role), func(t *testing.T) {
				t.Parallel()
				h := newLockHarness(t)
				if _, err := h.st.CreatePod(t.Context(), model.Pod{ID: "q", Slug: "q", OwnerUserID: "another"}); err != nil {
					t.Fatal(err)
				}
				const user = "u@example.com"
				if err := h.st.SetPodMember(t.Context(), "q", user, model.PodRoleOwner); err != nil {
					t.Fatal(err)
				}
				release := tc.hold(h)
				defer release()
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- h.api(http.MethodPut, "/api/pods/q"+tc.path, tc.body) }()
				select {
				case rec := <-answer:
					t.Fatalf("did not wait: %d %s", rec.Code, rec.Body)
				case <-time.After(200 * time.Millisecond):
				}
				var err error
				if role == "" {
					err = h.st.RemovePodMember(t.Context(), "q", user)
				} else {
					err = h.st.SetPodMember(t.Context(), "q", user, role)
				}
				if err != nil {
					t.Fatal(err)
				}
				release()
				want := http.StatusNotFound
				if role == model.PodRoleOwner {
					want = http.StatusOK
				}
				if rec := <-answer; rec.Code != want {
					t.Errorf("%d %s, want %d", rec.Code, rec.Body, want)
				}
				pod, err := h.st.GetPod(t.Context(), "q")
				if err != nil {
					t.Fatal(err)
				}
				if changed := pod.BashApprovalPolicy != nil || pod.CPULimit != 0; changed != (role == model.PodRoleOwner) {
					t.Errorf("changed: %v", changed)
				}
			})
		}
	}
}

// New limits wait once more, for the Pod, in the sandbox.
func TestLimitsThatWaitedForThePodNeedOwnerStill(t *testing.T) {
	const user = "u@example.com"
	for name, tc := range map[string]struct {
		lose func(h *lockHarness) error
		want int
	}{
		"still the owner": {func(*lockHarness) error { return nil }, http.StatusOK},
		"an editor":       {func(h *lockHarness) error { return h.st.SetPodMember(t.Context(), "q", user, model.PodRoleEditor) }, http.StatusNotFound},
		"removed":         {func(h *lockHarness) error { return h.st.RemovePodMember(t.Context(), "q", user) }, http.StatusNotFound},
		"disabled": {func(h *lockHarness) error {
			_, err := h.st.UpdateUserAdmin(t.Context(), model.User{ID: user, Role: model.UserRoleUser, Disabled: true})
			return err
		}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLockHarness(t)
			if _, err := h.st.CreatePod(t.Context(), model.Pod{ID: "q", Slug: "q", OwnerUserID: "another"}); err != nil {
				t.Fatal(err)
			}
			if err := h.st.SetPodMember(t.Context(), "q", user, model.PodRoleOwner); err != nil {
				t.Fatal(err)
			}
			waited := false
			h.sb.onLimits = func(model.Pod) {
				waited = true
				if err := tc.lose(h); err != nil {
					t.Error(err)
				}
			}
			rec := h.api(http.MethodPut, "/api/pods/q", `{"cpu_limit": 1, "display_name": "new"}`)
			if rec.Code != tc.want || !waited {
				t.Errorf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
			pod, err := h.st.GetPod(t.Context(), "q")
			if err != nil {
				t.Fatal(err)
			}
			if saved := pod.CPULimit != 0 || pod.DisplayName == "new"; saved != (tc.want == http.StatusOK) {
				t.Errorf("saved: %v", saved)
			}
		})
	}
}

// Who began an import of a backup loses the Pod while it waits: for the policy, for the Pod,
// for the policy again, or for the limits. It stops there.
func TestImportThatWaitedNeedsOwnerStill(t *testing.T) {
	const manifest = `{"pod":{"env":{"K":"v"},"cpu_percent":1},"bots":[{"bot":{"id":"x","name":"restored"}}]}`
	for name, tc := range map[string]struct {
		arrange  func(b *bootAPI, lose func()) (blocked func())
		env      bool // stored before that
		files    bool // extracted before that
		rollback bool
		unknown  bool // the backup has no settings, so no other wait follows
	}{
		"the policy": {arrange: func(b *bootAPI, lose func()) func() {
			unlock := b.srv.HoldPodPolicy("p1")
			return func() { lose(); unlock() }
		}},
		"the policy, of a new Pod": {rollback: true, arrange: func(b *bootAPI, lose func()) func() {
			unlock := b.srv.HoldPodPolicy("p1")
			return func() { lose(); unlock() }
		}},
		"the Pod": {env: true, arrange: func(b *bootAPI, lose func()) func() {
			b.sb.importApplied = lose
			return nil
		}},
		"the policy again": {unknown: true, files: true, arrange: func(b *bootAPI, lose func()) func() {
			b.sb.extracting = lose
			return nil
		}},
		"the limits": {env: true, files: true, arrange: func(b *bootAPI, lose func()) func() {
			unlock := b.srv.HoldPodLimits("p1")
			return func() { lose(); unlock() }
		}},
	} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, disabled %v", name, disabled), func(t *testing.T) {
				b := newBootAPI(t)
				b.sb.gate = b.srv
				if err := b.st.SetPodMember(t.Context(), "p1", "u-editor", model.PodRoleOwner); err != nil {
					t.Fatal(err)
				}
				want := http.StatusNotFound
				blocked := tc.arrange(b, func() {
					var err error
					if disabled {
						_, err = b.st.UpdateUserAdmin(t.Context(), model.User{ID: "u-editor", Role: model.UserRoleUser, Disabled: true})
					} else {
						err = b.st.RemovePodMember(t.Context(), "p1", "u-editor")
					}
					if err != nil {
						t.Error(err)
					}
				})
				if disabled {
					want = http.StatusForbidden
				}
				path := "/api/pods/p1/workspace/import"
				if tc.rollback {
					path += "?rollback_on_error=1"
				}
				settings := manifest
				if tc.unknown {
					settings = ""
				}
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(archive(settings, map[string]string{"a": "a"})))
					req.Header.Set("X-Forwarded-User", "u-editor")
					rec := httptest.NewRecorder()
					b.srv.ServeHTTP(rec, req)
					answer <- rec
				}()
				if blocked != nil {
					select {
					case rec := <-answer:
						t.Fatalf("did not wait: %d %s", rec.Code, rec.Body)
					case <-time.After(200 * time.Millisecond):
					}
					blocked()
				}
				rec := <-answer
				if rec.Code != want || strings.Contains(rec.Body.String(), "environment") {
					t.Errorf("%d %s, want %d", rec.Code, rec.Body, want)
				}
				b.sb.mu.Lock()
				files := b.sb.bytes["/workspace/a"] != nil
				b.sb.mu.Unlock()
				if files != tc.files {
					t.Errorf("files extracted: %v", files)
				}
				pod, err := b.st.GetPod(t.Context(), "p1")
				if tc.rollback {
					if !errors.Is(err, model.ErrNotFound) {
						t.Errorf("the new Pod is still there: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if (len(pod.Env) > 0) != tc.env || pod.CPULimit != 0 {
					t.Errorf("env %v, limit %v", pod.Env, pod.CPULimit)
				}
				if bots, err := b.st.ListBotsByPod(t.Context(), "p1"); err != nil || len(bots) != 0 {
					t.Errorf("bots %v, %v", bots, err)
				}
			})
		}
	}
}
