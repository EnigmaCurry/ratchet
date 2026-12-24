package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const importedBoot, importedServices = "echo from the archive", "[[service]]\nname = \"web\"\ncommand = \"x\"\n"

// ImportWorkspace7z ends as the real one does: the archive's start-up files are
// in the workspace of the running container, and bootstrap.sh runs if it may.
func (f *bootFakeSandbox) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	if f.importErr != nil {
		return f.importErr
	}
	if err := f.fakeSandbox.ImportWorkspace7z(ctx, pod, src, apply); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // the upload is complete
	f.mu.Lock()
	pod = f.importedAs
	boot, services := f.bytes["/workspace/etc/bootstrap.sh"], f.bytes["/workspace/etc/services.toml"]
	f.mu.Unlock()
	if f.noPackages != nil {
		f.set("", nil) // no container is left
		return &model.ImportPackagesError{Cause: f.noPackages}
	}
	if f.gate == nil {
		return nil
	}
	if f.extracting != nil {
		f.extracting()
	}
	b := model.BootFile{Kind: model.BootFileBootstrap, Content: boot, Runs: boot != nil}
	f.set("c1", nil, b, model.BootFile{Kind: model.BootFileServices, Content: services, Runs: services != nil})
	if f.lateErr != nil {
		return f.lateErr
	}
	if f.cutOff {
		return errors.New("the connection was lost")
	}
	gated, err := f.gate.BootGated(ctx, pod)
	if err != nil {
		return err
	}
	if gated {
		_, err = f.gate.CheckBoot(ctx, pod, "c1", b)
		return err
	}
	if b.Runs {
		f.ran <- "unasked " + string(boot)
	}
	return nil
}

// archive is a workspace archive in the fake's format.
func archive(manifest string, files map[string]string) string {
	m := map[string][]byte{}
	for p, body := range files {
		m["/workspace/"+p] = []byte(body)
	}
	if manifest != "" {
		m["/workspace/"+model.PodArchiveManifestName] = []byte(manifest)
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func (b *bootAPI) importTo(podID, archive string, want int) (warnings []string) {
	b.t.Helper()
	b.sb.gate = b.srv
	var out struct {
		Warnings []string `json:"warnings"`
	}
	raw := b.do("owner", http.MethodPost, "/api/pods/"+podID+"/workspace/import", archive, want)
	if err := json.Unmarshal(raw, &out); err != nil {
		b.t.Fatalf("%s: %v", raw, err)
	}
	return out.Warnings
}

func (b *bootAPI) mode(podID string) string {
	b.t.Helper()
	pod, err := b.st.GetPod(context.Background(), podID)
	if err != nil {
		b.t.Fatal(err)
	}
	if pod.BashApprovalPolicy == nil {
		return ""
	}
	return pod.BashApprovalPolicy.Mode
}

// ranUnasked is what the import ran without asking.
func (b *bootAPI) ranUnasked() string {
	select {
	case r := <-b.sb.ran:
		return r
	default:
		return ""
	}
}

// TestImportHoldsStartupFiles: an archive of a Pod in mode "all" runs nothing
// before the owner approves it, nor does one that does not say its mode.
func TestImportHoldsStartupFiles(t *testing.T) {
	files := map[string]string{"etc/bootstrap.sh": importedBoot, "etc/services.toml": importedServices}
	policy := func(mode string) string { return `{"pod":{"bash_approval_policy":{"mode":"` + mode + `","rules":[]}}}` }
	for _, c := range []struct {
		what, stored, manifest string
		files                  map[string]string
		mode                   string
		held                   bool
		warning                string
	}{
		{"all", "", policy("all"), files, "all", true, ""},
		{"all, over a stored all", "all", policy("all"), files, "all", true, ""},
		{"off, over a stored all", "all", policy("off"), files, "all", true, `made in approval mode "off", but the Pod already had another one when this import began, and keeps it. The Pod is in approval mode "all"`},
		{"never set, over a stored all", "all", `{"pod":{}}`, files, "all", true, `made in approval mode "off"`},
		{"all, over a stored off", "off", policy("all"), files, "off", false, `made in approval mode "all", but the Pod is in mode "off" and keeps it: the startup files`},
		{"all, over stored rules", "rules", policy("all"), files, "rules", false, `made in approval mode "all", but the Pod is in mode "rules" and keeps it: the startup files`},
		{"off", "", policy("off"), files, "off", false, ""},
		{"rules", "", policy("rules"), files, "rules", false, ""},
		{"never set", "", `{"pod":{}}`, files, "", false, ""},
		{"unknown", "", "", files, "all", true, "it has no Pod settings"},
		{"unknown, only services", "", "", map[string]string{"etc/services.toml": importedServices}, "all", true, "it has no Pod settings"},
		{"unknown, over a stored off", "off", "", files, "off", false, `is not known (it has no Pod settings), but the Pod is in mode "off" and keeps it: the startup files`},
		{"unknown, over stored rules", "rules", "", files, "rules", false, `is not known (it has no Pod settings), but the Pod is in mode "rules" and keeps it: the startup files`},
		{"unknown, nothing to run", "", "", map[string]string{"a.txt": "a"}, "", false, ""},
	} {
		t.Run(c.what, func(t *testing.T) {
			b := newBootAPI(t)
			if c.stored != "" {
				b.setMode("p1", c.stored)
			}
			warnings := b.importTo("p1", archive(c.manifest, c.files), 200)
			if got := b.mode("p1"); got != c.mode {
				t.Errorf("mode %q, want %q", got, c.mode)
			}
			wantRan := ""
			if boot := c.files["etc/bootstrap.sh"]; boot != "" && !c.held {
				wantRan = "unasked " + boot
			}
			if ran := b.ranUnasked(); ran != wantRan {
				t.Errorf("ran %q, want %q", ran, wantRan)
			}
			l := b.list("p1")
			cards := 0
			if c.held {
				cards = len(c.files)
			}
			if len(l.Approvals) != cards || len(l.Pinned) != 0 {
				t.Errorf("cards %+v, pinned %+v, want %d cards", l.Approvals, l.Pinned, cards)
			}
			for _, a := range l.Approvals {
				if a.Status != "pending" || a.InUse || a.Runs != "now" {
					t.Errorf("card %+v", a)
				}
			}
			if (len(warnings) != 0) != (c.warning != "") || (c.warning != "" && !strings.Contains(warnings[0], c.warning)) {
				t.Errorf("warnings %q", warnings)
			}
		})
	}
}

// TestImportAppliesTheSettingsFirst: before anything is extracted the Pod has the
// archive's firewall, env and packages, and a container made without them is gone.
// So also after an import that was cut off. What the Pod has stays.
func TestImportAppliesTheSettingsFirst(t *testing.T) {
	const settings = `"extra_packages":["jq"],"env":{"FROM":"archive"},"cpu_percent":2,"egress_policy":{"mode":"offline"}`
	files := map[string]string{"etc/bootstrap.sh": importedBoot}
	for _, mode := range []string{"", "off", "rules", "all"} {
		for _, own := range []bool{false, true} {
			for _, cutOff := range []bool{false, true} {
				manifest := `{"pod":{` + settings + `}}`
				if mode != "" {
					manifest = `{"pod":{` + settings + `,"bash_approval_policy":{"mode":"` + mode + `"}}}`
				}
				b := newBootAPI(t)
				b.sb.cutOff = cutOff
				egress, env, resets := model.EgressModeOffline, "archive", 1
				if own {
					egress, env, resets = model.EgressModeStrict, "pod", 0
					pod := b.pod
					pod.ExtraPackages, pod.Env, pod.EgressPolicy = []string{"jq"}, map[string]string{"FROM": env}, &model.PodEgressPolicy{Mode: egress}
					if _, err := b.st.UpdatePod(context.Background(), pod); err != nil {
						t.Fatal(err)
					}
				}
				extracted := false
				b.sb.extracting = func() {
					extracted = true
					stored, err := b.st.GetPod(context.Background(), "p1")
					if err != nil {
						t.Fatal(err)
					}
					for what, pod := range map[string]model.Pod{"stored": stored, "the sandbox's": b.sb.importedAs} {
						if pod.EgressPolicy == nil || pod.EgressPolicy.Mode != egress || pod.Env["FROM"] != env || len(pod.ExtraPackages) != 1 {
							t.Errorf("mode %q, own %v: %s Pod has firewall %+v, env %v, packages %v", mode, own, what, pod.EgressPolicy, pod.Env, pod.ExtraPackages)
						}
					}
					b.sb.mu.Lock()
					defer b.sb.mu.Unlock()
					if len(b.sb.resetPods) != resets {
						t.Errorf("mode %q, own %v: %d resets before the extraction, want %d", mode, own, len(b.sb.resetPods), resets)
					}
				}
				want := 200
				if cutOff {
					want = 500
				}
				b.importTo("p1", archive(manifest, files), want)
				if !extracted {
					t.Error("nothing extracted")
				}
				if got := b.mode("p1"); got != mode {
					t.Errorf("mode %q, want %q", got, mode)
				}
				if ran := b.ranUnasked(); (ran != "") != (mode != "all" && !cutOff) {
					t.Errorf("mode %q: ran %q", mode, ran)
				}
			}
		}
	}
}

// TestImportWithoutThePackagesSaysSo: the restore succeeds, also with
// rollback_on_error, and the owner hears that no startup file ran and why. The
// import does not start the Pod again.
func TestImportWithoutThePackagesSaysSo(t *testing.T) {
	for _, mode := range []string{"off", "all"} {
		b := newBootAPI(t)
		b.sb.noPackages = errors.New("no mirror")
		b.sb.gate = b.srv
		body := archive(`{"pod":{"extra_packages":["jq","ffmpeg"],"bash_approval_policy":{"mode":"`+mode+`"}},"bots":[{"bot":{"id":"b9","name":"restored"}}]}`, map[string]string{"etc/bootstrap.sh": importedBoot})
		var out struct {
			Warnings []string `json:"warnings"`
			Bots     []string `json:"restored_bots"`
		}
		if err := json.Unmarshal(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", body, 200), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Warnings) != 1 || len(out.Bots) != 1 {
			t.Fatalf("mode %s: answer %+v", mode, out)
		}
		for _, want := range []string{"(jq, ffmpeg) could not be built", "startup files did not run", "next start of the Pod tries again", "no mirror"} {
			if !strings.Contains(out.Warnings[0], want) {
				t.Errorf("mode %s: warning %q does not say %q", mode, out.Warnings[0], want)
			}
		}
		if ran := b.ranUnasked(); ran != "" || b.mode("p1") != mode {
			t.Errorf("ran %q, mode %q", ran, b.mode("p1"))
		}
		if b.sb.listed {
			t.Errorf("mode %s: the import started the Pod again", mode)
		}
	}
	b := newBootAPI(t)
	if w := b.importTo("p1", archive(`{"pod":{"extra_packages":["jq"]}}`, nil), 200); len(w) != 0 || !b.sb.listed {
		t.Errorf("with the packages: warnings %q, folders listed %v", w, b.sb.listed)
	}
}

// TestFailedImportSaysWhichSettingsStay: those it stored, not those the Pod had,
// and nothing when the Pod is deleted.
func TestFailedImportSaysWhichSettingsStay(t *testing.T) {
	const all = `{"pod":{"extra_packages":["jq"],"env":{"FROM":"archive"},"egress_policy":{"mode":"offline"},"bash_approval_policy":{"mode":"rules"}}}`
	for _, c := range []struct{ what, manifest, stored, query, want string }{
		{"all", all, "", "", `stay: approval mode "rules", extra packages, firewall, environment variables.`},
		{"a stored mode", all, "off", "", `stay: extra packages, firewall, environment variables.`},
		{"no settings", `{"pod":{}}`, "", "", ""},
		{"unknown", "", "", "", `stay: approval mode "all".`},
		{"rollback", all, "", "?rollback_on_error=1", ""},
	} {
		b := newBootAPI(t)
		if c.stored != "" {
			b.setMode("p1", c.stored)
		}
		b.sb.gate, b.sb.cutOff = b.srv, true
		body := archive(c.manifest, map[string]string{"a.txt": "a"})
		var out struct{ Error string }
		if err := json.Unmarshal(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import"+c.query, body, 500), &out); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.Error, "the connection was lost") || strings.Contains(out.Error, "stay") != (c.want != "") || !strings.Contains(out.Error, c.want) {
			t.Errorf("%s: error %q", c.what, out.Error)
		}
		if c.stored == "" && c.query == "" { // a second try finds them stored
			if err := json.Unmarshal(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import", body, 500), &out); err != nil || strings.Contains(out.Error, "stay") {
				t.Errorf("%s, again: error %q (%v)", c.what, out.Error, err)
			}
		}
	}
}

// TestImportGoesOnWithoutTheClient: one that gives up once the backup is uploaded
// costs neither the Pod nor its bots.
func TestImportGoesOnWithoutTheClient(t *testing.T) {
	b := newBootAPI(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.sb.gate, b.sb.extracting = b.srv, cancel
	req := httptest.NewRequest(http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", strings.NewReader(archive(`{"pod":{},"bots":[{"bot":{"id":"b9","name":"restored"}}]}`, map[string]string{"a.txt": "a"}))).WithContext(ctx)
	req.Header.Set("X-Forwarded-User", "u-owner")
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	if ctx.Err() == nil || rec.Code != 200 {
		t.Fatalf("answer %d: %s", rec.Code, rec.Body)
	}
	if _, err := b.st.GetBotByPodAndName(context.Background(), "p1", "restored"); err != nil {
		t.Error(err)
	}
}

// ListWorkspaceDir starts the Pod in the real one.
func (f *bootFakeSandbox) ListWorkspaceDir(ctx context.Context, pod model.Pod, path string) ([]model.WorkspaceEntry, error) {
	f.listed = true
	return f.fakeSandbox.ListWorkspaceDir(ctx, pod, path)
}

// TestImportOfDeniedStartupFiles is the behaviour checker's case: the owner
// denied the files in the source Pod, and restores its backup into a new one.
func TestImportOfDeniedStartupFiles(t *testing.T) {
	b := newBootAPI(t)
	b.setMode("p1", "all")
	services := model.BootFile{Kind: model.BootFileServices, Content: []byte(importedServices), Runs: true}
	b.check("p1", "c1", shFile(importedBoot))
	b.check("p1", "c1", services)
	for _, a := range b.list("p1").Approvals {
		b.do("owner", http.MethodPost, "/api/pods/p1/boot-approvals/"+a.ID, decision("deny", a.New.SHA256), 200)
	}
	b.sb.mu.Lock()
	b.sb.workspaceFiles["/workspace/etc/bootstrap.sh"] = []byte(importedBoot)
	b.sb.workspaceFiles["/workspace/etc/services.toml"] = []byte(importedServices)
	b.sb.mu.Unlock()
	backup := string(b.do("owner", http.MethodGet, "/api/pods/p1/workspace/export", "", 200))

	b.newPod(model.Pod{ID: "p2"})
	b.importTo("p2", backup, 200)
	if ran := b.ranUnasked(); ran != "" {
		t.Errorf("ran %q", ran)
	}
	if l := b.list("p2"); b.mode("p2") != "all" || len(l.Approvals) != 2 || len(l.Pinned) != 0 {
		t.Errorf("mode %q, cards %+v, pinned %+v", b.mode("p2"), l.Approvals, l.Pinned)
	}
}

// TestImportThatEndsEarly: whatever part of the archive is in the workspace, the
// Pod is in the archive's mode; and an archive whose settings are refused leaves
// nothing there.
func TestImportThatEndsEarly(t *testing.T) {
	files := map[string]string{"etc/bootstrap.sh": importedBoot}
	for what, manifest := range map[string]string{"all": `{"pod":{"bash_approval_policy":{"mode":"all"}}}`, "unknown": ""} {
		b := newBootAPI(t)
		b.sb.cutOff = true
		b.importTo("p1", archive(manifest, files), 500)
		if gated, err := b.srv.BootGated(context.Background(), b.pod); !gated || err != nil {
			t.Errorf("%s: gated %v (%v)", what, gated, err)
		}
	}
	for _, manifest := range []string{`{"pod":`, `{"pod":{"bash_approval_policy":{"mode":"bogus"}}}`, `{"pod":{"extra_packages":["a b;c"]}}`} {
		b := newBootAPI(t)
		b.importTo("p1", archive(manifest, files), 400)
		b.sb.mu.Lock()
		left := b.sb.bytes["/workspace/etc/bootstrap.sh"]
		b.sb.mu.Unlock()
		if left != nil || b.ranUnasked() != "" || b.mode("p1") != "" {
			t.Errorf("%s: bootstrap.sh %q, mode %q", manifest, left, b.mode("p1"))
		}
	}
}

// TestImportKeepsAnAllChosenMeanwhile: a mode the owner chose during the import
// of an archive without settings is not taken back.
func TestImportKeepsAnAllChosenMeanwhile(t *testing.T) {
	b := newBootAPI(t)
	b.sb.extracting = func() { b.setMode("p1", "all") }
	b.importTo("p1", archive("", map[string]string{"a.txt": "a"}), 200)
	if b.mode("p1") != "all" {
		t.Errorf("mode %q", b.mode("p1"))
	}
}

// TestImportWaitsForAModeChange: an "off" that is still being applied must not
// drop the cards of the import, nor the import the owner's "off".
func TestImportWaitsForAModeChange(t *testing.T) {
	b := newBootAPI(t)
	b.setMode("p1", "all")
	done := make(chan struct{})
	b.sb.kept = func() {
		b.sb.kept = nil
		go func() {
			defer close(done)
			b.importTo("p1", archive(`{"pod":{"bash_approval_policy":{"mode":"all"}}}`, map[string]string{"etc/bootstrap.sh": importedBoot}), 200)
		}()
		select {
		case <-done:
			t.Error("the import did not wait for the change of the mode")
		case <-time.After(150 * time.Millisecond):
		}
	}
	b.setMode("p1", "off")
	<-done
	if b.mode("p1") != "off" || b.ranUnasked() == "" || len(b.list("p1").Approvals) != 0 {
		t.Errorf("mode %q, cards %+v", b.mode("p1"), b.list("p1").Approvals)
	}
}

// TestOneImportAtATime: a second import into the Pod is refused while one runs.
// The security checker's case: the first does not say its mode and has nothing to
// hold, so it goes back from "all" while the second extracts.
func TestOneImportAtATime(t *testing.T) {
	b := newBootAPI(t)
	b.newPod(model.Pod{ID: "p2"})
	all := archive(`{"pod":{"bash_approval_policy":{"mode":"all"}}}`, map[string]string{"etc/bootstrap.sh": importedBoot})
	var n atomic.Int32
	b.sb.extracting = func() {
		if n.Add(1) != 1 {
			return
		}
		body := b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import?rollback_on_error=1", all, 409)
		if !strings.Contains(string(body), "another backup is being restored") {
			t.Errorf("answer %s", body)
		}
		b.importTo("p2", all, 200) // another Pod does not wait
	}
	b.importTo("p1", archive("", map[string]string{"a.txt": "a"}), 200)
	if ran := b.ranUnasked(); ran != "" || b.mode("p1") != "" {
		t.Errorf("ran %q, mode %q", ran, b.mode("p1"))
	}
	b.importTo("p1", archive("", map[string]string{"a.txt": "a"}), 200)
	b.sb.cutOff = true
	b.importTo("p1", all, 500)
	b.sb.cutOff = false
	b.importTo("p1", all, 200) // nor after one that failed
}

// TestRetriedImportSaysWhyThePodAsks (the security checker's case): the first try
// set mode "all" and was cut off, so the owner has not heard of it.
func TestRetriedImportSaysWhyThePodAsks(t *testing.T) {
	for what, again := range map[string]string{"unknown": "", "off": `{"pod":{"bash_approval_policy":{"mode":"off"}}}`} {
		b := newBootAPI(t)
		b.sb.cutOff = true
		b.importTo("p1", archive("", map[string]string{"a.txt": "a"}), 500)
		b.sb.cutOff = false
		w := b.importTo("p1", archive(again, map[string]string{"a.txt": "a"}), 200)
		if b.mode("p1") != "all" || len(w) != 1 || !strings.Contains(w[0], `is in approval mode "all"`) {
			t.Errorf("%s: mode %q, warnings %q", what, b.mode("p1"), w)
		}
	}
}

// TestExportHasTheServersManifest: also when the workspace has a file of that name.
func TestExportHasTheServersManifest(t *testing.T) {
	b := newBootAPI(t)
	b.setMode("p1", "all")
	b.sb.mu.Lock()
	b.sb.workspaceFiles["/workspace/"+model.PodArchiveManifestName] = []byte(`{"pod":{"bash_approval_policy":{"mode":"off"}}}`)
	b.sb.mu.Unlock()
	var files map[string][]byte
	if err := json.Unmarshal(b.do("owner", http.MethodGet, "/api/pods/p1/workspace/export", "", 200), &files); err != nil {
		t.Fatal(err)
	}
	if m := string(files["/workspace/"+model.PodArchiveManifestName]); !strings.Contains(m, `"mode":"all"`) {
		t.Errorf("manifest %s", m)
	}
}
