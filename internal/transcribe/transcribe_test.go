package transcribe

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestClientDisabled(t *testing.T) {
	c := NewClient("", "", "", "", "", nil)
	if c.Enabled() {
		t.Fatal("expected disabled client with empty base URL")
	}
	if c.Model() != defaultModel {
		t.Fatalf("Model() = %q, want default", c.Model())
	}
}

func TestModelDefaultAndCustom(t *testing.T) {
	if got := NewClient("http://x", "", "", "", "", nil).Model(); got != defaultModel {
		t.Fatalf("default model = %q", got)
	}
	if got := NewClient("http://x", "", "CohereLabs/cohere-transcribe-2.0-nano", "", "", nil).Model(); got != "CohereLabs/cohere-transcribe-2.0-nano" {
		t.Fatalf("custom model = %q", got)
	}
}

func TestTranscribeMultipartFieldsAndAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Fatalf("ParseMultipartForm: %v", err)
		}
		file, fh, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("FormFile(file): %v", err)
		}
		defer file.Close()
		audio, _ := io.ReadAll(file)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "hello world", "language": "en"})
		if fh.Filename != "clip.webm" {
			t.Errorf("filename = %q", fh.Filename)
		}
		if string(audio) != "AUDIO-BYTES" {
			t.Errorf("audio = %q", audio)
		}
		if r.FormValue("model") != "CohereLabs/cohere-transcribe-2.0" {
			t.Errorf("model = %q", r.FormValue("model"))
		}
		if r.FormValue("response_format") != "json" {
			t.Errorf("response_format = %q", r.FormValue("response_format"))
		}
		if r.FormValue("transcript_mode") != "verbatim" {
			t.Errorf("transcript_mode = %q", r.FormValue("transcript_mode"))
		}
		if r.FormValue("language") != "fr" {
			t.Errorf("language = %q", r.FormValue("language"))
		}
		if r.Header.Get("Authorization") != "Bearer sekret" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "Bearer sekret", "", "", "clean", srv.Client())
	resp, err := c.Transcribe(t.Context(), model.TranscribeRequest{
		Audio:          []byte("AUDIO-BYTES"),
		Filename:       "clip.webm",
		Language:       "fr",
		TranscriptMode: "verbatim",
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if resp.Text != "hello world" || resp.Language != "en" || resp.Model != defaultModel {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestTranscribePlainTextResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("  plain text answer  "))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "", "", "", srv.Client())
	resp, err := c.Transcribe(t.Context(), model.TranscribeRequest{Audio: []byte("x")})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if resp.Text != "plain text answer" {
		t.Fatalf("text = %q, want trimmed plain text", resp.Text)
	}
}

func TestTranscribeUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "", "", "", srv.Client())
	_, err := c.Transcribe(t.Context(), model.TranscribeRequest{Audio: []byte("x")})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "transcribe: upstream 500 Internal Server Error") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTranscribeEmptyAudio(t *testing.T) {
	c := NewClient("http://x", "", "", "", "", nil)
	if _, err := c.Transcribe(t.Context(), model.TranscribeRequest{}); err == nil || !strings.Contains(err.Error(), "empty audio") {
		t.Fatalf("expected empty-audio error, got %v", err)
	}
}

func TestParseSSHURL(t *testing.T) {
	cases := []struct {
		in         string
		target     string
		remotePort string
		basePath   string
	}{
		{"ssh://mrfusion-docker-nvidia", "mrfusion-docker-nvidia", "8091", "/v1"},
		{"ssh://mrfusion-docker-nvidia:8091/v1", "mrfusion-docker-nvidia", "8091", "/v1"},
		{"ssh://ryan@mrfusion:9000", "ryan@mrfusion", "9000", "/v1"},
		{"ssh://host/", "host", "8091", "/v1"},
		{"ssh://host/custom", "host", "8091", "/custom"},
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
	c := NewClient("ssh://mrfusion-docker-nvidia:8091/v1", "", "", "", "", nil)
	if !c.Enabled() {
		t.Fatal("ssh client should be enabled")
	}
	if c.endpoint != "http://ssh-stt/v1/audio/transcriptions" {
		t.Fatalf("endpoint = %q", c.endpoint)
	}
	if c.httpc == nil || c.httpc.Transport == nil {
		t.Fatal("expected a custom ssh transport")
	}
}
