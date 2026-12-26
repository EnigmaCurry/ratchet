package tts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestCaramelSampleRateAndBaseURLNormalization(t *testing.T) {
	var speechHits, voicesHits, healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("/health must not send Authorization header, got %q", got)
			}
			healthHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/voices":
			if got := r.Header.Get("Authorization"); got != "Bearer caramel-secret" {
				t.Errorf("/v1/voices Authorization = %q, want Bearer caramel-secret", got)
			}
			voicesHits.Add(1)
			_, _ = w.Write([]byte(`{"voices":["female","male"]}`))
		case "/v1/audio/speech":
			if got := r.Header.Get("Authorization"); got != "Bearer caramel-secret" {
				t.Errorf("/v1/audio/speech Authorization = %q, want Bearer caramel-secret", got)
			}
			speechHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{1, 2, 3, 4})
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, base := range []string{
		srv.URL,
		srv.URL + "/",
		srv.URL + "/v1",
		srv.URL + "/v1/",
	} {
		c := NewCaramelClient(CaramelOptions{
			BaseURL: base,
			APIKey:  "Bearer caramel-secret",
		}, srv.Client())
		if !c.Enabled() {
			t.Fatalf("expected enabled client for %q", base)
		}
		if c.SampleRate() != 48000 || c.SampleRateForVoice("caramel-2-female") != 48000 {
			t.Fatalf("SampleRate = %d / %d, want 48000", c.SampleRate(), c.SampleRateForVoice("caramel-2-female"))
		}
		if err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health(%q): %v", base, err)
		}
		voices, err := c.ListVoices(context.Background())
		if err != nil {
			t.Fatalf("ListVoices(%q): %v", base, err)
		}
		if fmt.Sprint(voices) != "[caramel-2-female caramel-2-male]" {
			t.Fatalf("ListVoices(%q) = %v", base, voices)
		}
		var dst flushBuffer
		if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hello"}, &dst); err != nil {
			t.Fatalf("StreamSpeech(%q): %v", base, err)
		}
		if len(dst.Bytes()) != 4 {
			t.Fatalf("StreamSpeech(%q) bytes = %d, want 4", base, len(dst.Bytes()))
		}
	}

	if healthHits.Load() != 4 || voicesHits.Load() != 4 || speechHits.Load() != 4 {
		t.Fatalf("endpoint hits: health=%d voices=%d speech=%d, want 4 each", healthHits.Load(), voicesHits.Load(), speechHits.Load())
	}
}

func TestCaramelStreamSpeechPayloadAndVoiceAliases(t *testing.T) {
	var lastPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			t.Errorf("path = %q", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		lastPayload = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pcm48"))
	}))
	defer srv.Close()

	// Default streaming options: stream=true, gain=2.0, tone=normal, steps/best_of/seed omitted.
	c := NewCaramelClient(CaramelOptions{
		BaseURL: srv.URL,
		APIKey:  "k",
	}, srv.Client())

	aliases := []struct {
		in   string
		want string
	}{
		{"", "caramel-2-female"},
		{"default", "caramel-2-female"},
		{"female", "caramel-2-female"},
		{"caramel-2-female", "caramel-2-female"},
		{"caramel_female", "caramel-2-female"},
		{"caramel:female", "caramel-2-female"},
		{"male", "caramel-2-male"},
		{"caramel-2-male", "caramel-2-male"},
		{"caramel_male", "caramel-2-male"},
		{"caramel:male", "caramel-2-male"},
		{"caramel:custom-narrator", "custom-narrator"},
		{"caramel-2-narrator", "caramel-2-narrator"},
	}
	for _, tc := range aliases {
		var dst flushBuffer
		if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi", Voice: tc.in}, &dst); err != nil {
			t.Fatalf("StreamSpeech(%q): %v", tc.in, err)
		}
		if lastPayload["voice"] != tc.want {
			t.Fatalf("voice(%q) = %v, want %q", tc.in, lastPayload["voice"], tc.want)
		}
	}

	if lastPayload["input"] != "hi" ||
		lastPayload["tone"] != "normal" ||
		lastPayload["response_format"] != "pcm" ||
		lastPayload["stream"] != true ||
		lastPayload["gain"] != 2.0 {
		t.Fatalf("unexpected default payload: %#v", lastPayload)
	}
	for _, omitted := range []string{"steps", "best_of", "seed"} {
		if _, exists := lastPayload[omitted]; exists {
			t.Fatalf("expected %q to be omitted by default, got %#v", omitted, lastPayload)
		}
	}

	// Non-streaming with custom tone, steps, best_of, seed, and default gain=1.0.
	cNonStream := NewCaramelClient(CaramelOptions{
		BaseURL: srv.URL + "/v1",
		APIKey:  "k",
		Tone:    "happy",
		Steps:   16,
		Stream:  Bool(false),
		BestOf:  3,
		Seed:    Int(42),
	}, srv.Client())
	var dst flushBuffer
	if err := cNonStream.StreamSpeech(context.Background(), model.SpeechRequest{Text: "celebrate", Voice: "caramel-2-male"}, &dst); err != nil {
		t.Fatalf("non-stream StreamSpeech: %v", err)
	}
	if lastPayload["stream"] != false ||
		lastPayload["gain"] != 1.0 ||
		lastPayload["tone"] != "happy" ||
		lastPayload["steps"] != float64(16) ||
		lastPayload["best_of"] != float64(3) ||
		lastPayload["seed"] != float64(42) {
		t.Fatalf("unexpected non-stream payload: %#v", lastPayload)
	}

	// When stream=true, best_of must be omitted even if BestOf was set in CaramelOptions.
	cStreamIgnoreBestOf := NewCaramelClient(CaramelOptions{
		BaseURL: srv.URL,
		Stream:  Bool(true),
		BestOf:  4,
		Steps:   7,
		Gain:    2.5,
	}, srv.Client())
	if err := cStreamIgnoreBestOf.StreamSpeech(context.Background(), model.SpeechRequest{Text: "fast", Tone: "excited"}, &dst); err != nil {
		t.Fatalf("stream StreamSpeech: %v", err)
	}
	if _, exists := lastPayload["best_of"]; exists {
		t.Fatalf("best_of must not be sent when stream=true: %#v", lastPayload)
	}
	if lastPayload["steps"] != float64(7) || lastPayload["gain"] != 2.5 || lastPayload["tone"] != "excited" {
		t.Fatalf("unexpected custom stream payload: %#v", lastPayload)
	}
}

func TestCaramelChunkedStreamingFlushingAndCancellation(t *testing.T) {
	firstPassedOn := make(chan struct{})
	upstreamCanceled := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 3072))
		if fl != nil {
			fl.Flush()
		}
		select { // two that arrive together can be passed on together
		case <-firstPassedOn:
		case <-r.Context().Done():
		}
		_, _ = w.Write(make([]byte, 3072))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer srv.Close()

	c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL, APIKey: "k"}, srv.Client())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dst flushBuffer
	doneErr := make(chan error, 1)
	go func() {
		doneErr <- c.StreamSpeech(ctx, model.SpeechRequest{Text: "long speech"}, &dst)
	}()

	// Each chunk is written and then flushed, the first before there is a second.
	passedOn := func(bytes, flushes int) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); len(dst.Bytes()) < bytes || dst.FlushCount() < flushes; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d bytes and %d flushes before cancel, want %d and at least %d", len(dst.Bytes()), dst.FlushCount(), bytes, flushes)
			}
		}
		if n := len(dst.Bytes()); n != bytes {
			t.Fatalf("streamed bytes before cancel = %d, want %d", n, bytes)
		}
	}
	passedOn(3072, 1)
	first := dst.FlushCount()
	close(firstPassedOn)
	passedOn(6144, first+1)

	cancel()

	select {
	case err := <-doneErr:
		if err == nil {
			t.Fatal("expected error after context cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StreamSpeech did not abort promptly on context cancellation")
	}

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream HTTP connection was not closed promptly on context cancellation")
	}
}

func TestCaramelRetryRules(t *testing.T) {
	// 1. No retry on 400, 401, 403, 500.
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("no_retry_%d", code), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":"bad request or auth"}`))
			}))
			defer srv.Close()

			c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL, APIKey: "k"}, srv.Client())
			err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hello"}, &flushBuffer{})
			if err == nil {
				t.Fatalf("expected error on HTTP %d", code)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("HTTP %d calls = %d, want 1 (no retry)", code, got)
			}
		})
	}

	// 2. Retry on transient 503 before first byte is written.
	t.Run("retry_503_before_first_byte", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"warming model"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("recovered-48k-pcm"))
		}))
		defer srv.Close()

		c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		var dst flushBuffer
		if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "retry warm"}, &dst); err != nil {
			t.Fatalf("StreamSpeech: %v", err)
		}
		if string(dst.Bytes()) != "recovered-48k-pcm" {
			t.Fatalf("got %q, want recovered-48k-pcm", dst.Bytes())
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls = %d, want 3 (2x503 + 1x200)", got)
		}
	})

	// 3. No retry after bytes have already been written to dst (abrupt mid-stream cut).
	t.Run("no_retry_after_bytes_written", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijacker")
				return
			}
			conn, bufrw, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			// Send chunked 200 OK with one valid chunk, then close without the terminating 0-chunk!
			_, _ = bufrw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: audio/pcm\r\n\r\n6\r\nabcdef\r\n")
			_ = bufrw.Flush()
			_ = conn.Close()
		}))
		defer srv.Close()

		c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		var dst flushBuffer
		err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "cut mid stream"}, &dst)
		if err == nil {
			t.Fatal("expected error on truncated chunked stream")
		}
		if string(dst.Bytes()) != "abcdef" {
			t.Fatalf("partial bytes = %q, want abcdef", dst.Bytes())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1 (must NEVER retry after bytes written)", got)
		}
	})
}

func TestCaramelListVoicesShapesAndFallback(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "short-names-with-tones",
			body: `{"voices":["female","male"],"tones":["normal","happy","excited"]}`,
			want: []string{"caramel-2-female", "caramel-2-male"},
		},
		{
			name: "full-names",
			body: `{"voices":["caramel-2-female","caramel-2-male"]}`,
			want: []string{"caramel-2-female", "caramel-2-male"},
		},
		{
			name: "object-array-in-voices",
			body: `{"voices":[{"id":"female"},{"name":"caramel-2-male"},{"voice":"caramel-2-storyteller"}]}`,
			want: []string{"caramel-2-female", "caramel-2-male", "caramel-2-storyteller"},
		},
		{
			name: "openai-data-array",
			body: `{"data":[{"id":"male"},{"id":"female"}]}`,
			want: []string{"caramel-2-male", "caramel-2-female"},
		},
		{
			name: "bare-array",
			body: `["caramel_female","caramel:male"]`,
			want: []string{"caramel-2-female", "caramel-2-male"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/voices" {
					t.Errorf("path = %q", r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL}, srv.Client())
			got, err := c.ListVoices(context.Background())
			if err != nil {
				t.Fatalf("ListVoices: %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("voices = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("fallback-on-500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		}))
		defer srv.Close()

		c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL}, srv.Client())
		got, err := c.ListVoices(context.Background())
		if err == nil {
			t.Fatal("expected error on 500")
		}
		if fmt.Sprint(got) != "[caramel-2-female caramel-2-male]" {
			t.Fatalf("fallback voices = %v", got)
		}
	})

	t.Run("fallback-on-timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL}, srv.Client())
		got, err := c.ListVoices(ctx)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if fmt.Sprint(got) != "[caramel-2-female caramel-2-male]" {
			t.Fatalf("fallback voices = %v", got)
		}
	})
}

func TestTruncateCaramelText20k(t *testing.T) {
	// 6,000 runes exceeds Phonon's 4,000 limit but must NOT be truncated for Caramel.
	mid := strings.Repeat("hello ", 1000)
	mid = strings.TrimSpace(mid)
	if got := truncateCaramelText(mid); got != mid {
		t.Fatalf("6k text should not be truncated: len=%d, want %d", len([]rune(got)), len([]rune(mid)))
	}
	// >20,000 runes is truncated cleanly at <=20,000 runes.
	huge := strings.Repeat("Sentence here. ", 1600)
	got := truncateCaramelText(huge)
	if n := len([]rune(got)); n > 20000 || n < 19800 {
		t.Fatalf("truncated len = %d, want in [19800..20000]", n)
	}
	if !strings.HasSuffix(got, ".") {
		t.Fatalf("expected clean sentence-boundary cut, got suffix %q", got[len(got)-20:])
	}

	// Multi-byte UTF-8 runes (3-4 bytes each): truncation counts UTF-8 runes
	// (up to 20,000 runes, >50,000 bytes) without splitting any multi-byte rune.
	utf8Sentence := "日本語テスト🚀完了! "                  // 11 runes, 29 UTF-8 bytes
	hugeUTF8 := strings.Repeat(utf8Sentence, 2000) // 22,000 runes, 58,000 bytes
	gotUTF8 := truncateCaramelText(hugeUTF8)
	if !utf8.ValidString(gotUTF8) {
		t.Fatal("truncated multi-byte UTF-8 string is invalid UTF-8")
	}
	runeCount := utf8.RuneCountInString(gotUTF8)
	if runeCount > 20000 || runeCount < 19800 {
		t.Fatalf("UTF-8 truncated rune count = %d, want in [19800..20000]", runeCount)
	}
	if len(gotUTF8) <= 20000 {
		t.Fatalf("UTF-8 truncated byte len = %d; expected >20000 bytes (rune-based, not byte-based)", len(gotUTF8))
	}
	if !strings.HasSuffix(gotUTF8, "!") {
		t.Fatalf("expected sentence-boundary cut on '!', got suffix %q", gotUTF8[len(gotUTF8)-15:])
	}
}

func TestMultiClientRoutingAndOutageResilience(t *testing.T) {
	var phononVoice, caramelVoice atomic.Value
	var phononHits, caramelHits atomic.Int32

	phononSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/voices":
			_, _ = w.Write([]byte(`{"voices":["Harper","Miles"]}`))
		case "/v1/audio/speech":
			phononHits.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			phononVoice.Store(fmt.Sprint(req["voice"]))
			_, _ = w.Write([]byte("phonon-24k"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer phononSrv.Close()

	caramelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			_, _ = w.Write([]byte(`{"voices":["female","male","studio-narrator"]}`))
		case "/v1/audio/speech":
			caramelHits.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			caramelVoice.Store(fmt.Sprint(req["voice"]))
			_, _ = w.Write([]byte("caramel-48k"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer caramelSrv.Close()

	// 1. Phonon-only.
	t.Run("phonon-only", func(t *testing.T) {
		p := NewClient(phononSrv.URL+"/v1", "", "default", phononSrv.Client())
		c := NewCaramelClient(CaramelOptions{}, nil)
		mc := NewMultiClient(p, c, "default")
		if !mc.Enabled() || mc.DefaultVoice() != "default" {
			t.Fatalf("Enabled=%v DefaultVoice=%q", mc.Enabled(), mc.DefaultVoice())
		}
		if r := mc.SampleRateForVoice("Harper"); r != 24000 {
			t.Fatalf("rate = %d, want 24000", r)
		}
		var dst flushBuffer
		if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi", Voice: "Harper"}, &dst); err != nil {
			t.Fatalf("StreamSpeech: %v", err)
		}
		if string(dst.Bytes()) != "phonon-24k" {
			t.Fatalf("got %q", dst.Bytes())
		}
	})

	// 2. Caramel-only (Phonon not configured).
	t.Run("caramel-only", func(t *testing.T) {
		p := NewClient("", "", "", nil)
		c := NewCaramelClient(CaramelOptions{BaseURL: caramelSrv.URL}, caramelSrv.Client())
		mc := NewMultiClient(p, c, "default")
		if !mc.Enabled() {
			t.Fatal("expected Enabled()=true")
		}
		if got := mc.DefaultVoice(); got != "caramel-2-female" {
			t.Fatalf("DefaultVoice() = %q, want caramel-2-female", got)
		}
		voices, err := mc.ListVoices(context.Background())
		if err != nil {
			t.Fatalf("ListVoices: %v", err)
		}
		want := []string{"default", "caramel-2-female", "caramel-2-male", "caramel:studio-narrator"}
		if fmt.Sprint(voices) != fmt.Sprint(want) {
			t.Fatalf("voices = %v, want %v", voices, want)
		}
		for _, v := range []string{"", "default", "caramel-2-male"} {
			if r := mc.SampleRateForVoice(v); r != 48000 {
				t.Fatalf("SampleRateForVoice(%q) = %d, want 48000", v, r)
			}
		}
		var dst flushBuffer
		if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "standalone", Voice: "default"}, &dst); err != nil {
			t.Fatalf("StreamSpeech: %v", err)
		}
		if string(dst.Bytes()) != "caramel-48k" || caramelVoice.Load() != "caramel-2-female" {
			t.Fatalf("got %q voice=%v", dst.Bytes(), caramelVoice.Load())
		}
	})

	// 3. Both configured with default voice on Phonon.
	t.Run("both-configured-default-phonon", func(t *testing.T) {
		p := NewClient(phononSrv.URL+"/v1", "", "default", phononSrv.Client())
		c := NewCaramelClient(CaramelOptions{BaseURL: caramelSrv.URL}, caramelSrv.Client())
		mc := NewMultiClient(p, c, "default")

		voices, err := mc.ListVoices(context.Background())
		if err != nil {
			t.Fatalf("ListVoices: %v", err)
		}
		want := []string{"default", "Harper", "Miles", "caramel-2-female", "caramel-2-male", "caramel:studio-narrator"}
		if fmt.Sprint(voices) != fmt.Sprint(want) {
			t.Fatalf("combined voices = %v, want %v", voices, want)
		}

		// Phonon voices + "default" -> 24 kHz Phonon.
		for _, pv := range []string{"", "default", "Harper", "Miles"} {
			if r := mc.SampleRateForVoice(pv); r != 24000 {
				t.Fatalf("SampleRateForVoice(%q) = %d, want 24000", pv, r)
			}
			var dst flushBuffer
			if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi", Voice: pv}, &dst); err != nil {
				t.Fatalf("StreamSpeech(%q): %v", pv, err)
			}
			if string(dst.Bytes()) != "phonon-24k" {
				t.Fatalf("voice %q routed to wrong backend: %q", pv, dst.Bytes())
			}
		}

		// Caramel voices (including aliases and discovered non-prefixed voice) -> 48 kHz Caramel.
		for _, cv := range []struct {
			in   string
			wire string
		}{
			{"caramel-2-female", "caramel-2-female"},
			{"caramel-2-male", "caramel-2-male"},
			{"caramel_male", "caramel-2-male"},
			{"caramel:female", "caramel-2-female"},
			{"caramel:studio-narrator", "studio-narrator"},
			{"female", "caramel-2-female"},
			{"male", "caramel-2-male"},
		} {
			if r := mc.SampleRateForVoice(cv.in); r != 48000 {
				t.Fatalf("SampleRateForVoice(%q) = %d, want 48000", cv.in, r)
			}
			var dst flushBuffer
			if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "hi", Voice: cv.in}, &dst); err != nil {
				t.Fatalf("StreamSpeech(%q): %v", cv.in, err)
			}
			if string(dst.Bytes()) != "caramel-48k" || caramelVoice.Load() != cv.wire {
				t.Fatalf("voice %q -> body=%q wire=%v, want caramel-48k / %q", cv.in, dst.Bytes(), caramelVoice.Load(), cv.wire)
			}
		}
	})

	// 4. Edge case: RATCHET_TTS_DEFAULT_VOICE=caramel-2-female with both enabled.
	t.Run("both-configured-default-caramel", func(t *testing.T) {
		p := NewClient(phononSrv.URL+"/v1", "", "caramel-2-female", phononSrv.Client())
		c := NewCaramelClient(CaramelOptions{BaseURL: caramelSrv.URL}, caramelSrv.Client())
		mc := NewMultiClient(p, c, "caramel-2-female")

		if got := mc.DefaultVoice(); got != "caramel-2-female" {
			t.Fatalf("DefaultVoice() = %q, want caramel-2-female", got)
		}
		for _, defV := range []string{"", "default", "DEFAULT"} {
			if r := mc.SampleRateForVoice(defV); r != 48000 {
				t.Fatalf("SampleRateForVoice(%q) = %d, want 48000", defV, r)
			}
			var dst flushBuffer
			if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "default caramel", Voice: defV}, &dst); err != nil {
				t.Fatalf("StreamSpeech(%q): %v", defV, err)
			}
			if string(dst.Bytes()) != "caramel-48k" || caramelVoice.Load() != "caramel-2-female" {
				t.Fatalf("default(%q) -> %q / %v, want caramel-48k / caramel-2-female", defV, dst.Bytes(), caramelVoice.Load())
			}
		}
		// Explicit Phonon voice still routes to 24 kHz Phonon!
		if r := mc.SampleRateForVoice("Harper"); r != 24000 {
			t.Fatalf("SampleRateForVoice(Harper) = %d, want 24000", r)
		}
		var dst flushBuffer
		if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "explicit phonon", Voice: "Harper"}, &dst); err != nil {
			t.Fatalf("StreamSpeech(Harper): %v", err)
		}
		if string(dst.Bytes()) != "phonon-24k" || phononVoice.Load() != "Harper" {
			t.Fatalf("Harper -> %q / %v", dst.Bytes(), phononVoice.Load())
		}
	})

	// 5. Partial outage resilience in ListVoices: Caramel down while Phonon is up (and vice versa).
	t.Run("partial-outage-list-voices", func(t *testing.T) {
		downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("offline"))
		}))
		defer downSrv.Close()

		// Caramel offline, Phonon online -> returns Phonon's live voices + Caramel's fallback catalog.
		mcCaramelDown := NewMultiClient(
			NewClient(phononSrv.URL+"/v1", "", "default", phononSrv.Client()),
			NewCaramelClient(CaramelOptions{BaseURL: downSrv.URL}, downSrv.Client()),
			"default",
		)
		voices, _ := mcCaramelDown.ListVoices(context.Background())
		want := []string{"default", "Harper", "Miles", "caramel-2-female", "caramel-2-male"}
		if fmt.Sprint(voices) != fmt.Sprint(want) {
			t.Fatalf("caramel-down voices = %v, want %v", voices, want)
		}

		// Phonon offline, Caramel online -> returns Phonon's fallback catalog + Caramel's live voices.
		mcPhononDown := NewMultiClient(
			NewClient(downSrv.URL+"/v1", "", "default", downSrv.Client()),
			NewCaramelClient(CaramelOptions{BaseURL: caramelSrv.URL}, caramelSrv.Client()),
			"default",
		)
		voices2, _ := mcPhononDown.ListVoices(context.Background())
		if len(voices2) < len(DefaultCatalogVoices())+3 {
			t.Fatalf("phonon-down voices too short: %v", voices2)
		}
		hasNarrator := false
		for _, v := range voices2 {
			if v == "caramel:studio-narrator" {
				hasNarrator = true
			}
		}
		if !hasNarrator || voices2[0] != "default" {
			t.Fatalf("phonon-down voices missing caramel voices or default: %v", voices2)
		}
	})
}

type rateRecordingBuffer struct {
	flushBuffer
	rate int
}

func (r *rateRecordingBuffer) SetSampleRate(rate int) {
	r.rate = rate
}

func TestCaramelColdBootRoutingCollisionAndSampleRateSetter(t *testing.T) {
	var phononVoice, caramelVoice atomic.Value
	var voicesCalled atomic.Int32

	phononSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/voices":
			_, _ = w.Write([]byte(`{"voices":["Harper","Miles"]}`))
		case "/v1/audio/speech":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			phononVoice.Store(fmt.Sprint(req["voice"]))
			_, _ = w.Write([]byte("phonon-24k"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer phononSrv.Close()

	// Caramel upstream returns a colliding "Harper" voice alongside "female" and "studio-narrator".
	caramelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			voicesCalled.Add(1)
			_, _ = w.Write([]byte(`{"voices":["female","studio-narrator","Harper"]}`))
		case "/v1/audio/speech":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			caramelVoice.Store(fmt.Sprint(req["voice"]))
			_, _ = w.Write([]byte("caramel-48k"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer caramelSrv.Close()

	// Fresh cold-boot MultiClient: ListVoices has NOT been called yet!
	mc := NewMultiClient(
		NewClient(phononSrv.URL+"/v1", "", "default", phononSrv.Client()),
		NewCaramelClient(CaramelOptions{BaseURL: caramelSrv.URL}, caramelSrv.Client()),
		"default",
	)

	// 1. Cold boot BEFORE ListVoices: custom "caramel:studio-narrator", "caramel-2-female",
	// and bare "female"/"male" route deterministically to Caramel at 48000 Hz.
	for _, tc := range []struct {
		voice string
		wire  string
	}{
		{"caramel:studio-narrator", "studio-narrator"},
		{"caramel-2-female", "caramel-2-female"},
		{"female", "caramel-2-female"},
		{"male", "caramel-2-male"},
	} {
		if r := mc.SampleRateForVoice(tc.voice); r != 48000 {
			t.Fatalf("cold-boot SampleRateForVoice(%q) = %d, want 48000", tc.voice, r)
		}
		var dst rateRecordingBuffer
		if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "cold boot", Voice: tc.voice}, &dst); err != nil {
			t.Fatalf("cold-boot StreamSpeech(%q): %v", tc.voice, err)
		}
		if dst.rate != 48000 || string(dst.Bytes()) != "caramel-48k" || caramelVoice.Load() != tc.wire {
			t.Fatalf("cold-boot %q -> rate=%d body=%q wire=%v, want 48000 / caramel-48k / %q", tc.voice, dst.rate, dst.Bytes(), caramelVoice.Load(), tc.wire)
		}
	}
	if voicesCalled.Load() != 0 {
		t.Fatalf("expected cold-boot routing without calling ListVoices, got %d ListVoices calls", voicesCalled.Load())
	}

	// 2. After ListVoices runs, colliding upstream Caramel voice "Harper" becomes
	// "caramel:Harper" and MUST NOT hijack Phonon's "Harper"!
	voices, err := mc.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}
	wantVoices := []string{"default", "Harper", "Miles", "caramel-2-female", "caramel:studio-narrator", "caramel:Harper"}
	if fmt.Sprint(voices) != fmt.Sprint(wantVoices) {
		t.Fatalf("voices = %v, want %v", voices, wantVoices)
	}

	// Phonon's "Harper" stays on Phonon at 24000 Hz.
	if r := mc.SampleRateForVoice("Harper"); r != 24000 {
		t.Fatalf("SampleRateForVoice(Harper) = %d, want 24000", r)
	}
	var pDst rateRecordingBuffer
	if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "phonon harper", Voice: "Harper"}, &pDst); err != nil {
		t.Fatalf("StreamSpeech(Harper): %v", err)
	}
	if pDst.rate != 24000 || string(pDst.Bytes()) != "phonon-24k" || phononVoice.Load() != "Harper" {
		t.Fatalf("Harper hijacked: rate=%d body=%q voice=%v", pDst.rate, pDst.Bytes(), phononVoice.Load())
	}

	// "caramel:Harper" routes to Caramel at 48000 Hz and strips "caramel:" on the wire.
	if r := mc.SampleRateForVoice("caramel:Harper"); r != 48000 {
		t.Fatalf("SampleRateForVoice(caramel:Harper) = %d, want 48000", r)
	}
	var cDst rateRecordingBuffer
	if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{Text: "caramel harper", Voice: "caramel:Harper"}, &cDst); err != nil {
		t.Fatalf("StreamSpeech(caramel:Harper): %v", err)
	}
	if cDst.rate != 48000 || string(cDst.Bytes()) != "caramel-48k" || caramelVoice.Load() != "Harper" {
		t.Fatalf("caramel:Harper -> rate=%d body=%q wire=%v", cDst.rate, cDst.Bytes(), caramelVoice.Load())
	}
}

func TestCaramelRejectsEmpty200AudioStream(t *testing.T) {
	for _, bodyLen := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d_bytes", bodyLen), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				if bodyLen > 0 {
					_, _ = w.Write([]byte{0x7f})
				}
			}))
			defer srv.Close()

			c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL}, srv.Client())
			var dst flushBuffer
			err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "empty response"}, &dst)
			if err == nil || !strings.Contains(err.Error(), "empty audio stream") {
				t.Fatalf("expected empty audio stream error for %d-byte response, got %v", bodyLen, err)
			}
			if len(dst.Bytes()) != 0 {
				t.Fatalf("expected 0 bytes written to dst before 1 complete S16LE sample, got %d", len(dst.Bytes()))
			}
		})
	}

	// Two 1-byte chunks (1 complete 16-bit S16LE sample) succeed cleanly.
	t.Run("2_bytes_split_chunks", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fl, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0x12})
			if fl != nil {
				fl.Flush()
			}
			_, _ = w.Write([]byte{0x34})
		}))
		defer srv.Close()

		c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL}, srv.Client())
		var dst flushBuffer
		if err := c.StreamSpeech(context.Background(), model.SpeechRequest{Text: "one sample"}, &dst); err != nil {
			t.Fatalf("expected 2-byte PCM sample to succeed, got %v", err)
		}
		if fmt.Sprintf("%x", dst.Bytes()) != "1234" {
			t.Fatalf("got %x, want 1234", dst.Bytes())
		}
	})
}

func TestCaramelSSHURLNormalization(t *testing.T) {
	cases := []struct {
		in       string
		wantPort string
		wantRoot string
	}{
		{"ssh://mrfusion-docker-nvidia", "63983", "http://ssh-tts"},
		{"ssh://mrfusion-docker-nvidia:63983/v1/", "63983", "http://ssh-tts"},
		{"ssh://ryan@mrfusion:7000/caramel/v1", "7000", "http://ssh-tts/caramel"},
	}
	for _, tc := range cases {
		_, port, _, err := parseSSHURLDefaultPort(strings.TrimRight(tc.in, "/"), "63983")
		if err != nil {
			t.Fatalf("parseSSHURLDefaultPort(%q): %v", tc.in, err)
		}
		if port != tc.wantPort {
			t.Fatalf("port(%q) = %q, want %q", tc.in, port, tc.wantPort)
		}
		c := NewCaramelClient(CaramelOptions{BaseURL: tc.in}, nil)
		if !c.Enabled() || c.sshErr != nil {
			t.Fatalf("NewCaramelClient(%q) Enabled=%v sshErr=%v", tc.in, c.Enabled(), c.sshErr)
		}
		if c.root != tc.wantRoot {
			t.Fatalf("NewCaramelClient(%q).root = %q, want %q", tc.in, c.root, tc.wantRoot)
		}
		if c.httpc == nil || c.httpc.Transport == nil {
			t.Fatalf("NewCaramelClient(%q) missing custom SSH transport", tc.in)
		}
	}
}

func TestCaramelPerRequestToneOverrideAndPausePreservation(t *testing.T) {
	for _, valid := range []string{"normal", "thinking", "happy", "excited", "serious", "shout"} {
		if got := NormalizeCaramelTone("  " + strings.ToUpper(valid) + " "); got != valid {
			t.Fatalf("NormalizeCaramelTone(%q) = %q, want %q", valid, got, valid)
		}
	}
	for _, invalid := range []string{"", "   ", "sarcastic", "angry", "whisper"} {
		if got := NormalizeCaramelTone(invalid); got != "" {
			t.Fatalf("NormalizeCaramelTone(%q) = %q, want empty", invalid, got)
		}
	}
	for _, cv := range []string{"caramel-2-female", "caramel-2-male", "caramel_custom", "caramel:narrator", "female", "male", " CARAMEL-2-FEMALE "} {
		if !IsCaramelVoice(cv) {
			t.Fatalf("expected IsCaramelVoice(%q) = true", cv)
		}
	}
	for _, pv := range []string{"", "default", "DEFAULT", "Harper", "Miles", "morse", "chime"} {
		if IsCaramelVoice(pv) {
			t.Fatalf("expected IsCaramelVoice(%q) = false", pv)
		}
	}

	var gotPayload caramelSpeechPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pcm48"))
	}))
	defer srv.Close()

	// Configured default tone is "serious"; per-request Tone overrides it (including "normal"),
	// while blank/unknown Tone falls back to "serious", and <p:...> pauses stay intact.
	c := NewCaramelClient(CaramelOptions{BaseURL: srv.URL, Tone: "serious"}, srv.Client())
	mc := NewMultiClient(nil, c, "caramel-2-female")

	cases := []struct {
		reqTone  string
		text     string
		wantTone string
	}{
		{"happy", "Great news! <p:500> Twenty-four passed.", "happy"},
		{"NORMAL", "Back to neutral <p:200> speech.", "normal"},
		{"shout", "Heads up! <p:900> Stop now.", "shout"},
		{"", "Uses configured default.", "serious"},
		{"unknown-emotion", "Unknown falls back to configured default.", "serious"},
	}
	for _, tc := range cases {
		var dst flushBuffer
		if err := mc.StreamSpeech(context.Background(), model.SpeechRequest{
			Text:  tc.text,
			Voice: "caramel-2-female",
			Tone:  tc.reqTone,
		}, &dst); err != nil {
			t.Fatalf("StreamSpeech(tone=%q): %v", tc.reqTone, err)
		}
		if gotPayload.Tone != tc.wantTone {
			t.Fatalf("StreamSpeech(tone=%q) sent tone=%q, want %q", tc.reqTone, gotPayload.Tone, tc.wantTone)
		}
		if gotPayload.Input != tc.text {
			t.Fatalf("Caramel input altered pause hints: got %q, want %q", gotPayload.Input, tc.text)
		}
	}
}
