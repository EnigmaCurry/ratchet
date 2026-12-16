package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type speechTestTTS struct{ fail bool }

func (speechTestTTS) Enabled() bool                 { return true }
func (speechTestTTS) DefaultVoice() string          { return "Harper" }
func (speechTestTTS) SampleRateForVoice(string) int { return 24000 }
func (speechTestTTS) ListVoices(context.Context) ([]string, error) {
	return []string{"Harper", "Milo"}, nil
}
func (t speechTestTTS) StreamSpeech(_ context.Context, req model.SpeechRequest, dst io.Writer) error {
	if t.fail {
		return errors.New("upstream is down")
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
	down := &Server{deps: Deps{TTS: speechTestTTS{fail: true}}}
	if status, _, _, out := down.podSpeechRespond(ctx, "POST", "/v1/audio/speech", []byte(`{"input":"Hi"}`)); status != 502 || !strings.Contains(string(out), "upstream is down") {
		t.Fatalf("failure = %d %s", status, out)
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
	var stderr bytes.Buffer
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
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the relay did not exit when its input closed")
	}
	if err := <-served; err != nil {
		t.Fatalf("servePodSpeech: %v", err)
	}
	if _, err := os.Stat(info); !os.IsNotExist(err) {
		t.Fatalf("the relay left %s behind", info)
	}
}
