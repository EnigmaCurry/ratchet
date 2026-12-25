package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// Pod speech: a Pod whose owner has switched on "speech_enabled" may use the
// server's text-to-speech from programs running inside it.
//
// A Pod has no network route to Ratchet, and is given no credential. Instead
// Ratchet runs a small relay inside the Pod's container (PodSpeechRelay). The
// relay listens on the Pod's loopback, announces its address in
// PodSpeechInfoPath, and carries each HTTP request it receives to the server
// over its own stdin and stdout; the server answers the same way. Whatever can
// run in the Pod can therefore speak, which is what the permission grants, and
// nothing outside the Pod can.
//
// The relay offers an OpenAI-shaped subset:
//
//	GET  /v1/voices         {"default_voice": "...", "voices": [...]}
//	POST /v1/audio/speech   {"input", "voice", "tone", "response_format": "pcm"}
//	                        -> 16-bit little-endian mono PCM, rate in X-Sample-Rate
//
// The text is spoken as written: the owner's pronunciation guide is not
// applied here (it is in the Pod already, see PodPronunciationsPath).

// PodSpeechInfoPath is where the relay writes {"url": "http://127.0.0.1:PORT/v1"}.
const PodSpeechInfoPath = "/workspace/.ratchet/speech.json"

const (
	// podSpeechPort is the loopback port the relay asks for first; when it is
	// taken, the relay takes any free port. The info file names the one in use.
	podSpeechPort = 8890
	// podSpeechMaxRunes caps one request's text, as Ratchet's own speech does.
	podSpeechMaxRunes = 1000
	// podSpeechMaxAudio caps one answer.
	podSpeechMaxAudio = 64 << 20
	// podSpeechConcurrent is how many requests one Pod may have in flight.
	podSpeechConcurrent = 2
	podSpeechTimeout    = 3 * time.Minute
	// podSpeechRetry is the least time between attempts to start a Pod's relay.
	podSpeechRetry = 30 * time.Second
)

// PodSpeechRelay is the program run inside the Pod (Python 3, standard library
// only). Wire format, one frame at a time on each side:
//
//	relay -> server   {"ready": PORT} once, or {"fatal": "why"}
//	relay -> server   {"id": N, "method": "...", "path": "...", "body": "<base64>"}\n
//	server -> relay   {"id": N, "status": 200, "type": "...", "headers": {...}, "len": L}\n then L bytes
//
// It exits when its stdin closes: when the server lets go of it or stops.
const PodSpeechRelay = `
import base64, json, os, sys, threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

out, inp = sys.stdout.buffer, sys.stdin.buffer
lock = threading.Lock()
waiting = {}
seq = [0]
info = os.environ.get("RATCHET_SPEECH_INFO", "")
mine = [""]

def send(obj):
    out.write((json.dumps(obj) + "\n").encode())
    out.flush()

def leave():
    try:
        if info and mine[0] and open(info).read() == mine[0]:
            os.remove(info)
    except Exception:
        pass
    os._exit(0)

class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def answer(self, status, ctype, body, headers=None):
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def relay(self):
        n = int(self.headers.get("Content-Length") or 0)
        if n > 1 << 20:
            self.close_connection = True
            return self.answer(413, "application/json", b'{"error":"request too large"}')
        body = self.rfile.read(n) if n else b""
        slot = {"ev": threading.Event()}
        with lock:
            seq[0] += 1
            i = seq[0]
            waiting[i] = slot
            send({"id": i, "method": self.command, "path": self.path, "body": base64.b64encode(body).decode()})
        if not slot["ev"].wait(300):
            with lock:
                waiting.pop(i, None)
            return self.answer(504, "application/json", b'{"error":"the Ratchet server did not answer"}')
        self.answer(slot["status"], slot["type"], slot["body"], slot["headers"])

    do_GET = do_POST = relay

def reader():
    while True:
        line = inp.readline()
        if not line:
            leave()
        head = json.loads(line)
        body = inp.read(head.get("len", 0)) if head.get("len") else b""
        with lock:
            slot = waiting.pop(head.get("id"), None)
        if slot:
            slot.update(status=head.get("status", 502), type=head.get("type", "application/json"), headers=head.get("headers") or {}, body=body)
            slot["ev"].set()

server = None
for port in (int(os.environ.get("RATCHET_SPEECH_PORT", "0")), 0):
    try:
        server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        break
    except OSError:
        pass
if server is None:
    send({"fatal": "cannot listen on 127.0.0.1"})
    os._exit(1)
server.daemon_threads = True
port = server.server_address[1]
if info:
    mine[0] = json.dumps({"url": "http://127.0.0.1:%d/v1" % port}) + "\n"
    try:
        with open(info + ".tmp", "w") as f:
            f.write(mine[0])
        os.replace(info + ".tmp", info)
    except Exception as err:
        send({"fatal": "cannot write %s: %s" % (info, err)})
        os._exit(1)
send({"ready": port})
threading.Thread(target=reader, daemon=True).start()
server.serve_forever()
`

// podHelperStarter is the part of the sandbox this feature needs
// (sandbox.SandboxManager.StartPodHelper). Sandboxes without it cannot relay.
type podHelperStarter interface {
	StartPodHelper(ctx context.Context, pod model.Pod, program string, env []string, onStderr func([]byte)) (io.ReadWriteCloser, error)
}

// podSpeechBridge is one Pod's live relay.
type podSpeechBridge struct {
	containerID string // "" until a status names it
	conn        io.ReadWriteCloser
}

type podSpeechFrame struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body"`
	Ready  int    `json:"ready"`
	Fatal  string `json:"fatal"`
}

type podSpeechReply struct {
	ID      int64             `json:"id"`
	Status  int               `json:"status"`
	Type    string            `json:"type"`
	Headers map[string]string `json:"headers,omitempty"`
	Len     int               `json:"len"`
}

func (s *Server) podSpeechAvailable() bool {
	if s.deps.Sandbox == nil || s.deps.TTS == nil || !s.deps.TTS.Enabled() {
		return false
	}
	_, ok := s.deps.Sandbox.(podHelperStarter)
	return ok
}

// syncPodSpeech brings one Pod's relay in line with its setting: started if
// the Pod allows speech and is running, stopped otherwise. containerID may be
// "" when the caller does not know it. It never boots a Pod. It returns false
// when the Pod no longer exists in the store.
func (s *Server) syncPodSpeech(ctx context.Context, pod model.Pod, containerID string) bool {
	s.podSpeechMu.Lock()
	if s.podSpeechOn == nil {
		s.podSpeechOn = map[string]bool{}
		s.podSpeech = map[string]*podSpeechBridge{}
		s.podSpeechTried = map[string]time.Time{}
	}
	want := pod.SpeechEnabled && s.podSpeechAvailable()
	s.podSpeechOn[pod.ID] = want
	cur := s.podSpeech[pod.ID]
	if cur != nil && want && (containerID == "" || cur.containerID == "" || cur.containerID == containerID) {
		if cur.containerID == "" {
			cur.containerID = containerID
		}
		s.podSpeechMu.Unlock()
		return true
	}
	if cur != nil {
		delete(s.podSpeech, pod.ID)
	}
	if !want {
		delete(s.podSpeechTried, pod.ID)
	} else {
		s.podSpeechTried[pod.ID] = time.Now()
	}
	s.podSpeechMu.Unlock()
	if cur != nil {
		_ = cur.conn.Close()
	}
	// A NotePodVMStatus or handleUpdatePod goroutine may have read the Pod right
	// before DeletePod ran; re-checking after storing ensures either delete's
	// post-DeletePod closePodSpeech or this check removes the entry.
	if s.deps.Store != nil {
		checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := s.deps.Store.GetPod(checkCtx, pod.ID)
		cancel()
		if errors.Is(err, store.ErrNotFound) {
			s.closePodSpeech(pod.ID)
			return false
		}
	}
	if !want {
		return true
	}

	starter := s.deps.Sandbox.(podHelperStarter)
	conn, err := starter.StartPodHelper(ctx, pod, PodSpeechRelay, []string{
		"RATCHET_SPEECH_INFO=" + PodSpeechInfoPath,
		"RATCHET_SPEECH_PORT=" + strconv.Itoa(podSpeechPort),
	}, nil)
	if err != nil {
		// A sleeping or locked Pod is the ordinary case; it is tried again when it boots.
		slog.Debug("pod speech: relay not started", "pod", pod.Slug, "err", err)
		return true
	}
	b := &podSpeechBridge{containerID: containerID, conn: conn}
	s.podSpeechMu.Lock()
	if old := s.podSpeech[pod.ID]; old != nil || !s.podSpeechOn[pod.ID] {
		// Someone else started one meanwhile, or the setting was switched off.
		s.podSpeechMu.Unlock()
		_ = conn.Close()
		return true
	}
	s.podSpeech[pod.ID] = b
	s.podSpeechMu.Unlock()
	go func() {
		err := s.servePodSpeech(conn, pod.Slug)
		_ = conn.Close()
		s.podSpeechMu.Lock()
		if s.podSpeech[pod.ID] == b {
			delete(s.podSpeech, pod.ID)
		}
		s.podSpeechMu.Unlock()
		slog.Info("pod speech: relay stopped", "pod", pod.Slug, "err", err)
	}()
	return true
}

// closePodSpeech drops a Pod's relay and cached speech state (its container is gone).
func (s *Server) closePodSpeech(podID string) {
	s.podSpeechMu.Lock()
	cur := s.podSpeech[podID]
	delete(s.podSpeechOn, podID)
	delete(s.podSpeech, podID)
	delete(s.podSpeechTried, podID)
	s.podSpeechMu.Unlock()
	if cur != nil {
		_ = cur.conn.Close()
	}
}

// podSpeechNeedsStart reports whether a running Pod that allows speech has no
// relay, or one left over from an earlier container, and is due another try.
func (s *Server) podSpeechNeedsStart(podID, containerID string) bool {
	s.podSpeechMu.Lock()
	defer s.podSpeechMu.Unlock()
	if !s.podSpeechOn[podID] {
		return false
	}
	if cur := s.podSpeech[podID]; cur != nil {
		if cur.containerID == "" {
			cur.containerID = containerID
		}
		if cur.containerID == containerID {
			return false
		}
	}
	if time.Since(s.podSpeechTried[podID]) < podSpeechRetry {
		return false
	}
	s.podSpeechTried[podID] = time.Now()
	return true
}

// servePodSpeech answers one relay's requests until its stream ends.
func (s *Server) servePodSpeech(conn io.ReadWriter, podSlug string) error {
	in := bufio.NewReaderSize(conn, 64<<10)
	readFrame := func() (podSpeechFrame, error) {
		var f podSpeechFrame
		line, err := readLineLimit(in, 2<<20)
		if err != nil {
			return f, err
		}
		if err := json.Unmarshal(line, &f); err != nil {
			return f, fmt.Errorf("bad frame from the relay: %w", err)
		}
		return f, nil
	}
	first, err := readFrame()
	if err != nil {
		return err
	}
	if first.Fatal != "" || first.Ready == 0 {
		return fmt.Errorf("the relay could not start: %s", first.Fatal)
	}
	slog.Info("pod speech: relay started", "pod", podSlug, "port", first.Ready)

	var wmu sync.Mutex
	slots := make(chan struct{}, podSpeechConcurrent)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for {
		f, err := readFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		go func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			rctx, rcancel := context.WithTimeout(ctx, podSpeechTimeout)
			defer rcancel()
			body, _ := base64.StdEncoding.DecodeString(f.Body)
			status, ctype, headers, out := s.podSpeechRespond(rctx, f.Method, f.Path, body)
			head, _ := json.Marshal(podSpeechReply{ID: f.ID, Status: status, Type: ctype, Headers: headers, Len: len(out)})
			wmu.Lock()
			defer wmu.Unlock()
			if _, err := conn.Write(append(head, '\n')); err == nil {
				_, _ = conn.Write(out)
			}
		}()
	}
}

// readLineLimit reads one newline-ended line of at most max bytes.
func readLineLimit(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if len(line) > max {
			return nil, errors.New("frame too long")
		}
	}
}

// podSpeechRespond answers one HTTP request made inside a Pod.
func (s *Server) podSpeechRespond(ctx context.Context, method, path string, body []byte) (status int, ctype string, headers map[string]string, out []byte) {
	fail := func(code int, msg string) (int, string, map[string]string, []byte) {
		b, _ := json.Marshal(map[string]string{"error": msg})
		return code, "application/json", nil, b
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimRight(path, "/")
	tts := s.deps.TTS
	if tts == nil || !tts.Enabled() {
		return fail(503, "text-to-speech is not configured on this Ratchet server")
	}
	switch {
	case method == "GET" && (path == "/v1/voices" || path == "/v1/audio/voices"):
		voices, err := tts.ListVoices(ctx)
		if err != nil {
			return fail(502, "cannot list voices: "+s.publicSpeechError(ctx, "", err))
		}
		b, _ := json.Marshal(map[string]any{"default_voice": tts.DefaultVoice(), "voices": voices})
		return 200, "application/json", nil, b
	case method == "POST" && path == "/v1/audio/speech":
		var req struct {
			Input  string `json:"input"`
			Voice  string `json:"voice"`
			Tone   string `json:"tone"`
			Format string `json:"response_format"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return fail(400, "the request body is not JSON: "+err.Error())
		}
		text := strings.TrimSpace(req.Input)
		if text == "" {
			return fail(400, "input is empty")
		}
		if n := utf8.RuneCountInString(text); n > podSpeechMaxRunes {
			return fail(400, fmt.Sprintf("input is %d characters; the limit is %d per request", n, podSpeechMaxRunes))
		}
		if f := strings.ToLower(strings.TrimSpace(req.Format)); f != "" && f != "pcm" {
			return fail(400, `only response_format "pcm" is offered (16-bit little-endian mono; the rate is in X-Sample-Rate)`)
		}
		voice := strings.TrimSpace(req.Voice)
		if voice == "" {
			voice = tts.DefaultVoice()
		}
		buf := &limitedBuffer{max: podSpeechMaxAudio}
		if err := tts.StreamSpeech(ctx, model.SpeechRequest{Text: text, Voice: voice, Tone: strings.TrimSpace(req.Tone), Format: "pcm"}, buf); err != nil {
			return fail(502, "speech failed: "+s.publicSpeechError(ctx, "", err))
		}
		if buf.buf.Len() == 0 {
			return fail(502, "the speech server returned no audio")
		}
		return 200, "audio/pcm", map[string]string{"X-Sample-Rate": strconv.Itoa(tts.SampleRateForVoice(voice))}, buf.buf.Bytes()
	}
	return fail(404, "not found: this relay offers GET /v1/voices and POST /v1/audio/speech")
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		return 0, errors.New("the audio is too long")
	}
	return b.buf.Write(p)
}
