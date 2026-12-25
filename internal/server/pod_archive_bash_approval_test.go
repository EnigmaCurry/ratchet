package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// importManifest is what an import does with the manifest.
func (s *Server) importManifest(ctx context.Context, pod model.Pod, m podArchiveManifest) (bots, warnings []string, err error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.deps.Store.EnsureUser(ctx, pod.OwnerUserID, pod.OwnerUserID, model.UserRoleUser); err != nil {
		return nil, nil, err
	}
	im := &podArchiveImport{s: s, podID: pod.ID, user: pod.OwnerUserID}
	if _, err := im.beforeExtract(ctx, model.ArchiveManifest{Data: raw}); err != nil {
		return nil, nil, err
	}
	return s.restorePodArchive(ctx, pod, *im.manifest, nil)
}

func TestPodArchiveBashApprovalPolicyRoundTripAndValidation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}

	hours := 12
	pol := &model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeRules,
		TimeoutHours: &hours,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *", Comment: "destructive"},
			{Action: model.BashApprovalActionAllow, Pattern: "git status"},
		},
	}

	srcPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:        "u1",
		Slug:               "src",
		DisplayName:        "Src",
		BashApprovalPolicy: pol,
	})
	if err != nil {
		t.Fatalf("CreatePod src: %v", err)
	}
	raw, err := s.buildPodArchiveManifest(ctx, srcPod)
	if err != nil {
		t.Fatalf("buildPodArchiveManifest: %v", err)
	}
	var m podArchiveManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if !reflect.DeepEqual(m.Pod.BashApprovalPolicy, pol) {
		t.Fatalf("exported policy = %#v, want %#v", m.Pod.BashApprovalPolicy, pol)
	}

	dstPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: "u1",
		Slug:        "dst",
		DisplayName: "Dst",
	})
	if err != nil {
		t.Fatalf("CreatePod dst: %v", err)
	}
	if _, _, err := s.importManifest(ctx, dstPod, m); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}
	got, err := st.GetPod(ctx, dstPod.ID)
	if err != nil {
		t.Fatalf("GetPod dst: %v", err)
	}
	if !reflect.DeepEqual(got.BashApprovalPolicy, pol) {
		t.Fatalf("restored policy = %#v, want %#v", got.BashApprovalPolicy, pol)
	}

	// Invalid policy in archive is rejected cleanly.
	bad := podArchiveManifest{
		Pod: podArchivePodMeta{
			BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "bogus"},
		},
	}
	if _, _, err := s.importManifest(ctx, dstPod, bad); err == nil || !strings.Contains(err.Error(), "invalid pod archive bash_approval_policy") {
		t.Fatalf("restore with invalid policy: err = %v, want invalid pod archive bash_approval_policy", err)
	}
}

// TestPodArchiveKeepsWhatWasSetDuringTheUpload: the Pod as it was before the
// upload must not be written back.
func TestPodArchiveKeepsWhatWasSetDuringTheUpload(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	archive := podArchiveManifest{Pod: podArchivePodMeta{
		Env: map[string]string{"FROM": "archive"}, CPULimit: 2,
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff},
	}}
	for _, before := range []*model.PodBashApprovalPolicy{nil, {Mode: model.BashApprovalModeRules}} {
		slug := "empty"
		if before != nil {
			slug = "rules"
		}
		stale, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: slug, DisplayName: "Old", BashApprovalPolicy: before})
		if err != nil {
			t.Fatal(err)
		}
		now := stale
		now.DisplayName, now.Env = "New", map[string]string{"SET": "meanwhile"}
		now.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
		if _, err := st.UpdatePod(ctx, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.importManifest(ctx, stale, archive); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetPod(ctx, stale.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !gatesBoot(got.BashApprovalPolicy) || got.DisplayName != "New" || got.Env["SET"] != "meanwhile" || got.Env["FROM"] != "" || got.CPULimit != 2 {
			t.Errorf("%s: policy %+v, name %q, env %v, cpu %v", slug, got.BashApprovalPolicy, got.DisplayName, got.Env, got.CPULimit)
		}
	}
}

// archiveSandbox has start-up files in a running container.
type archiveSandbox struct {
	model.SandboxManager
	files []model.BootFile
	err   error
}

func (f *archiveSandbox) KeepBootUnrun(context.Context, model.Pod)                      {}
func (f *archiveSandbox) BootFileUnrun(context.Context, model.Pod, string, string) bool { return false }
func (f *archiveSandbox) BootContainerRunning(context.Context, model.Pod, string) bool  { return true }
func (f *archiveSandbox) RunApprovedBoot(context.Context, model.Pod, string, model.BootFile) error {
	panic("ran")
}
func (f *archiveSandbox) ReadBootFiles(context.Context, model.Pod) ([]model.BootFile, string, error) {
	return f.files, "c1", f.err
}
func (f *archiveSandbox) NoteBootDecision(context.Context, model.Pod, string) {}

// TestPodArchivePolicies (the security checker's): every stored policy with every
// archive policy. A stored one never changes, and an archive that sets "all" pins
// nothing and asks about what runs.
func TestPodArchivePolicies(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, stored := range []string{"", "off", "rules", "all"} {
		for _, arch := range []string{"", "off", "rules", "all", "bogus"} {
			sb := &archiveSandbox{files: []model.BootFile{{Kind: model.BootFileBootstrap, Content: []byte("echo hi\n"), Runs: true}}}
			s := &Server{deps: Deps{Store: st, Sandbox: sb, Cfg: config.Config{DataDir: tmp, BlobsDir: tmp}}}
			p := model.Pod{OwnerUserID: "u1", Slug: "s" + stored + "-" + arch + "x", DisplayName: "Name"}
			if stored != "" {
				p.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: stored}
			}
			p, err := st.CreatePod(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			m := podArchiveManifest{}
			if arch != "" {
				m.Pod.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: arch}
			}
			if _, _, err := s.importManifest(ctx, p, m); (err != nil) != (arch == "bogus") {
				t.Errorf("%q<-%q: %v", stored, arch, err)
			}
			got, err := st.GetPod(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			mode := ""
			if got.BashApprovalPolicy != nil {
				mode = got.BashApprovalPolicy.Mode
			}
			want := stored
			if stored == "" && arch != "bogus" {
				want = arch
			}
			asks, pins, err := st.ListPodBootFiles(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode != want || got.DisplayName != "Name" || len(pins) != 0 || (len(asks) == 1) != (stored == "" && arch == "all") {
				t.Errorf("stored %q, archive %q: mode %q, %d pins, %d asks", stored, arch, mode, len(pins), len(asks))
			}
			if !s.podPolicy(p.ID).TryLock() {
				t.Errorf("stored %q, archive %q: the lock is still held", stored, arch)
			}
		}
	}
}

// TestPodArchiveTakesThePolicyLock: the parts of an import that read or write the
// Pod's policy or settings wait for a change of its policy.
func TestPodArchiveTakesThePolicyLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "u1", "u1", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: tmp, BlobsDir: tmp}}}
	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: "s", DisplayName: "Old"})
	if err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"mode": func() error {
			_, err := (&podArchiveImport{s: s, podID: pod.ID, user: "u1"}).beforeExtract(ctx, model.ArchiveManifest{Data: []byte(`{"pod":{"bash_approval_policy":{"mode":"all"}}}`)})
			return err
		},
		"mode, afterwards": func() error {
			_, err := (&podArchiveImport{s: s, podID: pod.ID, user: "u1"}).afterExtract(ctx, pod)
			return err
		},
		"other settings": func() error {
			_, _, err := s.restorePodArchive(ctx, pod, podArchiveManifest{Pod: podArchivePodMeta{CPULimit: 2}}, nil)
			return err
		},
	} {
		unlock := s.lockPodPolicy(pod.ID)
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			t.Errorf("%s: written while the policy was being changed (%v)", name, err)
			unlock()
			continue
		case <-time.After(150 * time.Millisecond):
		}
		unlock()
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestPodArchiveOfAnUnreadPolicy: without a policy the manifest would say that
// the Pod is in mode off.
func TestPodArchiveOfAnUnreadPolicy(t *testing.T) {
	if raw, err := (&Server{}).buildPodArchiveManifest(context.Background(), model.Pod{ID: "p", BashApprovalPolicyUnread: true}); err == nil {
		t.Fatalf("manifest %s", raw)
	}
}

// TestUnknownModeGoesBackOnlyWhenNothingIsHeld: mode "all", set because the archive
// does not say its own, stays when there is a file that cannot be approved, when
// the files cannot be read, and when another import has relied on it.
func TestUnknownModeGoesBackOnlyWhenNothingIsHeld(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "u1", "u1", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct {
		sb     archiveSandbox
		second *model.ArchiveManifest
		stays  bool
	}{
		"nothing":        {},
		"a problem":      {sb: archiveSandbox{files: []model.BootFile{{Kind: model.BootFileBootstrap, Problem: "it is too large"}}}, stays: true},
		"not readable":   {sb: archiveSandbox{err: errors.New("no answer")}, stays: true},
		"second unknown": {second: &model.ArchiveManifest{Problem: "it has no Pod settings"}, stays: true},
		"second all":     {second: &model.ArchiveManifest{Data: []byte(`{"pod":{"bash_approval_policy":{"mode":"all"}}}`)}, stays: true},
	} {
		s := &Server{deps: Deps{Store: st, Sandbox: &c.sb}}
		pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: strings.ReplaceAll(what, " ", "-"), DisplayName: "x"})
		if err != nil {
			t.Fatal(err)
		}
		im := &podArchiveImport{s: s, podID: pod.ID, user: "u1"}
		if _, err := im.beforeExtract(ctx, model.ArchiveManifest{Problem: "it has no Pod settings"}); err != nil {
			t.Fatal(err)
		}
		if c.second != nil {
			if _, err := (&podArchiveImport{s: s, podID: pod.ID, user: "u1"}).beforeExtract(ctx, *c.second); err != nil {
				t.Fatal(err)
			}
		}
		warnings, err := im.afterExtract(ctx, pod)
		if err != nil {
			t.Fatal(err)
		}
		got, err := st.GetPod(ctx, pod.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gatesBoot(got.BashApprovalPolicy) != c.stays || (len(warnings) == 1) != c.stays {
			t.Errorf("%s: policy %+v, warnings %q", what, got.BashApprovalPolicy, warnings)
		}
	}
}

// unreadStore is the store while the Pod's policy cannot be read.
type unreadStore struct{ *store.SQLiteStore }

func (s unreadStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	pod, err := s.SQLiteStore.GetPod(ctx, id)
	pod.BashApprovalPolicy, pod.BashApprovalPolicyUnread = nil, true
	return pod, err
}

// TestImportOverAnUnreadPolicy: "no policy" is not known, so nothing is stored and
// the import ends before it extracts.
func TestImportOverAnUnreadPolicy(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "u1", "u1", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: "s", DisplayName: "s", BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "rules"}})
	if err != nil {
		t.Fatal(err)
	}
	im := &podArchiveImport{s: &Server{deps: Deps{Store: unreadStore{st}}}, podID: pod.ID, user: "u1"}
	if _, err := im.beforeExtract(ctx, model.ArchiveManifest{Problem: "it has no Pod settings"}); !errors.Is(err, model.ErrPodLocked) {
		t.Errorf("err = %v", err)
	}
	// Nor does the end of one say that the Pod is in mode "off".
	if w, err := im.afterExtract(ctx, pod); len(w) != 0 || err != nil {
		t.Errorf("warnings %q, %v", w, err)
	}
	if got, _ := st.GetPod(ctx, pod.ID); got.BashApprovalPolicy == nil || got.BashApprovalPolicy.Mode != "rules" {
		t.Errorf("policy %+v", got.BashApprovalPolicy)
	}
}

// limitsLockStore calls read and write when a Pod is read and saved.
type limitsLockStore struct {
	*store.SQLiteStore
	read, write func()
}

func (s *limitsLockStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	pod, err := s.SQLiteStore.GetPod(ctx, id)
	s.read()
	return pod, err
}

func (s *limitsLockStore) EditPod(ctx context.Context, id string, edit func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	s.write()
	return s.SQLiteStore.EditPod(ctx, id, edit)
}

// TestPodArchiveKeepsLimitsSavedMeanwhile: an archive's limits are filled in under the lock
// for them, and its other settings and its policy are stored without the Pod's limits.
func TestPodArchiveKeepsLimitsSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: "s", CPULimit: 1, MemoryLimitMB: 512})
	if err != nil {
		t.Fatal(err)
	}
	ls := &limitsLockStore{SQLiteStore: st, read: func() {}, write: func() {}}
	s := &Server{deps: Deps{Store: ls}}
	calls, free := 0, 0
	look := func() {
		if calls++; s.podPolicy(pod.ID).limits.TryLock() {
			free++
			s.podPolicy(pod.ID).limits.Unlock()
		}
	}
	ls.read, ls.write = look, look
	if _, err := s.mergePodArchiveSettings(ctx, pod.ID, podArchivePodMeta{CPULimit: 4}, nil); err != nil {
		t.Fatal(err)
	}
	if calls == 0 || free != 0 {
		t.Errorf("filled in without the lock %d of %d times", free, calls)
	}
	look()
	if free != 1 {
		t.Error("the lock is still held")
	}

	ls.read = func() {}
	ls.write = func() { // when the policy's writer has read the Pod
		now, err := st.GetPod(ctx, pod.ID)
		if err != nil {
			t.Fatal(err)
		}
		now.CPULimit, now.MemoryLimitMB = now.CPULimit+1, now.MemoryLimitMB+512
		if _, err := st.UpdatePod(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.setPodPolicyLocked(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: "rules"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mergePodArchiveSettings(ctx, pod.ID, podArchivePodMeta{DisabledSkills: []string{"x"}}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CPULimit != 3 || got.MemoryLimitMB != 1536 || len(got.DisabledSkills) != 1 || got.BashApprovalPolicy == nil || got.BashApprovalPolicy.Mode != "rules" {
		t.Errorf("stored %v CPUs, %d MiB, policy %+v", got.CPULimit, got.MemoryLimitMB, got.BashApprovalPolicy)
	}
}
