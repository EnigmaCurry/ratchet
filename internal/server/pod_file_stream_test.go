package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

type podFileHarness struct {
	srv http.Handler
	sb  *fakeSandbox
	pod model.Pod
	st  *store.SQLiteStore

	dataDir string
}

func newPodFileHarness(t *testing.T) *podFileHarness {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	sb := newFakeSandbox()
	sb.bigFiles = map[string]int64{}
	sb.mtimes = map[string]time.Time{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "stream-pod", DisplayName: "Stream"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return &podFileHarness{srv: srv, sb: sb, pod: pod, st: st, dataDir: tmp}
}

func (h *podFileHarness) do(method, path, rangeHdr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func (h *podFileHarness) fileURL(p string) string {
	return "/api/pods/" + h.pod.ID + "/files?path=" + p
}

func TestWorkspaceViewVideoKindUsesStatOnly(t *testing.T) {
	h := newPodFileHarness(t)
	mtime := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	cases := map[string]string{
		"/workspace/v/a.mp4":  "video/mp4",
		"/workspace/v/b.WEBM": "video/webm",
		"/workspace/v/c.mov":  "video/quicktime",
		"/workspace/v/d.ogv":  "video/ogg",
		"/workspace/v/e.M4V":  "video/mp4",
		"/workspace/v/f.mkv":  "video/x-matroska",
	}
	i := int64(0)
	for p := range cases {
		i++
		// 200+ MiB videos: never read into memory by /workspace/view.
		h.sb.bigFiles[p] = 200<<20 + i
		h.sb.mtimes[p] = mtime
	}
	for p, mime := range cases {
		rec := h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path="+p, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", p, rec.Code, rec.Body.String())
		}
		var resp model.WorkspaceFileViewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode: %v", p, err)
		}
		wantRaw := "/api/pods/" + h.pod.ID + "/files?path=" + strings.ReplaceAll(p, "/", "%2F")
		if resp.Kind != "video" || resp.MIME != mime || resp.Path != p || resp.Name != filepath.Base(p) ||
			resp.TotalSize != h.sb.bigFiles[p] || resp.RawURL != wantRaw || resp.Content != "" || resp.ContentHash == "" {
			t.Fatalf("%s: unexpected response %+v (want raw %q)", p, resp, wantRaw)
		}
		if resp.Mtime == nil || !resp.Mtime.Equal(mtime) {
			t.Fatalf("%s: mtime = %v, want %v", p, resp.Mtime, mtime)
		}
	}
	if h.sb.readWorkspaceCount != 0 || h.sb.readBytesCount != 0 || len(h.sb.openRanges) != 0 {
		t.Fatalf("video view must not read bytes: ReadWorkspaceFile=%d ReadFileBytes=%d opens=%d",
			h.sb.readWorkspaceCount, h.sb.readBytesCount, len(h.sb.openRanges))
	}

	// Content hash changes when the file changes (size or mtime).
	p := "/workspace/v/a.mp4"
	get := func() model.WorkspaceFileViewResponse {
		rec := h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path="+p, "")
		var resp model.WorkspaceFileViewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp
	}
	before := get().ContentHash
	h.sb.mtimes[p] = mtime.Add(time.Second)
	if after := get().ContentHash; after == before {
		t.Fatal("content_hash should change when mtime changes")
	}

	// Missing video -> 404, a directory named like a video -> 400, locked -> 423.
	rec := h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path=/workspace/v/missing.mp4", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing video: expected 404, got %d", rec.Code)
	}
	h.sb.dirs["/workspace/dir.mp4"] = true
	rec = h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path=/workspace/dir.mp4", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dir video: expected 400, got %d", rec.Code)
	}
	h.sb.statErr = fmt.Errorf("%w: path escapes", model.ErrWorkspaceInvalidPath)
	rec = h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path=/workspace/v/a.mp4", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("escaping video: expected 400, got %d", rec.Code)
	}
	h.sb.statErr = model.ErrPodLocked
	rec = h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path=/workspace/v/a.mp4", "")
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked: expected 423, got %d", rec.Code)
	}
}

func TestGetPodFileFullAndHead(t *testing.T) {
	h := newPodFileHarness(t)
	body := []byte("0123456789abcdefghij")
	h.sb.bytes["/workspace/clip.mp4"] = body

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := h.do(method, h.fileURL("/workspace/clip.mp4"), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", method, rec.Code, rec.Body.String())
		}
		hd := rec.Header()
		if hd.Get("Accept-Ranges") != "bytes" || hd.Get("Content-Length") != "20" || hd.Get("Content-Type") != "video/mp4" ||
			hd.Get("X-Content-Type-Options") != "nosniff" || hd.Get("Content-Range") != "" {
			t.Fatalf("%s: unexpected headers %v", method, hd)
		}
		if cd := hd.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") || !strings.Contains(cd, "clip.mp4") {
			t.Fatalf("%s: content-disposition = %q", method, cd)
		}
		if method == http.MethodGet && !bytes.Equal(rec.Body.Bytes(), body) {
			t.Fatalf("GET body = %q", rec.Body.String())
		}
		if method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatalf("HEAD must not have a body, got %d bytes", rec.Body.Len())
		}
	}
	if len(h.sb.openRanges) != 1 {
		t.Fatalf("HEAD must not open a stream; opens=%v", h.sb.openRanges)
	}
	if h.sb.openClosed != len(h.sb.openRanges) {
		t.Fatalf("every opened stream must be closed: opened=%d closed=%d", len(h.sb.openRanges), h.sb.openClosed)
	}

	rec := h.do(http.MethodGet, h.fileURL("/workspace/clip.mp4")+"&download=1", "")
	if cd := rec.Header().Get("Content-Disposition"); rec.Code != http.StatusOK || !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("download=1: code %d content-disposition %q", rec.Code, cd)
	}
	if rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("download=1 content-type = %q", rec.Header().Get("Content-Type"))
	}

	// Every recognized video type is inline with its MIME type.
	for name, ct := range map[string]string{"a.webm": "video/webm", "a.MOV": "video/quicktime", "a.ogv": "video/ogg", "a.m4v": "video/mp4", "a.mkv": "video/x-matroska"} {
		h.sb.bytes["/workspace/"+name] = []byte("x")
		rec := h.do(http.MethodGet, h.fileURL("/workspace/"+name), "")
		if rec.Header().Get("Content-Type") != ct || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "inline") {
			t.Fatalf("%s: headers %v", name, rec.Header())
		}
	}

	// Dangerous and unknown types stay attachment + octet-stream.
	for _, name := range []string{"page.html", "script.js", "notes.txt", "blob.unknown"} {
		h.sb.bytes["/workspace/"+name] = []byte("<script>alert(1)</script>")
		rec := h.do(http.MethodGet, h.fileURL("/workspace/"+name), "")
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" ||
			!strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") ||
			rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: code %d headers %v", name, rec.Code, rec.Header())
		}
	}

	// SVG keeps its CSP.
	h.sb.bytes["/workspace/a.svg"] = []byte("<svg/>")
	rec = h.do(http.MethodGet, h.fileURL("/workspace/a.svg"), "")
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("svg CSP missing: %v", rec.Header())
	}
}

func TestGetPodFileByteRanges(t *testing.T) {
	h := newPodFileHarness(t)
	body := []byte("0123456789abcdefghij") // 20 bytes
	h.sb.bytes["/workspace/clip.mp4"] = body
	u := h.fileURL("/workspace/clip.mp4")

	cases := []struct {
		rng        string
		start, end int
	}{
		{"bytes=0-9", 0, 9},
		{"bytes=5-", 5, 19},
		{"bytes=-4", 16, 19},
		{"bytes=15-100", 15, 19},
		{"bytes=0-1", 0, 1},
		{"bytes=19-19", 19, 19},
		{"bytes=-100", 0, 19},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := h.do(method, u, tc.rng)
			if rec.Code != http.StatusPartialContent {
				t.Fatalf("%s %s: expected 206, got %d: %s", method, tc.rng, rec.Code, rec.Body.String())
			}
			wantCR := fmt.Sprintf("bytes %d-%d/20", tc.start, tc.end)
			wantLen := strconv.Itoa(tc.end - tc.start + 1)
			if cr := rec.Header().Get("Content-Range"); cr != wantCR {
				t.Fatalf("%s %s: Content-Range = %q, want %q", method, tc.rng, cr, wantCR)
			}
			if cl := rec.Header().Get("Content-Length"); cl != wantLen {
				t.Fatalf("%s %s: Content-Length = %q, want %q", method, tc.rng, cl, wantLen)
			}
			if rec.Header().Get("Accept-Ranges") != "bytes" || rec.Header().Get("Content-Type") != "video/mp4" {
				t.Fatalf("%s %s: headers %v", method, tc.rng, rec.Header())
			}
			if method == http.MethodGet && !bytes.Equal(rec.Body.Bytes(), body[tc.start:tc.end+1]) {
				t.Fatalf("GET %s: body = %q, want %q", tc.rng, rec.Body.String(), body[tc.start:tc.end+1])
			}
			if method == http.MethodHead && rec.Body.Len() != 0 {
				t.Fatalf("HEAD %s: unexpected body", tc.rng)
			}
		}
	}
	last := h.sb.openRanges[len(h.sb.openRanges)-1]
	if last != [2]int64{0, 20} {
		t.Fatalf("last open range = %v, want [0 20]", last)
	}

	// Unsatisfiable ranges -> 416 with Content-Range: bytes */size.
	for _, rng := range []string{"bytes=20-", "bytes=25-30", "bytes=10-5", "bytes=-0"} {
		rec := h.do(http.MethodGet, u, rng)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */20" {
			t.Fatalf("%s: expected 416 bytes */20, got %d %q", rng, rec.Code, rec.Header().Get("Content-Range"))
		}
	}

	// Malformed and multi-range headers fall back to a full 200.
	for _, rng := range []string{"bytes=0-1, 2-3", "bytes=abc", "bytes=x-y", "items=0-1", "bytes=", "bytes=5"} {
		rec := h.do(http.MethodGet, u, rng)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "20" || !bytes.Equal(rec.Body.Bytes(), body) ||
			rec.Header().Get("Content-Range") != "" {
			t.Fatalf("%q: expected full 200, got %d len %q", rng, rec.Code, rec.Header().Get("Content-Length"))
		}
	}

	// If-Range cannot be validated (no validators are emitted): serve full 200.
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	req.Header.Set("Range", "bytes=0-1")
	req.Header.Set("If-Range", `"stale"`)
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 20 {
		t.Fatalf("If-Range: expected full 200, got %d (%d bytes)", rec.Code, rec.Body.Len())
	}

	if h.sb.readBytesCount != 0 {
		t.Fatalf("/files must not use ReadFileBytes, got %d calls", h.sb.readBytesCount)
	}
	if h.sb.openClosed != len(h.sb.openRanges) {
		t.Fatalf("every opened stream must be closed: opened=%d closed=%d", len(h.sb.openRanges), h.sb.openClosed)
	}
}

func TestGetPodFileEmptyFile(t *testing.T) {
	h := newPodFileHarness(t)
	h.sb.bytes["/workspace/empty.mp4"] = []byte{}
	u := h.fileURL("/workspace/empty.mp4")

	rec := h.do(http.MethodGet, u, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "0" || rec.Header().Get("Accept-Ranges") != "bytes" || rec.Body.Len() != 0 {
		t.Fatalf("empty: code %d headers %v", rec.Code, rec.Header())
	}
	for _, rng := range []string{"bytes=0-", "bytes=0-0", "bytes=-1"} {
		rec := h.do(http.MethodGet, u, rng)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */0" {
			t.Fatalf("empty %s: expected 416 bytes */0, got %d %q", rng, rec.Code, rec.Header().Get("Content-Range"))
		}
	}
	if len(h.sb.openRanges) != 0 {
		t.Fatalf("empty file must not open a stream: %v", h.sb.openRanges)
	}
}

func TestGetPodFileLargeStreamsWithoutCap(t *testing.T) {
	h := newPodFileHarness(t)
	const size = int64(40<<20 + 123) // well above the old 16 MiB ReadFileBytes cap
	h.sb.bigFiles["/workspace/big.mkv"] = size
	u := h.fileURL("/workspace/big.mkv")

	rec := h.do(http.MethodGet, u+"&download=1", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != strconv.FormatInt(size, 10) {
		t.Fatalf("big: code %d len %q", rec.Code, rec.Header().Get("Content-Length"))
	}
	if int64(rec.Body.Len()) != size {
		t.Fatalf("big: body %d bytes, want %d", rec.Body.Len(), size)
	}
	b := rec.Body.Bytes()
	for _, off := range []int64{0, 250, 251, 16 << 20, size - 1} {
		if b[off] != byte(off%251) {
			t.Fatalf("big: byte %d = %d, want %d", off, b[off], byte(off%251))
		}
	}

	// A tail range (e.g. a trailing MP4 moov atom probe) streams only that slice.
	rec = h.do(http.MethodGet, u, fmt.Sprintf("bytes=%d-", size-1000))
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1000 ||
		rec.Header().Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", size-1000, size-1, size) {
		t.Fatalf("tail: code %d len %d cr %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Range"))
	}
	if rec.Body.Bytes()[0] != byte((size-1000)%251) {
		t.Fatal("tail: wrong first byte")
	}
	last := h.sb.openRanges[len(h.sb.openRanges)-1]
	if last != [2]int64{size - 1000, 1000} {
		t.Fatalf("tail open = %v", last)
	}
	if h.sb.readBytesCount != 0 {
		t.Fatalf("ReadFileBytes must not be used, got %d", h.sb.readBytesCount)
	}
}

func TestGetPodFileErrors(t *testing.T) {
	h := newPodFileHarness(t)
	h.sb.bytes["/workspace/clip.mp4"] = []byte("abc")

	rec := h.do(http.MethodGet, h.fileURL("/workspace/missing.mp4"), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing: expected 404, got %d", rec.Code)
	}
	h.sb.dirs["/workspace/somedir"] = true
	rec = h.do(http.MethodGet, h.fileURL("/workspace/somedir"), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("dir: expected 404, got %d", rec.Code)
	}
	rec = h.do(http.MethodGet, h.fileURL("/etc/passwd"), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("outside: expected 400, got %d", rec.Code)
	}
	rec = h.do(http.MethodHead, h.fileURL("/workspace/../etc/passwd"), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal HEAD: expected 400, got %d", rec.Code)
	}

	h.sb.statErr = fmt.Errorf("%w: path /workspace/link.mp4 resolves outside /workspace", model.ErrWorkspaceInvalidPath)
	rec = h.do(http.MethodGet, h.fileURL("/workspace/link.mp4"), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("symlink escape: expected 400, got %d", rec.Code)
	}
	h.sb.statErr = fmt.Errorf("%w: fifo", model.ErrWorkspaceNotRegularFile)
	rec = h.do(http.MethodGet, h.fileURL("/workspace/fifo"), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-regular: expected 404, got %d", rec.Code)
	}

	h.sb.statErr = model.ErrPodLocked
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec = h.do(method, h.fileURL("/workspace/clip.mp4"), "bytes=0-1")
		if rec.Code != http.StatusLocked {
			t.Fatalf("%s locked: expected 423, got %d", method, rec.Code)
		}
	}
	h.sb.statErr = nil

	// Stream open failure after a successful stat still yields a clean status.
	h.sb.openErr = model.ErrPodLocked
	rec = h.do(http.MethodGet, h.fileURL("/workspace/clip.mp4"), "")
	if rec.Code != http.StatusLocked || rec.Header().Get("Content-Type") == "video/mp4" {
		t.Fatalf("open locked: expected clean 423, got %d %v", rec.Code, rec.Header())
	}
}

func TestGetPodFileEncryptedNoStore(t *testing.T) {
	h := newPodFileHarness(t)
	enc, err := h.st.CreatePod(context.Background(), model.Pod{Slug: "enc-stream", DisplayName: "Enc", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	h.sb.bytes["/workspace/clip.mp4"] = []byte("abc")
	rec := h.do(http.MethodGet, "/api/pods/"+enc.ID+"/files?path=/workspace/clip.mp4", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("encrypted: code %d cache-control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

// /workspace/view answers 404 only for a path that does not exist, told by
// the error's type; an error that only says "not found" (an image missing
// while the Pod boots) is a server error, so the web UI keeps a Files tile's
// stored file and tries again.
func TestWorkspaceViewNotFoundIsTypedOnly(t *testing.T) {
	h := newPodFileHarness(t)
	view := func(p string) *httptest.ResponseRecorder {
		return h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/view?path="+p, "")
	}
	// Missing: the fake returns os.ErrNotExist (text) and ErrWorkspaceNotFound (video).
	if rec := view("/workspace/missing.md"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing file: expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := view("/workspace/missing.mp4"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing video: expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	h.sb.readWorkspaceErr = fmt.Errorf("%w: sandbox: file /workspace/gone.md: %w", model.ErrWorkspaceNotFound, os.ErrNotExist)
	if rec := view("/workspace/gone.md"); rec.Code != http.StatusNotFound {
		t.Fatalf("typed not found: expected 404, got %d", rec.Code)
	}

	// Errors that merely say "not found" are not a missing file.
	for _, msg := range []string{
		`sandbox: ensure container: image "ratchet-sandbox:latest" not found`,
		"sandbox: read /workspace/a.md failed (exit 1): command not found",
		"Error response from daemon: No such container: abc (not found)",
	} {
		h.sb.readWorkspaceErr = errors.New(msg)
		rec := view("/workspace/a.md")
		if rec.Code == http.StatusNotFound || rec.Code < 500 {
			t.Fatalf("%q: expected a 5xx, got %d", msg, rec.Code)
		}
		h.sb.readWorkspaceErr = nil
		h.sb.statErr = errors.New(msg)
		rec = view("/workspace/a.mp4")
		if rec.Code == http.StatusNotFound || rec.Code < 500 {
			t.Fatalf("%q (video): expected a 5xx, got %d", msg, rec.Code)
		}
		h.sb.statErr = nil
	}
}
