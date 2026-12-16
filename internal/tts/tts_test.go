package tts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestEnabledAndDefaultVoice(t *testing.T) {
	if NewClient("", "", "", nil).Enabled() {
		t.Fatal("expected disabled client with empty base URL")
	}
	if !NewClient("http://x", "", "", nil).Enabled() {
		t.Fatal("expected enabled http client")
	}
	if !NewClient("ssh://host", "", "", nil).Enabled() {
		t.Fatal("expected enabled ssh client")
	}
	if got := NewClient("http://x", "", "", nil).DefaultVoice(); got != "default" {
		t.Fatalf("DefaultVoice() = %q, want default", got)
	}
	if got := NewClient("http://x", "", " Harper ", nil).DefaultVoice(); got != "Harper" {
		t.Fatalf("DefaultVoice() = %q, want Harper", got)
	}
}

func TestListVoicesUpstreamJSONAndDedup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/voices" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sekret" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"voices": []string{"harper", "Trevor", "Harper", "Zoey"},
		})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "Bearer sekret", "", srv.Client())
	got, err := c.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}
	want := []string{"default", "harper", "Trevor", "Zoey"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("voices = %v, want %v", got, want)
	}
}

func TestListVoicesDataAndBareArray(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"data-ids", `{"data":[{"id":"Miles"},{"id":"Zoey"}]}`, []string{"default", "Miles", "Zoey"}},
		{"bare-array", `["Harper","Trevor"]`, []string{"default", "Harper", "Trevor"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "", "", srv.Client())
			got, err := c.ListVoices(context.Background())
			if err != nil {
				t.Fatalf("ListVoices: %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("voices = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestListVoicesFallbackOn503(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("still downloading checkpoint"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "", srv.Client())
	got, err := c.ListVoices(context.Background())
	if err == nil {
		t.Fatal("expected error on 503")
	}
	if !strings.Contains(err.Error(), "tts: upstream 503") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) == 0 || got[0] != "default" {
		t.Fatalf("fallback voices = %v", got)
	}
	if len(got) != len(catalogVoices) {
		t.Fatalf("fallback voices len = %d, want %d", len(got), len(catalogVoices))
	}
}

func TestListVoicesDisabledReturnsCatalog(t *testing.T) {
	c := NewClient("", "", "", nil)
	got, err := c.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}
	if len(got) != len(catalogVoices) || got[0] != "default" {
		t.Fatalf("disabled voices = %v", got)
	}
}

type flushBuffer struct {
	mu      sync.Mutex
	buf     []byte
	flushes int
}

func (f *flushBuffer) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buf = append(f.buf, p...)
	return len(p), nil
}

func (f *flushBuffer) Flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushes++
}

func (f *flushBuffer) Bytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]byte, len(f.buf))
	copy(out, f.buf)
	return out
}

func (f *flushBuffer) FlushCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushes
}

func TestStreamSpeechChunkedFlushAndPayload(t *testing.T) {
	var gotModel, gotInput, gotVoice, gotFormat string
	payload := make([]byte, 10000)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/speech" {
			t.Errorf("path = %q", r.URL.Path)
		}
		var req map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		gotModel, gotInput, gotVoice, gotFormat = req["model"], req["input"], req["voice"], req["response_format"]
		if r.Header.Get("Authorization") != "Bearer sekret" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "sekret", "Harper", srv.Client())
	var dst flushBuffer
	if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hello there", Voice: "Zoey", Format: "pcm"}, &dst); err != nil {
		t.Fatalf("StreamSpeech: %v", err)
	}
	if gotModel != "tts-1" || gotInput != "hello there" || gotVoice != "Zoey" || gotFormat != "pcm" {
		t.Fatalf("payload = model=%q input=%q voice=%q format=%q", gotModel, gotInput, gotVoice, gotFormat)
	}
	if len(dst.Bytes()) != len(payload) {
		t.Fatalf("streamed %d bytes, want %d", len(dst.Bytes()), len(payload))
	}
	if dst.FlushCount() < 2 {
		t.Fatalf("expected immediate flush per chunk, got %d flushes", dst.FlushCount())
	}
}

func TestStreamSpeechDefaultVoiceAndFormat(t *testing.T) {
	var gotVoice, gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotVoice, gotFormat = req["voice"], req["response_format"]
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("audio"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "Harper", srv.Client())
	var dst flushBuffer
	if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi"}, &dst); err != nil {
		t.Fatalf("StreamSpeech: %v", err)
	}
	if gotVoice != "Harper" || gotFormat != "pcm" {
		t.Fatalf("voice=%q format=%q, want Harper/pcm", gotVoice, gotFormat)
	}
}

func TestStreamSpeech429RetryRecovery(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"server_busy"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pcm-data"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "", srv.Client())
	var dst flushBuffer
	if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "retry me"}, &dst); err != nil {
		t.Fatalf("StreamSpeech: %v", err)
	}
	if string(dst.Bytes()) != "pcm-data" {
		t.Fatalf("streamed = %q", dst.Bytes())
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("upstream calls = %d, want 3 (2x429 + 1 success)", got)
	}
}

func TestStreamSpeechUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "", srv.Client())
	err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi"}, &flushBuffer{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "tts: upstream 502") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestStreamSpeechEmptyText(t *testing.T) {
	c := NewClient("http://x", "", "", nil)
	if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "   "}, &flushBuffer{}); err == nil || !strings.Contains(err.Error(), "empty text") {
		t.Fatalf("expected empty-text error, got %v", err)
	}
}

func TestTruncateSpeechText(t *testing.T) {
	short := "a short sentence."
	if got := truncateSpeechText(short); got != short {
		t.Fatalf("short text = %q", got)
	}
	long := strings.Repeat("word ", 900) + "END"
	got := truncateSpeechText(long)
	if len([]rune(got)) > 4000 {
		t.Fatalf("truncated text has %d runes, want <= 4000", len([]rune(got)))
	}
	if !strings.Contains(got, "word") {
		t.Fatalf("truncated text lost content: %q", got)
	}
}

func TestParseSSHURL(t *testing.T) {
	cases := []struct {
		in         string
		target     string
		remotePort string
		basePath   string
	}{
		{"ssh://mrfusion-docker-nvidia", "mrfusion-docker-nvidia", "8892", "/v1"},
		{"ssh://mrfusion-docker-nvidia:8892/v1", "mrfusion-docker-nvidia", "8892", "/v1"},
		{"ssh://ryan@mrfusion:9000", "ryan@mrfusion", "9000", "/v1"},
		{"ssh://host/", "host", "8892", "/v1"},
		{"ssh://host/custom", "host", "8892", "/custom"},
		{"ssh://user@host:123/custom/base", "user@host", "123", "/custom/base"},
	}
	for _, tc := range cases {
		target, port, base, err := parseSSHURL(tc.in)
		if err != nil {
			t.Fatalf("parseSSHURL(%q): %v", tc.in, err)
		}
		if target != tc.target || port != tc.remotePort || base != tc.basePath {
			t.Errorf("parseSSHURL(%q) = (%q,%q,%q), want (%q,%q,%q)",
				tc.in, target, port, base, tc.target, tc.remotePort, tc.basePath)
		}
	}
}

func TestSSHEndpointRewrite(t *testing.T) {
	c := NewClient("ssh://mrfusion-docker-nvidia:8892/v1", "", "", nil)
	if !c.Enabled() {
		t.Fatal("ssh client should be enabled")
	}
	if c.base != "http://ssh-tts/v1" {
		t.Fatalf("base = %q", c.base)
	}
	if c.httpc == nil || c.httpc.Transport == nil {
		t.Fatal("expected a custom ssh transport")
	}
}

func TestPhononStripsPauseMarkersAndIgnoresTone(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("phonon-pcm"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "Harper", srv.Client())
	var dst flushBuffer
	err := c.StreamSpeech(context.Background(), model.SpeechRequest{
		Text:  "<p:200> Hmm, <p:500> let me check<p:900>, twenty-four items.<P:500>Done! <p:200>",
		Voice: "Harper",
		Tone:  "happy",
	}, &dst)
	if err != nil {
		t.Fatalf("StreamSpeech: %v", err)
	}
	want := "Hmm, let me check, twenty-four items. Done!"
	if gotBody["input"] != want {
		t.Fatalf("Phonon input = %q, want %q", gotBody["input"], want)
	}
	if _, hasTone := gotBody["tone"]; hasTone {
		t.Fatalf("Phonon payload must not include tone: %#v", gotBody)
	}

	// Pronunciations must not corrupt <p:500> even if a rule targets "p".
	rules := []model.TTSPronunciationRule{
		{Term: "p", Spoken: "pee"},
		{Term: "doctl", Spoken: "Doe cuttle"},
	}
	applied := ApplyPronunciations("Run doctl <p:500> with flag p.", rules)
	if applied != "Run Doe cuttle <p:500> with flag pee." {
		t.Fatalf("ApplyPronunciations corrupted pause tag: %q", applied)
	}
}
