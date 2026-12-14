package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestBotVoiceStyleAPI(t *testing.T) {
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, _ := newTTSStoreServer(t, ft, nil)
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "styles", DisplayName: "Styles"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ops", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	post := func(path, body string) (int, model.Bot) {
		t.Helper()
		rec := doReq(t, srv, http.MethodPost, path, body, authHdr)
		var b model.Bot
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		return rec.Code, b
	}
	ttsPath := "/api/bots/" + bot.ID + "/tts"

	// The style list is served alongside the voice catalog.
	rec := doReq(t, srv, http.MethodGet, "/api/tts/voices", "", authHdr)
	var voices model.TTSVoicesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &voices); err != nil {
		t.Fatalf("decode voices: %v", err)
	}
	ids := map[string]model.TTSStyleInfo{}
	for _, s := range voices.Styles {
		ids[s.ID] = s
	}
	for _, want := range []string{"default", "terse", "chatty", "verbose", "radio", "next", "heckler", "haiku", "quiet", "morse", "chime", "prompt"} {
		if _, ok := ids[want]; !ok {
			t.Errorf("style %q missing from /api/tts/voices", want)
		}
	}
	if ids["morse"].Renderer != "morse" || ids["morse"].Editable || !ids["terse"].Editable || ids["terse"].Prompt == "" {
		t.Fatalf("unexpected style metadata: morse=%+v terse=%+v", ids["morse"], ids["terse"])
	}

	// Unknown styles are rejected.
	if code, _ := post(ttsPath, `{"tts_style":"shouty"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown style expected 400, got %d", code)
	}
	// A custom prompt is stored with the "prompt" style...
	code, b := post(ttsPath, `{"tts_style":"prompt","tts_style_prompt":"  Speak like a pirate.  "}`)
	if code != http.StatusOK || b.TTSStyle != "prompt" || b.TTSStylePrompt != "Speak like a pirate." {
		t.Fatalf("custom style: %d %+v", code, b)
	}
	// ...and dropped when a preset is chosen, so presets never inherit it.
	code, b = post(ttsPath, `{"tts_style":"morse"}`)
	if code != http.StatusOK || b.TTSStyle != "morse" || b.TTSStylePrompt != "" {
		t.Fatalf("morse style: %d %+v", code, b)
	}
	// A partial PUT that omits the style keeps it; "default" stores as "".
	rec = doReq(t, srv, http.MethodPut, "/api/bots/"+bot.ID, `{"temperature":0.5}`, authHdr)
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if rec.Code != http.StatusOK || b.TTSStyle != "morse" {
		t.Fatalf("partial PUT lost the style: %d %+v", rec.Code, b)
	}
	rec = doReq(t, srv, http.MethodPut, "/api/bots/"+bot.ID, `{"tts_style":"default"}`, authHdr)
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if rec.Code != http.StatusOK || b.TTSStyle != "" {
		t.Fatalf("PUT default style: %d %+v", rec.Code, b)
	}
}

func TestMorseAndChimeAreSynthesizedLocally(t *testing.T) {
	// TTS is not configured at all: tone voices must still produce audio.
	srv, st, _ := newTTSStoreServer(t, nil, nil)
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	rec := doReq(t, srv, http.MethodPost, "/api/tts/speak", `{"text":"Build ok, 2 skipped.","voice":"morse"}`, authHdr)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Body.Len()%2 != 0 {
		t.Fatalf("morse speak: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("X-TTS-Voice"); got != "morse" {
		t.Fatalf("X-TTS-Voice = %q", got)
	}
	if got, _ := url.PathUnescape(rec.Header().Get("X-TTS-Summary")); got != "BUILD OK 2 SKIPPED" {
		t.Fatalf("X-TTS-Summary = %q", got)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "audio/pcm") {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	morseLen := rec.Body.Len()

	rec = doReq(t, srv, http.MethodPost, "/api/tts/speak", `{"text":"FAIL","voice":"chime"}`, authHdr)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Body.Len() >= morseLen {
		t.Fatalf("chime speak: %d, %d bytes (morse was %d)", rec.Code, rec.Body.Len(), morseLen)
	}

	// An ordinary voice still needs the TTS backend.
	rec = doReq(t, srv, http.MethodPost, "/api/tts/speak", `{"text":"hello","voice":"Harper"}`, authHdr)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("speech without TTS expected 503, got %d", rec.Code)
	}

	// The per-message speak button follows the bot's style.
	ctx := context.Background()
	pod, _ := st.CreatePod(ctx, model.Pod{Slug: "morse", DisplayName: "Morse"})
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "key", TTSStyle: "morse", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	msg, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: "# Result\n\nThe build passed and `main` is green."})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	rec = doReq(t, srv, http.MethodPost, "/api/bots/"+bot.ID+"/messages/"+strconv.FormatInt(msg.Seq, 10)+"/speech", `{"voice":"Harper"}`, authHdr)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Header().Get("X-TTS-Voice") != "morse" {
		t.Fatalf("morse message speech: %d, %d bytes, voice %q: %s", rec.Code, rec.Body.Len(), rec.Header().Get("X-TTS-Voice"), rec.Body.String())
	}
	if got, _ := url.PathUnescape(rec.Header().Get("X-TTS-Summary")); got == "" || got != strings.ToUpper(got) || len(got) > 60 {
		t.Fatalf("morse message summary = %q", got)
	}
}

func TestVerboseMessageSpeechReadsWholeMessage(t *testing.T) {
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, _ := newTTSStoreServer(t, ft, nil)
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	ctx := context.Background()
	pod, _ := st.CreatePod(ctx, model.Pod{Slug: "verbose", DisplayName: "Verbose"})
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "reader", TTSStyle: "verbose", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	para := strings.Repeat("This sentence is exactly forty runes long. ", 12)
	msg, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: "# Report\n\n" + para + "\n\n" + para + "\n\n```sh\nmake\n```\n"})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	rec := doReq(t, srv, http.MethodPost, "/api/bots/"+bot.ID+"/messages/"+strconv.FormatInt(msg.Seq, 10)+"/speech", "", authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("verbose message speech: %d %s", rec.Code, rec.Body.String())
	}
	// More than a thousand runes of prose: several TTS requests, one PCM stream.
	if ft.speakCalls < 2 || rec.Body.String() != strings.Repeat("PCM-BYTES", ft.speakCalls) {
		t.Fatalf("expected chunked synthesis into one stream: calls=%d body=%d bytes", ft.speakCalls, rec.Body.Len())
	}
	if !strings.HasSuffix(ft.lastReq.Text, "Code block.") {
		t.Fatalf("last chunk = %q", ft.lastReq.Text)
	}
}
