package server_test

import (
	"context"
	"encoding/json"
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
		"the Pod, a new one": {rollback: true, env: true, arrange: func(b *bootAPI, lose func()) func() {
			b.sb.importApplied = lose
			return nil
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
				_, owner, stop := b.hub.SubscribeClient("u-owner")
				defer stop()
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
				ev := importEnds(owner)
				if len(ev) != 1 || ev[0].Removed || strings.Contains(ev[0].Error, "environment") != tc.env ||
					strings.Contains(ev[0].Error, "The Pod was not removed") != tc.rollback {
					t.Errorf("the owner's events %+v", ev)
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

// An import with rollback_on_error fails, and who began it has lost the Pod by the time it
// would be removed: it stays, and its owner is told.
func TestFailedImportRemovesNoPodOfAnother(t *testing.T) {
	body := archive(`{"pod":{"env":{"K":"v"}}}`, map[string]string{"a": "a"})
	for name, when := range map[string]string{"never": "", "before the failure": "extracting", "after the failure": "rolling back",
		"while the removal waits for the Pod": "waiting", "then it cannot be checked": "failing"} {
		t.Run(name, func(t *testing.T) {
			b := newBootAPI(t)
			if err := b.st.SetPodMember(t.Context(), "p1", "u-editor", model.PodRoleOwner); err != nil {
				t.Fatal(err)
			}
			lose := func() {
				if err := b.st.RemovePodMember(t.Context(), "p1", "u-editor"); err != nil {
					t.Error(err)
				}
			}
			st := &lostStore{failingClearStore: b.fst}
			b.serveWith(st, b.sb)
			b.sb.lateErr = errors.New("bad file private-name.txt")
			checks := 0
			b.sb.extracting = func() {
				if when == "extracting" {
					lose()
				}
				st.check = func(userID, _ string) {
					if userID != "u-editor" {
						return
					}
					// The first is whether they may read why it failed.
					if checks++; checks == 2 && when == "rolling back" {
						lose()
					}
				}
			}
			b.sb.removing = func() {
				switch when {
				case "waiting":
					lose()
				case "failing":
					st.err = errors.New("disk I/O error")
				}
			}
			_, owner, stop := b.hub.SubscribeClient("u-owner")
			defer stop()
			answer := string(b.do("editor", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", body, 500))
			if strings.Contains(answer, "private-name.txt") != (when == "") {
				t.Errorf("who began it is told %s", answer)
			}
			pod, err := b.st.GetPod(t.Context(), "p1")
			ev := importEnds(owner)
			if when == "failing" {
				// Nor whether the owner may read it.
				if len(ev) != 1 || ev[0].Removed || err != nil || b.sb.removals != 0 || !strings.Contains(ev[0].Error, "could not be checked") {
					t.Errorf("the Pod: %v, removed %d times, the owner's events %+v", err, b.sb.removals, ev)
				}
				return
			}
			if len(ev) != 1 || !strings.Contains(ev[0].Error, "private-name.txt") {
				t.Fatalf("the owner's events %+v", ev)
			}
			if when == "" {
				if !errors.Is(err, model.ErrNotFound) || !ev[0].Removed {
					t.Errorf("the new Pod is still there: %v, %+v", err, ev)
				}
				return
			}
			if err != nil || pod.Env["K"] != "v" || b.sb.removals != 0 {
				t.Errorf("the Pod: %v, env %v, removed %d times", err, pod.Env, b.sb.removals)
			}
			if ev[0].Removed || !strings.Contains(ev[0].Error, "The Pod was not removed") || !strings.Contains(ev[0].Error, "environment") {
				t.Errorf("the owner's event %+v", ev[0])
			}
		})
	}
}

// An import ends with ErrPodDeleted because somebody's delete of the Pod was begun, but that
// failed: the Pod is there. Who began the import removes it only if they own it still.
func TestImportEndedByADeleteThatFailed(t *testing.T) {
	for _, lost := range []bool{false, true} {
		b := newBootAPI(t)
		if err := b.st.SetPodMember(t.Context(), "p1", "u-editor", model.PodRoleOwner); err != nil {
			t.Fatal(err)
		}
		b.sb.gate, b.sb.lateErr = b.srv, model.ErrPodDeleted
		b.sb.extracting = func() {
			if lost {
				if err := b.st.RemovePodMember(t.Context(), "p1", "u-editor"); err != nil {
					t.Error(err)
				}
			}
		}
		_, owner, stop := b.hub.SubscribeClient("u-owner")
		defer stop()
		b.do("editor", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", archive(`{"pod":{"env":{"K":"v"}}}`, map[string]string{"a": "a"}), 409)
		if _, err := b.st.GetPod(t.Context(), "p1"); (err == nil) != lost || (b.sb.removals == 0) != lost {
			t.Errorf("lost %v: the Pod: %v, removed %d times", lost, err, b.sb.removals)
		}
		ev := importEnds(owner)
		if len(ev) != 1 || ev[0].Removed == lost || strings.Contains(ev[0].Error, "The Pod was not removed") != lost || strings.Contains(ev[0].Error, "environment") != lost {
			t.Errorf("lost %v: the owner's events %+v", lost, ev)
		}
	}
}

// The same, and the removal of the Pod fails too, or none was asked for: the Pod is still there
// with what the import stored, and both who began it and the owner are told so.
func TestImportEndedByADeleteLeavesThePod(t *testing.T) {
	for _, tc := range []struct {
		query    string
		lateErr  error
		code     int
		removals int
	}{
		{"?rollback_on_error=1", model.ErrPodDeleted, 409, 1},
		{"?rollback_on_error=1", errors.New("bad file"), 500, 1},
		{"", model.ErrPodDeleted, 409, 0},
	} {
		b := newBootAPI(t)
		b.sb.gate, b.sb.lateErr, b.sb.removeErr = b.srv, tc.lateErr, errors.New("the engine is down")
		_, owner, stop := b.hub.SubscribeClient("u-owner")
		defer stop()
		answer := string(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import"+tc.query, archive(`{"pod":{"env":{"K":"v"}}}`, map[string]string{"a": "a"}), tc.code))
		if _, err := b.st.GetPod(t.Context(), "p1"); err != nil || b.sb.removals != tc.removals {
			t.Errorf("%s, %v: the Pod: %v, removed %d times", tc.query, tc.lateErr, err, b.sb.removals)
		}
		ev := importEnds(owner)
		if len(ev) != 1 || ev[0].Removed {
			t.Fatalf("%s, %v: the owner's events %+v", tc.query, tc.lateErr, ev)
		}
		for _, text := range []string{answer, ev[0].Error} {
			if !strings.Contains(text, tc.lateErr.Error()) || !strings.Contains(text, "environment variables") ||
				strings.Contains(text, "The Pod could not be removed: the engine is down.") != (tc.removals > 0) {
				t.Errorf("%s, %v: told %s", tc.query, tc.lateErr, text)
			}
		}
	}
}

// Who began the import loses the Pod while its removal, which then fails, runs: the engine's
// words are not for them, in the answer or an event. The owner is told.
func TestAccessLostDuringAFailedRemoval(t *testing.T) {
	const neutral = "The reason is not shown: you no longer have access to the Pod."
	for _, disabled := range []bool{false, true} {
		for _, id := range []string{"", "&import_id=" + importID1} {
			b := newBootAPI(t)
			if err := b.st.SetPodMember(t.Context(), "p1", "u-editor", model.PodRoleOwner); err != nil {
				t.Fatal(err)
			}
			b.sb.gate, b.sb.lateErr, b.sb.removeErr = b.srv, errors.New("bad file private-name.txt"), errors.New("the engine is down")
			b.sb.onRemove = func() {
				var err error
				if disabled {
					var u model.User
					if u, err = b.st.GetUser(context.Background(), "u-editor"); err == nil {
						u.Disabled = true
						_, err = b.st.UpdateUserAdmin(context.Background(), u)
					}
				} else {
					err = b.st.RemovePodMember(context.Background(), "p1", "u-editor")
				}
				if err != nil {
					t.Error(err)
				}
			}
			_, owner, stop := b.hub.SubscribeClient("u-owner")
			defer stop()
			_, editor, stop := b.hub.SubscribeClient("u-editor")
			defer stop()
			var answer struct{ Error string }
			raw := b.do("editor", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1"+id, archive(`{"pod":{"env":{"K":"v"}}}`, map[string]string{"a": "a"}), 500)
			if err := json.Unmarshal(raw, &answer); err != nil || answer.Error != neutral {
				t.Errorf("disabled %v, %q: answered %s", disabled, id, raw)
			}
			if b.sb.removals != 1 {
				t.Errorf("removed %d times", b.sb.removals)
			}
			// Only one with an import id is told by an event as well.
			if ev := importEnds(editor); (len(ev) == 0) != (id == "") || len(ev) > 0 && ev[0].Error != neutral {
				t.Errorf("disabled %v, %q: the events of who began it %+v", disabled, id, ev)
			}
			if ev := importEnds(owner); len(ev) != 1 || !strings.Contains(ev[0].Error, "private-name.txt") || !strings.Contains(ev[0].Error, "could not be removed: the engine is down.") {
				t.Errorf("disabled %v, %q: the owner's events %+v", disabled, id, ev)
			}
		}
	}
}

// The Pod's owner is disabled during that removal: the event does not have the text either.
func TestOwnerDisabledDuringAFailedRemoval(t *testing.T) {
	b := newBootAPI(t)
	if err := b.st.SetPodMember(t.Context(), "p1", "u-editor", model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}
	b.sb.gate, b.sb.lateErr, b.sb.removeErr = b.srv, errors.New("bad file"), errors.New("the engine is down")
	b.sb.onRemove = func() {
		u, err := b.st.GetUser(context.Background(), "u-owner")
		if err == nil {
			u.Disabled = true
			_, err = b.st.UpdateUserAdmin(context.Background(), u)
		}
		if err != nil {
			t.Error(err)
		}
	}
	_, owner, stop := b.hub.SubscribeClient("u-owner")
	defer stop()
	raw := string(b.do("editor", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", archive(`{"pod":{"env":{"K":"v"}}}`, map[string]string{"a": "a"}), 500))
	if !strings.Contains(raw, "the engine is down") {
		t.Errorf("who began it is told %s", raw)
	}
	for _, ev := range importEnds(owner) {
		if !strings.Contains(ev.Error, "The reason is not shown") {
			t.Errorf("the owner's event %+v", ev)
		}
	}
}
