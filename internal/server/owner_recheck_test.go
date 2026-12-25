package server_test

import (
	"net/http"
	"net/http/httptest"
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
