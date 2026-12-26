package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// lockFaults makes the steps of a Pod's lock fail, and counts the resets.
type lockFaults struct {
	mu     sync.Mutex
	fail   map[string]error
	resets int
	hook   func()             // called in each reset
	edited func()             // called after each EditPod
	used   func()             // called when a security key was checked
	gone   func(podID string) // called before each DeletePod
	made   func(podID string) // called before each CreateBot
	listed func()             // called before each ListBotsByPod
}

func (f *lockFaults) set(step string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = map[string]error{step: err}
}

func (f *lockFaults) at(step string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail[step]
}

func (f *lockFaults) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resets
}

type lockFaultStore struct {
	*store.SQLiteStore
	*lockFaults
}

func (s lockFaultStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	if err := s.at("get pod"); err != nil {
		return model.Pod{}, err
	}
	return s.SQLiteStore.GetPod(ctx, id)
}

func (s lockFaultStore) ListBotsByPod(ctx context.Context, id string) ([]model.Bot, error) {
	s.mu.Lock()
	listed := s.listed
	s.mu.Unlock()
	if listed != nil {
		listed()
	}
	if err := s.at("list bots"); err != nil {
		return nil, err
	}
	return s.SQLiteStore.ListBotsByPod(ctx, id)
}

func (s lockFaultStore) ListTasksByPod(ctx context.Context, id string) ([]model.Bot, error) {
	if err := s.at("list tasks"); err != nil {
		return nil, err
	}
	return s.SQLiteStore.ListTasksByPod(ctx, id)
}

func (s lockFaultStore) EditPod(ctx context.Context, id string, edit func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	before, after, err = s.SQLiteStore.EditPod(ctx, id, edit)
	if s.edited != nil {
		s.edited()
	}
	return before, after, err
}

func (s lockFaultStore) UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, at time.Time) error {
	if s.used != nil {
		s.used()
	}
	return s.SQLiteStore.UpdateWebAuthnCredentialUsage(ctx, id, signCount, at)
}

func (s lockFaultStore) CreateBot(ctx context.Context, b model.Bot) (model.Bot, error) {
	if err := s.at("create bot"); err != nil {
		return model.Bot{}, err
	}
	if s.made != nil {
		s.made(b.PodID)
	}
	return s.SQLiteStore.CreateBot(ctx, b)
}

func (s lockFaultStore) DeletePod(ctx context.Context, id string) error {
	if s.gone != nil {
		s.gone(id)
	}
	if err := s.at("delete pod"); err != nil {
		return err
	}
	return s.SQLiteStore.DeletePod(ctx, id)
}

type lockFaultSandbox struct {
	*fakeSandbox
	*lockFaults
}

func (s lockFaultSandbox) DetachEncryptedWorkspace(context.Context, model.Pod) error {
	return s.at("unmount")
}

func (s lockFaultSandbox) ResetPodVM(context.Context, model.Pod) error {
	s.lockFaults.mu.Lock()
	s.resets++
	hook := s.hook
	s.lockFaults.mu.Unlock()
	if hook != nil {
		hook()
	}
	return s.at("reset")
}

// ServePodSSH has a session that ends with ctx.
func (s lockFaultSandbox) ServePodSSH(ctx context.Context, _ model.Pod, _ []string) (*sandbox.SSHSession, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

const lockRPID = "ratchet.example.com"

// lockHarness is a server with the encrypted Pod "p", which has the bot "b" and is unlocked.
type lockHarness struct {
	*lockFaults
	st  *store.SQLiteStore
	vt  *vault.Vault
	srv *server.Server
	fa  *fakeActor
	sb  *fakeSandbox
	hub *fakeHub
	pod model.Pod
	dek []byte
}

func newLockHarness(t *testing.T) *lockHarness {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &lockHarness{lockFaults: &lockFaults{}, st: st, vt: vault.New(), dek: bytes.Repeat([]byte("k"), 32), fa: &fakeActor{st: st}, hub: &fakeHub{}}
	h.sb = newFakeSandbox()
	h.srv = server.New(server.Deps{Cfg: config.Config{AuthMode: "proxy", DataDir: filepath.Join(tmp, "data"), WebAuthnRPID: lockRPID, WebAuthnOrigin: "https://" + lockRPID}, Store: lockFaultStore{st, h.lockFaults},
		Sandbox: lockFaultSandbox{h.sb, h.lockFaults}, Hub: h.hub, Actor: h.fa, Vault: h.vt, UserFromContext: func(context.Context) string { return "u@example.com" }})
	st.SetKeyring(h.vt)
	if _, err := st.EnsureUser(t.Context(), "u@example.com", "", ""); err != nil {
		t.Fatal(err)
	}
	h.pod = model.Pod{ID: "p", Slug: "p", CreatedBy: "u@example.com", Encrypted: true, EncryptedDEK: "x", AutoLockSeconds: 3600}
	h.vt.UnlockPodWithDEK(h.pod, h.dek)
	if h.pod, err = st.CreatePod(t.Context(), h.pod); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(t.Context(), model.Bot{ID: "b", PodID: "p", Name: "b"}); err != nil {
		t.Fatal(err)
	}
	return h
}

// expire lets the time of the Pod run out. The Vault has only the real clock.
func (h *lockHarness) expire() {
	h.vt.UpdatePodAutoLock("p", 1)
	time.Sleep(1100 * time.Millisecond)
}

func (h *lockHarness) due() bool { return slices.Contains(h.vt.SweepExpired(), "p") }

// While a step of the lock fails, as when the engine is down, the Pod stays locked and the
// lock is tried again at each sweep, with one line in the log. It is done once it works, with
// another line.
func TestAutoLockIsTriedAgain(t *testing.T) {
	const every = 100 * time.Millisecond
	down := errors.New("engine is down")
	foreign := fmt.Errorf("theirs: %w", sandbox.ErrForeignInstance)
	for _, c := range []struct {
		step string
		err  error
		done bool
	}{
		{"get pod", down, false}, {"list bots", down, false}, {"list tasks", down, false}, {"unmount", down, false}, {"reset", down, false},
		{"reset", errors.Join(foreign, down), false}, {"reset", foreign, true}, {"unmount", foreign, true},
	} {
		t.Run(fmt.Sprint(c.step, " ", c.err), func(t *testing.T) {
			h := newLockHarness(t)
			h.expire()
			h.set(c.step, c.err)
			var logged bytes.Buffer
			before := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(before)
			ctx, stop := context.WithCancel(t.Context())
			began := time.Now()
			h.vt.StartAutoLocker(ctx, every)
			for !(c.done && h.count() > 0) && time.Since(began) < 6*every {
				time.Sleep(every / 10)
			}
			if h.due() == c.done {
				t.Errorf("still to be done: %v", !c.done)
			}
			if !c.done && !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() {
				t.Error("unlocked although the lock is not finished")
			}
			h.set("", nil)
			for end := time.Now().Add(10 * time.Second); h.due() && time.Now().Before(end); {
				time.Sleep(every / 10)
			}
			tries := int(time.Since(began)/every) + 1
			stop()
			time.Sleep(every / 2) // the last sweep
			log.SetOutput(before)
			if h.due() || h.count() == 0 {
				t.Error("not finished although it works again")
			}
			if h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() {
				t.Error("does not unlock")
			}
			lines := strings.Count(logged.String(), "\n")
			want := 2
			if c.done {
				want = 0
			}
			if lines != want || h.count() > tries+1 {
				t.Errorf("%d lines and %d resets in %d sweeps:\n%s", lines, h.count(), tries, logged.String())
			}
			if strings.Contains(logged.String(), string(h.dek)) {
				t.Error("the key is in the log")
			}
		})
	}
}

func (h *lockHarness) do(method, path, body string) *httptest.ResponseRecorder {
	return h.api(method, "/api/pods/p"+path, body)
}

func (h *lockHarness) api(method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if strings.HasPrefix(path, "/api/ssh/") {
		req.Header.Set("Authorization", "Bearer client-1.secret-1")
	}
	h.srv.ServeHTTP(rec, req)
	return rec
}

// What a lock by its owner could not finish is still to be done, and until then the Pod is
// not unlocked. An unlock during it waits, and is not hit by the reset.
func TestLockByOwner(t *testing.T) {
	h := newLockHarness(t)
	for _, step := range []string{"unmount", "reset"} {
		h.set(step, errors.New("engine is down"))
		if rec := h.do(http.MethodPost, "/lock", ""); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if _, usable := h.vt.PeekPodDEK("p"); usable || !h.due() || !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() {
			t.Errorf("%s fails: usable %v, still to be done %v, or unlocked all the same", step, usable, h.due())
		}
		h.set("", nil)
		if h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() || h.due() {
			t.Errorf("%s: not unlocked after it", step)
		}
	}

	unlocked := make(chan bool, 1)
	h.hook = func() {
		go func() { unlocked <- !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() }()
		time.Sleep(50 * time.Millisecond)
		if _, usable := h.vt.PeekPodDEK("p"); usable {
			t.Error("unlocked just before the reset")
		}
	}
	h.do(http.MethodPost, "/lock", "")
	if !<-unlocked {
		t.Error("not unlocked after the lock")
	}
}

// A lock, whatever its cause, also drops the spoken summaries of the Pod's messages.
func TestLockDropsSpokenSummaries(t *testing.T) {
	for _, by := range []string{"its owner", "the auto-locker"} {
		h := newLockHarness(t)
		task, err := h.st.CreateTask(t.Context(), model.Bot{ID: "t", PodID: "p", ParentBotID: "b", Name: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.CreatePod(t.Context(), model.Pod{ID: "q", Slug: "q"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.CreateBot(t.Context(), model.Bot{ID: "other", PodID: "q", Name: "other"}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"b", task.ID, "other"} {
			if err := h.srv.CacheTTSSummary(model.Pod{}, id, "secret"); err != nil {
				t.Fatal(err)
			}
		}
		if by == "its owner" {
			h.do(http.MethodPost, "/lock", "")
		} else {
			h.expire()
			h.vt.StartAutoLocker(t.Context(), time.Hour)
			for end := time.Now().Add(10 * time.Second); h.due() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		}
		if h.srv.CachedTTSSummary("b") != "" || h.srv.CachedTTSSummary(task.ID) != "" || h.srv.CachedTTSSummary("other") == "" {
			t.Errorf("by %s: a summary is left, or one of another Pod is gone", by)
		}
	}
}

// A summary is ready just when its Pod is locked. It is not kept after the lock.
func TestLockWhileSummaryIsWritten(t *testing.T) {
	h := newLockHarness(t)
	release := h.srv.HoldTTSSummaries()
	written := make(chan error, 1)
	go func() { written <- h.srv.CacheTTSSummary(h.pod, "b", "secret") }()
	time.Sleep(50 * time.Millisecond) // it waits for the cache
	h.vt.LockPod("p")
	release()
	if err := <-written; !errors.Is(err, model.ErrPodLocked) || h.srv.CachedTTSSummary("b") != "" {
		t.Errorf("%v, and the summary is %q", err, h.srv.CachedTTSSummary("b"))
	}
}

func (h *lockHarness) wantTime(t *testing.T, what string, seconds int) {
	t.Helper()
	if got := h.vt.PodAutoLockSeconds(h.pod); got != seconds {
		t.Errorf("%s: locks after %d s, want %d", what, got, seconds)
	}
}

func (h *lockHarness) put(t *testing.T, body string) {
	t.Helper()
	if rec := h.do(http.MethodPut, "", body); rec.Code != http.StatusOK {
		t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
	}
}

// Only a save that has the auto-lock time ends a "+24h".
func TestSaveKeepsExtendedTime(t *testing.T) {
	h := newLockHarness(t)
	if _, err := h.vt.ReupPodUnlock(h.pod, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	h.put(t, `{"display_name": "new"}`)
	h.wantTime(t, "another setting", 86400)
	h.put(t, `{"auto_lock_seconds": 3600}`)
	h.wantTime(t, "the time, as it is stored", 3600)
	h.put(t, `{"auto_lock_seconds": 1800}`)
	h.wantTime(t, "another time", 1800)
}

// Of two saves of the time the Vault goes by the one that was stored last, although it is
// told of the first one late.
func TestVaultHasTimeStoredLast(t *testing.T) {
	h := newLockHarness(t)
	var first atomic.Bool
	stored, goOn := make(chan struct{}), make(chan struct{})
	h.edited = func() {
		if first.CompareAndSwap(false, true) {
			close(stored)
			<-goOn
		}
	}
	done := make(chan struct{}, 2)
	go func() { h.put(t, `{"auto_lock_seconds": 7200}`); done <- struct{}{} }()
	<-stored
	go func() { h.put(t, `{"auto_lock_seconds": 600}`); done <- struct{}{} }()
	left := 2
	select {
	case <-done:
		left--
	case <-time.After(300 * time.Millisecond): // it waits for the first
	}
	close(goOn)
	for range left {
		<-done
	}
	if pod, err := h.st.GetPod(t.Context(), "p"); err != nil || pod.AutoLockSeconds != 600 {
		t.Errorf("stored: %d, %v", pod.AutoLockSeconds, err)
	}
	h.wantTime(t, "in the end", 600)
}

// call does a request that must succeed.
func (h *lockHarness) call(t *testing.T, path string, body, answer any) {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := h.api(http.MethodPost, path, string(b))
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), answer); err != nil {
		t.Fatal(err)
	}
}

// newPodWithKey enrolls a security key and makes an encrypted Pod for it. touch has the key
// answer the challenge that it gets from path, for the request that comes next.
func (h *lockHarness) newPodWithKey(t *testing.T) (pod model.Pod, touch func(path string) map[string]any) {
	t.Helper()
	challenge := func(b model.WebAuthnBeginResponse) string { return b.PublicKey.(map[string]any)["challenge"].(string) }
	const origin = "https://" + lockRPID
	var begin model.WebAuthnBeginResponse
	h.call(t, "/api/security/webauthn/register/begin", map[string]any{"name": "key"}, &begin)
	priv, reg := testBuildP256Attestation(lockRPID, challenge(begin), origin, []byte("key"))
	prf := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	var enrolled model.WebAuthnFinishRegisterResponse
	h.call(t, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{ChallengeID: begin.ChallengeID, Name: "key", PRFOutput: prf, Credential: reg}, &enrolled)
	h.call(t, "/api/pods", map[string]any{"slug": "q", "encrypted": true, "auto_lock_seconds": 7200}, &pod)
	count := uint32(1)
	return pod, func(path string) map[string]any {
		var begin struct {
			model.WebAuthnBeginResponse
			Challenge string `json:"challenge"` // for ssh
		}
		h.call(t, path, map[string]any{}, &begin)
		if begin.Challenge == "" {
			begin.Challenge = challenge(begin.WebAuthnBeginResponse)
		}
		count++
		return map[string]any{"method": "webauthn", "challenge_id": begin.ChallengeID,
			"credential": testBuildP256Assertion(lockRPID, begin.Challenge, origin, []byte("key"), priv, count), "prf_output": prf}
	}
}

// The auto-lock time is made shorter while the security key for "+0h" is checked. The new
// time applies.
func TestReupHasTimeStoredMeanwhile(t *testing.T) {
	h := newLockHarness(t)
	pod, touch := h.newPodWithKey(t)
	body := touch("/api/pods/" + pod.ID + "/unlock/reup/begin")
	h.used = func() {
		if rec := h.api(http.MethodPut, "/api/pods/"+pod.ID, `{"auto_lock_seconds": 600}`); rec.Code != http.StatusOK {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	body["hours"] = 0
	var answer map[string]any
	h.call(t, "/api/pods/"+pod.ID+"/unlock/reup", body, &answer)
	if got := h.vt.PodAutoLockSeconds(pod); got != 600 || answer["auto_lock_seconds"] != 600.0 {
		t.Errorf("locks after %d s, answer %v; want 600", got, answer)
	}
}

// The Pod is locked while the security key of an unlock is checked. It stays locked.
func TestLockWhileKeyIsChecked(t *testing.T) {
	t.Run("web UI", func(t *testing.T) {
		testLockWhileKeyIsChecked(t, "/api/security/webauthn/authenticate/begin", "/api/pods/%s/unlock")
	})
	t.Run("ssh", func(t *testing.T) {
		testLockWhileKeyIsChecked(t, "/api/ssh/pods/q/unlock/begin", "/api/ssh/pods/%s/unlock/finish")
	})
}

func testLockWhileKeyIsChecked(t *testing.T, begin, finish string) {
	h := newLockHarness(t)
	pod, touch := h.newPodWithKey(t)
	(&sshTestEnv{st: h.st}).addClient(t, "client-1", "u@example.com", "secret-1")
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)
	unlock := func() int {
		req := touch(begin)
		if strings.HasPrefix(finish, "/api/ssh/") {
			delete(req, "method")
		}
		body, _ := json.Marshal(req)
		return h.api(http.MethodPost, fmt.Sprintf(finish, pod.ID), string(body)).Code
	}
	h.used = func() { h.call(t, "/api/pods/"+pod.ID+"/lock", nil, new(any)) }
	if code := unlock(); code != http.StatusLocked || logged.Len() > 0 {
		t.Errorf("%d, want 423 and nothing in the log:\n%s", code, logged.String())
	}
	if _, usable := h.vt.PeekPodDEK(pod.ID); usable {
		t.Error("the key can be used")
	}
	h.used = nil
	if code := unlock(); code != http.StatusOK {
		t.Errorf("an unlock after the lock: %d", code)
	}
}

// After an unlock the sandbox fails to tell the state of the Pod, which can run: all pages hear
// that it is unlocked, and not that it is stopped, with which they would not ask again.
func TestUnlockWithoutStatus(t *testing.T) {
	for begin, finish := range map[string]string{
		"/api/security/webauthn/authenticate/begin": "/api/pods/%s/unlock",
		"/api/ssh/pods/q/unlock/begin":              "/api/ssh/pods/%s/unlock/finish",
	} {
		h := newLockHarness(t)
		pod, touch := h.newPodWithKey(t)
		(&sshTestEnv{st: h.st}).addClient(t, "client-1", "u@example.com", "secret-1")
		for _, c := range []struct {
			err         error
			state, says string
		}{
			{errors.New("engine is down"), model.PodStateUnknown, "the sandbox did not answer in time"},
			{foreignErr(), "reaped", foreignErr().Error()},
			{nil, "reaped", ""},
		} {
			h.sb.statusErr = c.err
			h.call(t, "/api/pods/"+pod.ID+"/lock", nil, new(any))
			events := len(h.hub.events())
			req := touch(begin)
			if strings.HasPrefix(finish, "/api/ssh/") {
				delete(req, "method")
			}
			var answer struct {
				VMStatus *model.PodVMStatus `json:"vm_status"` // not for ssh
			}
			h.call(t, fmt.Sprintf(finish, pod.ID), req, &answer)
			var told []model.PodVMStatus
			for _, ev := range h.hub.events()[events:] {
				if ev.Type == "pod_vm_status" {
					told = append(told, ev.Payload.(model.PodVMStatus))
				}
			}
			if len(told) != 1 {
				t.Errorf("%s, %v: events %+v", finish, c.err, told)
			}
			if answer.VMStatus != nil {
				told = append(told, *answer.VMStatus)
			}
			for _, st := range told {
				if st.State != c.state || st.Error != c.says || st.Locked || !st.Encrypted {
					t.Errorf("%s, %v: %+v, want %s %q", finish, c.err, st, c.state, c.says)
				}
			}
		}
	}
}

// A new Pod is taken back since its bot could not be created. An unlock just before that
// leaves no key.
func TestNewPodTakenBackLeavesNoKey(t *testing.T) {
	h := newLockHarness(t)
	seedVaultConfig(t, h.st, "u@example.com")
	h.set("create bot", errors.New("disk I/O error"))
	taken := ""
	h.gone = func(id string) {
		taken = id
		if h.vt.UnlockPodWithDEK(model.Pod{ID: id, Encrypted: true}, h.dek).IsZero() {
			t.Error("not unlocked")
		}
	}
	if rec := h.api(http.MethodPost, "/api/pods", `{"slug": "q", "encrypted": true}`); rec.Code != http.StatusInternalServerError {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if _, usable := h.vt.PeekPodDEK(taken); taken == "" || usable {
		t.Errorf("Pod %q: the key is still there", taken)
	}
}

// A new Pod is locked before the request that made it is done. It stays locked.
func TestNewPodLockedAtOnce(t *testing.T) {
	h := newLockHarness(t)
	seedVaultConfig(t, h.st, "u@example.com")
	h.made = func(id string) { h.call(t, "/api/pods/"+id+"/lock", nil, new(any)) }
	var pod model.Pod
	h.call(t, "/api/pods", map[string]any{"slug": "q", "encrypted": true}, &pod)
	if _, usable := h.vt.PeekPodDEK(pod.ID); usable || !pod.Locked {
		t.Errorf("usable %v, locked in the answer: %v", usable, pod.Locked)
	}
	h.made = nil
	h.call(t, "/api/pods", map[string]any{"slug": "r", "encrypted": true}, &pod)
	if _, usable := h.vt.PeekPodDEK(pod.ID); !usable || pod.Locked {
		t.Errorf("one that nobody locks: usable %v, locked in the answer: %v", usable, pod.Locked)
	}
}

// A Pod could not be deleted. What was left to do of its lock still is, before an unlock.
func TestFailedDeletionKeepsLockDue(t *testing.T) {
	for _, was := range []string{"unlocked", "locked, but not finished"} {
		h := newLockHarness(t)
		if was != "unlocked" {
			h.set("reset", errors.New("engine is down"))
			h.do(http.MethodPost, "/lock", "")
		}
		h.set("delete pod", errors.New("disk I/O error"))
		if err := h.srv.DeletePodAndResources(t.Context(), h.pod); err == nil {
			t.Fatal("deleted")
		}
		before := h.count()
		if _, usable := h.vt.PeekPodDEK("p"); usable || !h.due() {
			t.Errorf("%s: usable %v, still to be done %v", was, usable, h.due())
		}
		h.set("reset", errors.New("engine is down"))
		if !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() {
			t.Errorf("%s: unlocked although the reset fails", was)
		}
		h.set("", nil)
		if h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() || h.count() != before+2 {
			t.Errorf("%s: not unlocked, or not after a reset (%d)", was, h.count()-before)
		}
		if err := h.srv.DeletePodAndResources(t.Context(), h.pod); err != nil || h.due() {
			t.Errorf("%s: %v, still to be done after the deletion: %v", was, err, h.due())
		}
	}
}

// The time of a Pod runs out during a session, which sees it before the auto-locker does and
// ends what runs in the Pod. An unlock just then waits for that, and is not hit by it.
func TestSessionThatExpiresDoesNotHitUnlock(t *testing.T) {
	const client = "Bearer client-1.secret-1"
	for name, connect := range map[string]func(t *testing.T, url string) *bufio.Reader{
		"terminal": func(t *testing.T, url string) *bufio.Reader {
			_, br := wsTestDial(t, url, "/api/pods/p/terminal/ws?mode=start")
			if m := wsReadText(t, br); m["type"] != "ready" {
				t.Fatalf("%v", m)
			}
			return br
		},
		"ssh": func(t *testing.T, url string) *bufio.Reader {
			_, br := sshWSDial(t, url, "/api/ssh/pods/p/connect", client)
			return br
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newLockHarness(t)
			on := true
			if _, _, err := h.st.EditPod(t.Context(), "p", func(model.Pod) (model.PodChange, error) { return model.PodChange{SSHEnabled: &on}, nil }); err != nil {
				t.Fatal(err)
			}
			if err := h.st.SetPodMember(t.Context(), "p", "u@example.com", model.PodRoleOwner); err != nil {
				t.Fatal(err)
			}
			(&sshTestEnv{st: h.st}).addClient(t, "client-1", "u@example.com", "secret-1")
			ts := httptest.NewServer(h.srv)
			defer ts.Close()
			br := connect(t, ts.URL)

			unlocked := make(chan bool, 1)
			var once sync.Once
			h.lockFaults.mu.Lock()
			h.listed = func() {
				once.Do(func() {
					go func() { unlocked <- !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() }()
					time.Sleep(100 * time.Millisecond)
				})
			}
			h.hook = func() {
				if _, usable := h.vt.PeekPodDEK("p"); usable {
					t.Error("the Pod is reset although it was unlocked again")
				}
			}
			h.lockFaults.mu.Unlock()
			h.vt.UpdatePodAutoLock("p", 1)
			for m := wsReadText(t, br); m["type"] != "locked"; m = wsReadText(t, br) {
			}
			select {
			case ok := <-unlocked:
				if !ok {
					t.Error("not unlocked after the lock")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("nothing was ended in the Pod")
			}
			if h.count() != 1 || h.due() {
				t.Errorf("%d resets, still to be done %v", h.count(), h.due())
			}
		})
	}
}

// The settings of a Pod are saved just when its time has run out. What runs in it ends, and an
// unlock during that waits for it and is not hit. A Pod whose lock is done is left alone.
func TestSaveOfExpiredPodDoesNotHitUnlock(t *testing.T) {
	h := newLockHarness(t)
	unlocked := make(chan bool, 1)
	var once sync.Once
	h.lockFaults.mu.Lock()
	h.hook = func() {
		once.Do(func() {
			go func() { unlocked <- !h.vt.UnlockPodWithDEK(h.pod, h.dek).IsZero() }()
			time.Sleep(100 * time.Millisecond)
			if _, usable := h.vt.PeekPodDEK("p"); usable {
				t.Error("unlocked while the Pod is being reset")
			}
		})
	}
	h.lockFaults.mu.Unlock()
	h.expire()
	h.put(t, `{"display_name": "new"}`)
	select {
	case ok := <-unlocked:
		if !ok {
			t.Error("not unlocked after the lock")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was ended in the Pod")
	}
	if h.count() != 1 || h.due() {
		t.Errorf("%d resets, still to be done %v", h.count(), h.due())
	}
	h.do(http.MethodPost, "/lock", "")
	h.put(t, `{"display_name": "newer"}`)
	if h.count() != 2 {
		t.Errorf("%d resets, want 2: a Pod whose lock is done was reset", h.count())
	}
}
