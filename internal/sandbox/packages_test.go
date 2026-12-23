package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodCustomImageName(t *testing.T) {
	// Docker/OCI repository name grammar (distribution/reference).
	ociRepoRe := regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*$`)

	checkValidOCI := func(t *testing.T, label string, pod model.Pod) string {
		t.Helper()
		tag := PodCustomImageName(pod)
		if len(tag) > 128 {
			t.Fatalf("%s: tag length %d exceeds 128 chars: %q", label, len(tag), tag)
		}
		if !strings.HasPrefix(tag, "ratchet-pod-img-") || !strings.HasSuffix(tag, ":latest") {
			t.Fatalf("%s: unexpected tag prefix/suffix: %q", label, tag)
		}
		repo := strings.TrimSuffix(tag, ":latest")
		if !ociRepoRe.MatchString(repo) {
			t.Fatalf("%s: repo %q does not match Docker OCI repository grammar", label, repo)
		}
		return tag
	}

	trickyPods := []struct {
		name string
		pod  model.Pod
	}{
		{"simple single-tenant", model.Pod{Slug: "infra"}},
		{"trailing underscore", model.Pod{ID: "pod-1", OwnerUserID: "u-1", Slug: "app_"}},
		{"leading underscore", model.Pod{ID: "pod-2", OwnerUserID: "u-1", Slug: "_app"}},
		{"underscore hyphen", model.Pod{ID: "pod-3", OwnerUserID: "u-1", Slug: "my_-app"}},
		{"hyphen underscore", model.Pod{ID: "pod-4", OwnerUserID: "u-1", Slug: "my-_app"}},
		{"triple underscore", model.Pod{ID: "pod-5", OwnerUserID: "u-1", Slug: "a___b"}},
		{"unowned trailing hyphen", model.Pod{Slug: "app-"}},
		{"over 230 char slug", model.Pod{ID: "pod-long", OwnerUserID: "u-1", Slug: strings.Repeat("abcde_", 50)}},
		{"empty slug with ID", model.Pod{ID: "p1"}},
		{"completely empty pod", model.Pod{}},
	}
	for _, tc := range trickyPods {
		checkValidOCI(t, tc.name, tc.pod)
	}

	// Distinct Pods and distinct separator slugs must never collide.
	tenantA := checkValidOCI(t, "tenantA", model.Pod{ID: "pod-alice-1", OwnerUserID: "u-alice", Slug: "webapp"})
	tenantB := checkValidOCI(t, "tenantB", model.Pod{ID: "pod-bob-1", OwnerUserID: "u-bob", Slug: "webapp"})
	if tenantA == tenantB {
		t.Fatalf("expected distinct derived image names across tenants, both got %q", tenantA)
	}
	slugUnderscore := checkValidOCI(t, "my_app", model.Pod{Slug: "my_app"})
	slugHyphen := checkValidOCI(t, "my-app", model.Pod{Slug: "my-app"})
	if slugUnderscore == slugHyphen {
		t.Fatalf("expected distinct derived image names for my_app vs my-app, both got %q", slugUnderscore)
	}
}

func TestValidateBaseSandboxImage(t *testing.T) {
	valid := []string{
		"ratchet-sandbox:latest",
		"ubuntu:24.04",
		"  ubuntu:24.04  ",
		"ghcr.io/enigmacurry/ratchet-sandbox:v1.2.3",
		"localhost:5000/my_org/ratchet-sandbox:latest",
		"ubuntu@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, in := range valid {
		got, err := validateBaseSandboxImage(in)
		if err != nil {
			t.Fatalf("validateBaseSandboxImage(%q) unexpected error: %v", in, err)
		}
		if got != strings.TrimSpace(in) {
			t.Fatalf("validateBaseSandboxImage(%q) = %q", in, got)
		}
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"double quotes", `"ubuntu:24.04"`},
		{"single quotes", `'ubuntu:24.04'`},
		{"backticks", "`ubuntu:24.04`"},
		{"trailing backslash continuation", `ubuntu:24.04\`},
		{"internal backslash", `ubuntu\:24.04`},
		{"dollar variable", "$VAR"},
		{"dollar brace", "ubuntu:${TAG}"},
		{"zero-width space non-ASCII", "ubuntu:24.04\u200b"},
		{"non-ASCII unicode", "ubüntu:24.04"},
		{"newline directive injection", "ubuntu:24.04\nRUN touch /pwned"},
		{"trailing newline", "ubuntu:24.04\n"},
		{"dockerfile stage space", "ubuntu:24.04 AS stage2"},
		{"flag prefix", "--platform=linux/amd64"},
		{"comment prefix", "#ubuntu:24.04"},
		{"dot-dot traversal", "ghcr.io/../evil:latest"},
		{"double slash", "ghcr.io//evil:latest"},
		{"trailing colon", "ubuntu:"},
		{"trailing slash", "ghcr.io/ubuntu/"},
		{"trailing at", "ubuntu@"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := validateBaseSandboxImage(tc.raw); err == nil {
				t.Fatalf("expected validateBaseSandboxImage(%q) to fail, got %q", tc.raw, got)
			}
		})
	}
}

func TestDockerClientBuildImageAndRemoveImage(t *testing.T) {
	t.Run("happy-path-streaming-and-query", func(t *testing.T) {
		var gotMethod, gotRawQuery, gotContentType, gotDockerfile string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/build" {
				http.NotFound(w, r)
				return
			}
			gotMethod = r.Method
			gotRawQuery = r.URL.RawQuery
			gotContentType = r.Header.Get("Content-Type")
			tr := tar.NewReader(r.Body)
			hdr, err := tr.Next()
			if err != nil {
				t.Errorf("tar.Next: %v", err)
				return
			}
			if hdr.Name == "Dockerfile" {
				b, _ := io.ReadAll(tr)
				gotDockerfile = string(b)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{\"stream\":\"Step 1/5 : FROM ratchet-sandbox:latest\\n\"}\n")
			_, _ = io.WriteString(w, "{\"stream\":\"   \\n\"}\n")
			_, _ = io.WriteString(w, "{\"status\":\"Pulling fs layer\",\"id\":\"a1b2c3\"}\n")
			_, _ = io.WriteString(w, "{\"stream\":\"Setting up emacs-nox...\\r\\nSetting up ffmpeg...\\n\"}\n")
		}))
		defer srv.Close()

		dc, err := NewDockerClient(srv.URL)
		if err != nil {
			t.Fatalf("NewDockerClient: %v", err)
		}
		tarBytes, err := buildPodImageContextTar("ratchet-sandbox:latest", "sha256:0123456789abcdef", "", []string{"emacs-nox", "ffmpeg"})
		if err != nil {
			t.Fatalf("buildPodImageContextTar: %v", err)
		}
		var logs []string
		err = dc.BuildImage(context.Background(), "ratchet-pod-img-dev:latest", bytes.NewReader(tarBytes), func(line string) {
			logs = append(logs, line)
		})
		if err != nil {
			t.Fatalf("BuildImage: %v", err)
		}
		if gotMethod != http.MethodPost {
			t.Fatalf("method = %q, want POST", gotMethod)
		}
		if gotRawQuery != "t=ratchet-pod-img-dev%3Alatest&rm=true&forcerm=true" {
			t.Fatalf("RawQuery = %q", gotRawQuery)
		}
		if gotContentType != "application/x-tar" {
			t.Fatalf("Content-Type = %q, want application/x-tar", gotContentType)
		}
		if !strings.Contains(gotDockerfile, "FROM ratchet-sandbox:latest\n") ||
			!strings.Contains(gotDockerfile, "USER 0\n") ||
			!strings.Contains(gotDockerfile, "apt-get install -y --no-install-recommends emacs-nox ffmpeg") ||
			!strings.Contains(gotDockerfile, "USER 1000:1000\n") {
			t.Fatalf("unexpected Dockerfile:\n%s", gotDockerfile)
		}
		wantLogs := []string{
			"Step 1/5 : FROM ratchet-sandbox:latest",
			"a1b2c3: Pulling fs layer",
			"Setting up emacs-nox...",
			"Setting up ffmpeg...",
		}
		if !reflect.DeepEqual(logs, wantLogs) {
			t.Fatalf("logs = %#v, want %#v", logs, wantLogs)
		}
	})

	t.Run("http-403-docker-socket-proxy-guidance", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "403 Forbidden")
		}))
		defer srv.Close()

		dc, err := NewDockerClient(srv.URL)
		if err != nil {
			t.Fatalf("NewDockerClient: %v", err)
		}
		err = dc.BuildImage(context.Background(), "ratchet-pod-img-x:latest", bytes.NewReader(nil), nil)
		if err == nil {
			t.Fatal("expected error on HTTP 403")
		}
		msg := err.Error()
		for _, must := range []string{"docker-socket-proxy", "403", "/build", "BUILD=1"} {
			if !strings.Contains(msg, must) {
				t.Fatalf("expected 403 error %q to contain %q", msg, must)
			}
		}
		var derr *DockerError
		if !errors.As(err, &derr) || derr.Status != http.StatusForbidden {
			t.Fatalf("expected *DockerError with Status=403, got %T (%v)", err, err)
		}
	})

	t.Run("ndjson-error-and-errorDetail", func(t *testing.T) {
		for _, frame := range []string{
			`{"error":"E: Unable to locate package bogus-pkg"}`,
			`{"errorDetail":{"code":100,"message":"The command returned a non-zero code: 100"}}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "{\"stream\":\"Step 1/5 : FROM ubuntu:24.04\\n\"}\n")
				_, _ = io.WriteString(w, frame+"\n")
			}))
			dc, _ := NewDockerClient(srv.URL)
			var logs []string
			err := dc.BuildImage(context.Background(), "ratchet-pod-img-err:latest", bytes.NewReader(nil), func(line string) {
				logs = append(logs, line)
			})
			srv.Close()
			if err == nil {
				t.Fatalf("expected error for frame %s", frame)
			}
			if len(logs) != 1 || !strings.Contains(logs[0], "Step 1/5") {
				t.Fatalf("expected initial log line before error, got %#v", logs)
			}
		}
	})

	t.Run("remove-image-escaping-and-404", func(t *testing.T) {
		var gotEscapedPaths []string
		var gotForce []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				http.NotFound(w, r)
				return
			}
			gotEscapedPaths = append(gotEscapedPaths, r.URL.EscapedPath())
			gotForce = append(gotForce, r.URL.Query().Get("force"))
			if strings.Contains(r.URL.EscapedPath(), "missing") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `[]`)
		}))
		defer srv.Close()

		dc, _ := NewDockerClient(srv.URL)
		if err := dc.RemoveImage(context.Background(), "ratchet-pod-img-a:latest", true); err != nil {
			t.Fatalf("RemoveImage existing: %v", err)
		}
		if err := dc.RemoveImage(context.Background(), "ghcr.io/org/missing:latest", false); err != nil {
			t.Fatalf("RemoveImage 404 should return nil, got: %v", err)
		}
		if len(gotEscapedPaths) != 2 {
			t.Fatalf("gotEscapedPaths = %#v", gotEscapedPaths)
		}
		if gotEscapedPaths[0] != "/images/ratchet-pod-img-a:latest" || gotForce[0] != "true" {
			t.Fatalf("call 0 = (%q, force=%q)", gotEscapedPaths[0], gotForce[0])
		}
		if gotEscapedPaths[1] != "/images/ghcr.io%2Forg%2Fmissing:latest" || gotForce[1] != "" {
			t.Fatalf("call 1 = (%q, force=%q)", gotEscapedPaths[1], gotForce[1])
		}
	})
}

func TestSandboxManagerBuildPodImageAndEnsureAutoRebuild(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:latest", nil)
	ctx := context.Background()

	pod := model.Pod{
		ID:            "pod-build-1",
		OwnerUserID:   "u-alice",
		Slug:          "studio",
		SandboxImage:  "",
		ExtraPackages: []string{"emacs-nox", "ffmpeg"},
	}
	wantTag := PodCustomImageName(pod)

	// 1. Explicit BuildPodImage verifies generated Dockerfile & logs.
	var buildLogs []string
	tag, err := mgr.BuildPodImage(ctx, pod, []string{"  emacs-nox ", "ffmpeg", "emacs-nox"}, func(line string) {
		buildLogs = append(buildLogs, line)
	})
	if err != nil {
		t.Fatalf("BuildPodImage: %v", err)
	}
	if tag != wantTag {
		t.Fatalf("tag = %q, want %q", tag, wantTag)
	}
	if len(buildLogs) == 0 {
		t.Fatal("expected streamed build logs")
	}

	fd.mu.Lock()
	gotDF := fd.lastDockerfile
	builtExists := fd.images[wantTag]
	fd.mu.Unlock()
	if !builtExists {
		t.Fatalf("expected %q in fakeDocker images", wantTag)
	}
	fd.mu.Lock()
	baseID := fd.fakeImageIDLocked("ratchet-sandbox:latest")
	fd.mu.Unlock()
	wantDF := "FROM ratchet-sandbox:latest\n" +
		"LABEL ratchet.base-image=\"ratchet-sandbox:latest\" ratchet.base-image-id=\"" + baseID + "\"\n" +
		"USER 0\n" +
		"ENV DEBIAN_FRONTEND=noninteractive\n" +
		"RUN apt-get update && apt-get install -y --no-install-recommends emacs-nox ffmpeg && rm -rf /var/lib/apt/lists/*\n" +
		"USER 1000:1000\n"
	if gotDF != wantDF {
		t.Fatalf("Dockerfile mismatch:\ngot:\n%s\nwant:\n%s", gotDF, wantDF)
	}

	// 2. Reject invalid base image (newline/whitespace injection in FROM) and invalid packages.
	badBasePod := pod
	badBasePod.SandboxImage = "ratchet-sandbox:latest\nRUN touch /pwned"
	if _, err := mgr.BuildPodImage(ctx, badBasePod, []string{"jq"}, nil); err == nil {
		t.Fatal("expected BuildPodImage to reject newline in base SandboxImage")
	}
	if _, err := mgr.BuildPodImage(ctx, pod, []string{"jq; id"}, nil); err == nil {
		t.Fatal("expected BuildPodImage to reject shell metacharacters in package name")
	}

	// 3. Empty package list removes custom image and returns "", nil.
	tag, err = mgr.BuildPodImage(ctx, pod, nil, nil)
	if err != nil || tag != "" {
		t.Fatalf("BuildPodImage(empty) = (%q, %v), want (\"\", nil)", tag, err)
	}
	fd.mu.Lock()
	stillThere := fd.images[wantTag]
	fd.mu.Unlock()
	if stillThere {
		t.Fatalf("expected custom image %q to be removed when clearing packages", wantTag)
	}

	// 4. ensureLocked auto-rebuilds missing PodCustomImageName on 404 (and pulls missing baseImage,
	//    NEVER calling PullImage on ratchet-pod-img-*).
	autoPod := model.Pod{
		ID:                "pod-auto-2",
		OwnerUserID:       "u-alice",
		Slug:              "autopod",
		SandboxImage:      "custom-base:24.04", // not yet in fd.images!
		SandboxImageSetBy: "u-admin",
		ExtraPackages:     []string{"ripgrep", "sqlite3"},
	}
	autoTag := PodCustomImageName(autoPod)
	if err := mgr.EnsurePodResources(ctx, autoPod); err != nil {
		t.Fatalf("EnsurePodResources auto-rebuild: %v", err)
	}

	fd.mu.Lock()
	pulled := append([]string(nil), fd.pulledImages...)
	cname := PodContainerName(autoPod)
	cont := fd.containers[cname]
	fd.mu.Unlock()

	for _, p := range pulled {
		if p == autoTag || strings.HasPrefix(p, "ratchet-pod-img-") {
			t.Fatalf("ensureLocked must NEVER call PullImage on derived custom image %q (pulled=%v)", p, pulled)
		}
	}
	if len(pulled) != 1 || pulled[0] != "custom-base:24.04" {
		t.Fatalf("expected base image custom-base:24.04 to be auto-pulled, got pulled=%v", pulled)
	}
	if cont == nil || cont.image != autoTag {
		t.Fatalf("expected container created with %q, got %+v", autoTag, cont)
	}

	// 5. RemovePodResources removes the derived custom image best-effort.
	if err := mgr.RemovePodResources(ctx, autoPod, true); err != nil {
		t.Fatalf("RemovePodResources: %v", err)
	}
	fd.mu.Lock()
	autoStillExists := fd.images[autoTag]
	fd.mu.Unlock()
	if autoStillExists {
		t.Fatalf("expected RemovePodResources to remove derived image %q", autoTag)
	}

	// 6. Running base-image container is NOT reused when ExtraPackages are added
	//    (e.g. post-archive-restore): ensureLocked replaces it with the derived image.
	upgradePod := model.Pod{
		ID:           "pod-upgrade-3",
		OwnerUserID:  "u-alice",
		Slug:         "restored",
		SandboxImage: "ratchet-sandbox:latest",
	}
	if err := mgr.EnsurePodResources(ctx, upgradePod); err != nil {
		t.Fatalf("EnsurePodResources base boot: %v", err)
	}
	stBefore, err := mgr.PodStatus(ctx, upgradePod)
	if err != nil || stBefore.Image != "ratchet-sandbox:latest" {
		t.Fatalf("PodStatus before ExtraPackages = %+v, %v", stBefore, err)
	}

	// Simulate archive restore adding ExtraPackages while base container was still running.
	upgradePod.ExtraPackages = []string{"emacs-nox", "ffmpeg"}
	stMismatch, err := mgr.PodStatus(ctx, upgradePod)
	if err != nil || stMismatch.Image != "ratchet-sandbox:latest" {
		t.Fatalf("PodStatus must report actual running insp.Config.Image before recreate, got %+v, %v", stMismatch, err)
	}

	upgradeTag := PodCustomImageName(upgradePod)
	if err := mgr.EnsurePodResources(ctx, upgradePod); err != nil {
		t.Fatalf("EnsurePodResources after ExtraPackages added: %v", err)
	}
	fd.mu.Lock()
	upgradedCont := fd.containers[PodContainerName(upgradePod)]
	fd.mu.Unlock()
	if upgradedCont == nil || upgradedCont.image != upgradeTag {
		t.Fatalf("expected running base container to be replaced with %q, got %+v", upgradeTag, upgradedCont)
	}
	stAfter, err := mgr.PodStatus(ctx, upgradePod)
	if err != nil || stAfter.Image != upgradeTag {
		t.Fatalf("PodStatus after recreate = %+v, %v; want Image=%q", stAfter, err, upgradeTag)
	}
}

func TestSandboxManagerBuildPodImageConcurrentSerialization(t *testing.T) {
	var inFlight int
	var maxInFlight int
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/build" && r.Method == http.MethodPost:
			mu.Lock()
			inFlight++
			if inFlight > maxInFlight {
				maxInFlight = inFlight
			}
			mu.Unlock()

			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(35 * time.Millisecond)

			mu.Lock()
			inFlight--
			mu.Unlock()

			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{\"stream\":\"Successfully built\\n\"}\n")
		case strings.HasPrefix(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such container"}`)
		case r.URL.Path == "/images/ratchet-sandbox:latest/json" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"Id":"sha256:0123456789abcdef"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr, err := NewManager(config.Config{DockerHost: srv.URL, SandboxImage: "ratchet-sandbox:latest"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	pod := model.Pod{ID: "pod-race-1", OwnerUserID: "u-1", Slug: "racepod"}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		pkg := fmt.Sprintf("pkg-%d", i)
		go func(p string) {
			defer wg.Done()
			_, berr := mgr.BuildPodImage(context.Background(), pod, []string{p}, nil)
			if berr != nil {
				errs <- berr
			}
		}(pkg)
	}
	// PodStatus (which acquires ps.mu) runs concurrently without deadlocking.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, serr := mgr.PodStatus(context.Background(), pod); serr != nil {
			errs <- serr
		}
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent error: %v", e)
	}
	mu.Lock()
	gotMax := maxInFlight
	mu.Unlock()
	if gotMax != 1 {
		t.Fatalf("expected per-Pod builds to serialize (maxInFlight=1), got %d", gotMax)
	}
}

func TestRemovePodResourcesSerializesWithInFlightBuild(t *testing.T) {
	buildEntered := make(chan struct{})
	releaseBuild := make(chan struct{})

	var mu sync.Mutex
	images := map[string]bool{"ratchet-sandbox:latest": true}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/build" && r.Method == http.MethodPost:
			tag := r.URL.Query().Get("t")
			_, _ = io.Copy(io.Discard, r.Body)
			close(buildEntered)
			<-releaseBuild
			mu.Lock()
			images[tag] = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{\"stream\":\"Successfully built\\n\"}\n")
		case r.URL.Path == "/images/ratchet-sandbox:latest/json" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"Id":"sha256:0123456789abcdef"}`)
		case strings.HasPrefix(r.URL.Path, "/images/") && r.Method == http.MethodDelete:
			img := strings.TrimPrefix(r.URL.Path, "/images/")
			mu.Lock()
			existed := images[img]
			delete(images, img)
			mu.Unlock()
			if !existed {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `[]`)
		case strings.HasPrefix(r.URL.Path, "/containers/") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/networks/") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/volumes/") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr, err := NewManager(config.Config{DockerHost: srv.URL, SandboxImage: "ratchet-sandbox:latest"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	pod := model.Pod{ID: "pod-del-race", OwnerUserID: "u-1", Slug: "delrace"}
	wantTag := PodCustomImageName(pod)

	buildDone := make(chan error, 1)
	go func() {
		_, berr := mgr.BuildPodImage(context.Background(), pod, []string{"jq"}, nil)
		buildDone <- berr
	}()

	<-buildEntered
	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.RemovePodResources(context.Background(), pod, true)
	}()

	// Give RemovePodResources a moment to contend on ps.buildMu, then let build finish.
	time.Sleep(20 * time.Millisecond)
	close(releaseBuild)

	if err := <-buildDone; err != nil {
		t.Fatalf("BuildPodImage: %v", err)
	}
	if err := <-removeDone; err != nil {
		t.Fatalf("RemovePodResources: %v", err)
	}

	mu.Lock()
	orphaned := images[wantTag]
	mu.Unlock()
	if orphaned {
		t.Fatalf("expected RemovePodResources to wait for in-flight build and delete %q (no orphan)", wantTag)
	}
}
