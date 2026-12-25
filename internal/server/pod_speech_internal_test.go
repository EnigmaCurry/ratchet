package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

type speechTestTTS struct{ fail error }

func (speechTestTTS) Enabled() bool                 { return true }
func (speechTestTTS) DefaultVoice() string          { return "Harper" }
func (speechTestTTS) SampleRateForVoice(string) int { return 24000 }
func (t speechTestTTS) ListVoices(context.Context) ([]string, error) {
	return []string{"Harper", "Milo"}, t.fail
}
func (t speechTestTTS) StreamSpeech(_ context.Context, req model.SpeechRequest, dst io.Writer) error {
	if t.fail != nil {
		return t.fail
	}
	_, err := dst.Write([]byte("PCM:" + req.Voice + ":" + req.Tone + ":" + req.Text))
	return err
}

func TestPodSpeechRespond(t *testing.T) {
	s := &Server{deps: Deps{TTS: speechTestTTS{}}}
	ctx := context.Background()

	status, ctype, headers, out := s.podSpeechRespond(ctx, "POST", "/v1/audio/speech", []byte(`{"input":" Hello there. ","voice":"Milo","tone":"happy","response_format":"pcm"}`))
	if status != 200 || ctype != "audio/pcm" || headers["X-Sample-Rate"] != "24000" || string(out) != "PCM:Milo:happy:Hello there." {
		t.Fatalf("speech = %d %s %v %q", status, ctype, headers, out)
	}
	// No voice: the server's default.
	if _, _, _, out := s.podSpeechRespond(ctx, "POST", "/v1/audio/speech/", []byte(`{"input":"Hi"}`)); string(out) != "PCM:Harper::Hi" {
		t.Fatalf("default voice: %q", out)
	}
	status, _, _, out = s.podSpeechRespond(ctx, "GET", "/v1/voices?x=1", nil)
	if status != 200 || !strings.Contains(string(out), `"Milo"`) || !strings.Contains(string(out), `"default_voice":"Harper"`) {
		t.Fatalf("voices = %d %s", status, out)
	}
	for name, tc := range map[string]struct {
		method, path, body string
		want               int
	}{
		"empty":     {"POST", "/v1/audio/speech", `{"input":"  "}`, 400},
		"not json":  {"POST", "/v1/audio/speech", `nope`, 400},
		"too long":  {"POST", "/v1/audio/speech", `{"input":"` + strings.Repeat("é", podSpeechMaxRunes+1) + `"}`, 400},
		"mp3":       {"POST", "/v1/audio/speech", `{"input":"Hi","response_format":"mp3"}`, 400},
		"elsewhere": {"GET", "/api/pods", ``, 404},
	} {
		if status, _, _, out := s.podSpeechRespond(ctx, tc.method, tc.path, []byte(tc.body)); status != tc.want || !strings.Contains(string(out), `"error"`) {
			t.Errorf("%s: %d %s, want %d", name, status, out, tc.want)
		}
	}
	down := &Server{deps: Deps{TTS: speechTestTTS{fail: errors.New("upstream is down")}}}
	if status, _, _, out := down.podSpeechRespond(ctx, "POST", "/v1/audio/speech", []byte(`{"input":"Hi"}`)); status != 502 || !strings.Contains(string(out), "upstream is down") {
		t.Fatalf("failure = %d %s", status, out)
	} // A program in a Pod learns nothing of the path of an ssh:// address.
	for _, cfg := range []config.Config{{TTSBaseURL: "ssh://me@home/is"}, {CaramelBaseURL: "ssh://me@home/is"}} {
		tunnel := &Server{deps: Deps{Cfg: cfg, TTS: speechTestTTS{fail: errors.New("no /is/x")}}}
		for path, method := range map[string]string{"/v1/audio/speech": "POST", "/v1/voices": "GET"} {
			if status, _, _, out := tunnel.podSpeechRespond(ctx, method, path, []byte(`{"input":"Hi"}`)); status != 502 || strings.Contains(string(out), "/is") {
				t.Errorf("%s: %d %s", path, status, out)
			}
		}
	}

	if status, _, _, _ := (&Server{}).podSpeechRespond(ctx, "GET", "/v1/voices", nil); status != 503 {
		t.Fatalf("no TTS = %d, want 503", status)
	}
}

// The real relay program, run as it is inside a Pod, against the server side.
func TestPodSpeechRelayEndToEnd(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	info := filepath.Join(t.TempDir(), "speech.json")
	cmd := exec.Command(python, "-c", `import os;exec(os.environ["RATCHET_POD_HELPER"])`, "ratchet-pod-helper")
	cmd.Env = append(os.Environ(), "RATCHET_POD_HELPER="+PodSpeechRelay, "RATCHET_SPEECH_INFO="+info, "RATCHET_SPEECH_PORT=0")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr syncbuf.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start relay: %v", err)
	}
	s := &Server{deps: Deps{TTS: speechTestTTS{}}}
	served := make(chan error, 1)
	go func() {
		served <- s.servePodSpeech(struct {
			io.Reader
			io.Writer
		}{stdout, stdin}, "test")
	}()

	var base string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if raw, err := os.ReadFile(info); err == nil {
			var v struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(raw, &v) == nil && v.URL != "" {
				base = v.URL
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay never announced itself (stderr: %s)", stderr.String())
		}
	}

	// Several at once: answers must reach the request that asked.
	type result struct {
		want, got string
		rate      string
		err       error
	}
	results := make(chan result, 6)
	for i := 0; i < 6; i++ {
		text := strings.Repeat("word ", i+1) + "end"
		go func() {
			res, err := http.Post(base+"/audio/speech", "application/json", strings.NewReader(`{"input":"`+text+`","voice":"Milo"}`))
			if err != nil {
				results <- result{err: err}
				return
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			results <- result{want: "PCM:Milo::" + text, got: string(b), rate: res.Header.Get("X-Sample-Rate")}
		}()
	}
	for i := 0; i < 6; i++ {
		r := <-results
		if r.err != nil || r.got != r.want || r.rate != "24000" {
			t.Fatalf("speech through the relay: got %q rate %q err %v, want %q", r.got, r.rate, r.err, r.want)
		}
	}
	res, err := http.Get(base + "/voices")
	if err != nil {
		t.Fatalf("voices: %v", err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), "Harper") {
		t.Fatalf("voices = %d %s", res.StatusCode, b)
	}
	res, err = http.Post(base+"/audio/speech", "application/json", strings.NewReader(`{"input":""}`))
	if err != nil || res.StatusCode != 400 {
		t.Fatalf("empty input: %v %v", res, err)
	}
	res.Body.Close()

	// Letting go of the relay ends it, and it takes its announcement with it.
	stdin.Close()
	kill := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	// Read to its end first: Wait closes the relay's output.
	serr := <-served
	_ = cmd.Wait()
	if !kill.Stop() {
		t.Fatalf("the relay did not exit when its input closed")
	}
	if serr != nil {
		t.Fatalf("servePodSpeech: %v", serr)
	}
	if _, err := os.Stat(info); !os.IsNotExist(err) {
		t.Fatalf("the relay left %s behind", info)
	}
}

type speechHelperConn struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	mu     sync.Mutex
	closed bool
}

func newSpeechHelperConn() *speechHelperConn {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("{\"ready\":8890}\n"))
	}()
	return &speechHelperConn{r: pr, w: pw}
}

func (c *speechHelperConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *speechHelperConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *speechHelperConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	_ = c.w.Close()
	return c.r.Close()
}
func (c *speechHelperConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

type speechHelperSandbox struct {
	model.SandboxManager
	mu            sync.Mutex
	conns         map[string]*speechHelperConn
	importErr     error
	manifestBytes []byte
}

func (s *speechHelperSandbox) StartPodHelper(_ context.Context, pod model.Pod, _ string, _ []string, _ func([]byte)) (io.ReadWriteCloser, error) {
	conn := newSpeechHelperConn()
	s.mu.Lock()
	s.conns[pod.ID] = conn
	s.mu.Unlock()
	return conn, nil
}

func (s *speechHelperSandbox) WriteFileBytesIfActive(context.Context, model.Pod, string, []byte) (bool, error) {
	return true, nil
}

func (s *speechHelperSandbox) RemovePodResources(context.Context, model.Pod, bool) error {
	return nil
}

func (s *speechHelperSandbox) ImportWorkspace7z(ctx context.Context, _ model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	_, _ = io.Copy(io.Discard, src)
	s.mu.Lock()
	err, manifest := s.importErr, s.manifestBytes
	s.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = apply(ctx, model.ArchiveManifest{Data: manifest})
	return err
}

func (s *speechHelperSandbox) ReadFileBytes(context.Context, model.Pod, string, int) ([]byte, error) {
	return nil, os.ErrNotExist
}

func (s *speechHelperSandbox) RunBash(context.Context, model.BashRequest) (model.BashResult, error) {
	return model.BashResult{}, nil
}

func assertPodSpeechAndPronCleared(t *testing.T, srv *Server, podIDs ...string) {
	t.Helper()
	srv.podSpeechMu.Lock()
	for _, podID := range podIDs {
		if _, ok := srv.podSpeechOn[podID]; ok {
			srv.podSpeechMu.Unlock()
			t.Fatalf("podSpeechOn still contains deleted pod %s", podID)
		}
		if _, ok := srv.podSpeech[podID]; ok {
			srv.podSpeechMu.Unlock()
			t.Fatalf("podSpeech still contains deleted pod %s", podID)
		}
		if _, ok := srv.podSpeechTried[podID]; ok {
			srv.podSpeechMu.Unlock()
			t.Fatalf("podSpeechTried still contains deleted pod %s", podID)
		}
	}
	srv.podSpeechMu.Unlock()

	srv.podPronMu.Lock()
	for _, podID := range podIDs {
		if _, ok := srv.podPronSynced[podID]; ok {
			srv.podPronMu.Unlock()
			t.Fatalf("podPronSynced still contains deleted pod %s", podID)
		}
	}
	srv.podPronMu.Unlock()
}

func TestDeletePodClearsSpeechState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	const owner = "owner"
	if _, err := st.EnsureUser(ctx, owner, owner, model.UserRoleAdmin); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	podOn, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:   owner,
		CreatedBy:     owner,
		Slug:          "speak-on",
		DisplayName:   "Speak On",
		SpeechEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreatePod(podOn): %v", err)
	}
	podOff, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:   owner,
		CreatedBy:     owner,
		Slug:          "speak-off",
		DisplayName:   "Speak Off",
		SpeechEnabled: false,
	})
	if err != nil {
		t.Fatalf("CreatePod(podOff): %v", err)
	}

	sb := &speechHelperSandbox{conns: map[string]*speechHelperConn{}}
	srv := New(Deps{
		Cfg:             config.Config{AuthMode: "dev", DataDir: t.TempDir()},
		Store:           st,
		Sandbox:         sb,
		TTS:             speechTestTTS{},
		UserFromContext: func(context.Context) string { return owner },
	})

	srv.NotePodVMStatus(model.PodVMStatus{PodID: podOn.ID, State: "active", ContainerID: "c-on"})
	srv.NotePodVMStatus(model.PodVMStatus{PodID: podOff.ID, State: "active", ContainerID: "c-off"})

	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.podSpeechMu.Lock()
		_, hasOn := srv.podSpeechOn[podOn.ID]
		_, hasOff := srv.podSpeechOn[podOff.ID]
		liveOn := srv.podSpeech[podOn.ID] != nil
		srv.podSpeechMu.Unlock()
		if hasOn && hasOff && liveOn {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for speech state (hasOn=%v hasOff=%v liveOn=%v)", hasOn, hasOff, liveOn)
		}
		time.Sleep(10 * time.Millisecond)
	}

	sb.mu.Lock()
	connOn := sb.conns[podOn.ID]
	sb.mu.Unlock()
	if connOn == nil {
		t.Fatal("expected live speech helper connection for podOn")
	}

	for _, podID := range []string{podOn.ID, podOff.ID} {
		req := httptest.NewRequest(http.MethodDelete, "/api/pods/"+podID, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE /api/pods/%s status=%d body=%s, want 204", podID, rec.Code, rec.Body.String())
		}
	}

	if !connOn.isClosed() {
		t.Fatal("expected deleted pod's speech helper connection to be closed")
	}

	assertPodSpeechAndPronCleared(t, srv, podOn.ID, podOff.ID)
}

type speechRaceStore struct {
	model.Store
	mu     sync.Mutex
	hookFn func(ctx context.Context, id string) (model.Pod, bool, error)
}

func (r *speechRaceStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	r.mu.Lock()
	fn := r.hookFn
	r.mu.Unlock()
	if fn != nil {
		if pod, handled, err := fn(ctx, id); handled {
			return pod, err
		}
	}
	return r.Store.GetPod(ctx, id)
}

func TestLateSyncPodSpeechAfterDeleteDoesNotLeak(t *testing.T) {
	baseStore, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = baseStore.Close() })

	ctx := context.Background()
	const owner = "owner"
	if _, err := baseStore.EnsureUser(ctx, owner, owner, model.UserRoleAdmin); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	podOn, err := baseStore.CreatePod(ctx, model.Pod{
		OwnerUserID:   owner,
		CreatedBy:     owner,
		Slug:          "race-on",
		DisplayName:   "Race On",
		SpeechEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreatePod(podOn): %v", err)
	}
	podOff, err := baseStore.CreatePod(ctx, model.Pod{
		OwnerUserID:   owner,
		CreatedBy:     owner,
		Slug:          "race-off",
		DisplayName:   "Race Off",
		SpeechEnabled: false,
	})
	if err != nil {
		t.Fatalf("CreatePod(podOff): %v", err)
	}

	st := &speechRaceStore{Store: baseStore}
	sb := &speechHelperSandbox{conns: map[string]*speechHelperConn{}}
	srv := New(Deps{
		Cfg:             config.Config{AuthMode: "dev", DataDir: t.TempDir()},
		Store:           st,
		Sandbox:         sb,
		TTS:             speechTestTTS{},
		UserFromContext: func(context.Context) string { return owner },
	})

	// Pause each NotePodVMStatus goroutine right after it reads its Pod (before
	// DeletePod runs), then delete both Pods and release the goroutines so
	// syncPodSpeech runs after deletePodAndResources's final closePodSpeech.
	var interceptedMu sync.Mutex
	intercepted := map[string]bool{}
	fetchedCh := make(chan string, 2)
	releaseCh := make(chan struct{})
	recheckedCh := make(chan string, 4)

	st.hookFn = func(ctx context.Context, id string) (model.Pod, bool, error) {
		interceptedMu.Lock()
		first := !intercepted[id]
		if first {
			intercepted[id] = true
		}
		interceptedMu.Unlock()
		if first {
			pod, err := baseStore.GetPod(ctx, id)
			fetchedCh <- id
			<-releaseCh
			return pod, true, err
		}
		select {
		case <-releaseCh:
			pod, err := baseStore.GetPod(ctx, id)
			recheckedCh <- id
			return pod, true, err
		default:
			return model.Pod{}, false, nil
		}
	}

	srv.NotePodVMStatus(model.PodVMStatus{PodID: podOn.ID, State: "active", ContainerID: "c-on"})
	srv.NotePodVMStatus(model.PodVMStatus{PodID: podOff.ID, State: "active", ContainerID: "c-off"})

	for i := 0; i < 2; i++ {
		select {
		case <-fetchedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for NotePodVMStatus GetPod before delete")
		}
	}

	for _, podID := range []string{podOn.ID, podOff.ID} {
		req := httptest.NewRequest(http.MethodDelete, "/api/pods/"+podID, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE /api/pods/%s status=%d body=%s, want 204", podID, rec.Code, rec.Body.String())
		}
	}

	close(releaseCh)

	for i := 0; i < 2; i++ {
		select {
		case <-recheckedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for syncPodSpeech GetPod re-check after delete")
		}
	}

	// Wait for both background NotePodVMStatus goroutines to finish clearing
	// their transient entries, then assert nothing remains and no helper started.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		srv.podSpeechMu.Lock()
		_, hasOn := srv.podSpeechOn[podOn.ID]
		_, hasOff := srv.podSpeechOn[podOff.ID]
		srv.podSpeechMu.Unlock()
		srv.podPronMu.Lock()
		_, hasPronOn := srv.podPronSynced[podOn.ID]
		_, hasPronOff := srv.podPronSynced[podOff.ID]
		srv.podPronMu.Unlock()
		if !hasOn && !hasOff && !hasPronOn && !hasPronOff {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted pod state leaked after late syncPodSpeech (hasOn=%v hasOff=%v hasPronOn=%v hasPronOff=%v)", hasOn, hasOff, hasPronOn, hasPronOff)
		}
	}

	// Also verify a status arriving completely after deletion leaves no podPronSynced entry.
	srv.NotePodVMStatus(model.PodVMStatus{PodID: podOn.ID, State: "active", ContainerID: "c-late"})
	select {
	case <-recheckedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-delete NotePodVMStatus GetPod")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		srv.podPronMu.Lock()
		_, hasPron := srv.podPronSynced[podOn.ID]
		srv.podPronMu.Unlock()
		if !hasPron {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post-delete NotePodVMStatus leaked podPronSynced entry")
		}
	}

	sb.mu.Lock()
	started := len(sb.conns)
	sb.mu.Unlock()
	if started != 0 {
		t.Fatalf("StartPodHelper called %d times for deleted pods, want 0", started)
	}
	assertPodSpeechAndPronCleared(t, srv, podOn.ID, podOff.ID)
}

func TestImportWorkspaceRollbackClearsSpeechState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	const owner = "owner"
	if _, err := st.EnsureUser(ctx, owner, owner, model.UserRoleAdmin); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	sb := &speechHelperSandbox{conns: map[string]*speechHelperConn{}}
	srv := New(Deps{
		Cfg:             config.Config{AuthMode: "dev", DataDir: t.TempDir()},
		Store:           st,
		Sandbox:         sb,
		TTS:             speechTestTTS{},
		UserFromContext: func(context.Context) string { return owner },
	})

	runRollbackCase := func(name, slug string, importErr error, manifestBytes []byte) {
		t.Helper()
		pod, err := st.CreatePod(ctx, model.Pod{
			OwnerUserID:   owner,
			CreatedBy:     owner,
			Slug:          slug,
			DisplayName:   slug,
			SpeechEnabled: true,
		})
		if err != nil {
			t.Fatalf("%s CreatePod: %v", name, err)
		}
		srv.NotePodVMStatus(model.PodVMStatus{PodID: pod.ID, State: "active", ContainerID: "c-" + slug})
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			srv.podSpeechMu.Lock()
			live := srv.podSpeechOn[pod.ID] && srv.podSpeech[pod.ID] != nil
			srv.podSpeechMu.Unlock()
			srv.podPronMu.Lock()
			_, pron := srv.podPronSynced[pod.ID]
			srv.podPronMu.Unlock()
			if live && pron {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s timed out waiting for speech/pronunciation state", name)
			}
		}

		sb.mu.Lock()
		conn := sb.conns[pod.ID]
		sb.importErr = importErr
		sb.manifestBytes = manifestBytes
		sb.mu.Unlock()
		if conn == nil {
			t.Fatalf("%s expected live speech helper connection", name)
		}

		req := httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/import?rollback_on_error=1", strings.NewReader("archive-bytes"))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s POST import status=%d body=%s, want 400", name, rec.Code, rec.Body.String())
		}

		if _, err := st.GetPod(ctx, pod.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s expected rolled-back pod to be deleted, GetPod err=%v", name, err)
		}
		if !conn.isClosed() {
			t.Fatalf("%s expected speech helper connection to close on rollback", name)
		}
		assertPodSpeechAndPronCleared(t, srv, pod.ID)
	}

	// Branch 1: ImportWorkspace7z fails directly.
	runRollbackCase("import-7z-error", "rb-import-err", model.ErrInvalidArchive, nil)
	// Branch 2: ImportWorkspace7z succeeds, restorePodArchiveFromWorkspace fails on malformed manifest.
	runRollbackCase("manifest-restore-error", "rb-manifest-err", nil, []byte("{malformed-json"))
}
