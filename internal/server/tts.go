package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/tone"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

// ttsSummaryCacheCap bounds the in-memory spoken-summary cache.
const ttsSummaryCacheCap = 256

var (
	thinkBlockRe       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	urlRe              = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s]+`)
	mdLinkRe           = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	filePathRe         = regexp.MustCompile(`(?:^|[\s("'` + "`" + `])(?:\.{1,2}/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*|/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)+)`)
	numberedItemRe     = regexp.MustCompile(`^\d+[.)]\s`)
	inlineSpokenTermRe = regexp.MustCompile("`([A-Za-z0-9][A-Za-z0-9._+-]{0,63})`")
)

// --- summary cache ---------------------------------------------------------

// cacheTTSSummary keeps the summary of a message of pod, unless pod is locked. It looks under
// the mutex of purgePodTTSSummaries, so that a lock finds whatever was written before it.
func (s *Server) cacheTTSSummary(pod model.Pod, key, summary string) error {
	s.ttsSummaryMu.Lock()
	defer s.ttsSummaryMu.Unlock()
	if s.isPodLocked(pod) {
		return model.ErrPodLocked
	}
	if s.ttsSummaries == nil {
		s.ttsSummaries = map[string]string{}
	}
	if _, ok := s.ttsSummaries[key]; ok {
		s.ttsSummaries[key] = summary
		return nil
	}
	for len(s.ttsSummaryOrder) >= ttsSummaryCacheCap {
		oldest := s.ttsSummaryOrder[0]
		s.ttsSummaryOrder = s.ttsSummaryOrder[1:]
		delete(s.ttsSummaries, oldest)
	}
	s.ttsSummaries[key] = summary
	s.ttsSummaryOrder = append(s.ttsSummaryOrder, key)
	return nil
}

func (s *Server) cachedTTSSummary(key string) (string, bool) {
	s.ttsSummaryMu.Lock()
	defer s.ttsSummaryMu.Unlock()
	v, ok := s.ttsSummaries[key]
	return v, ok
}

func (s *Server) purgeBotTTSSummaries(botID string) {
	s.ttsSummaryMu.Lock()
	defer s.ttsSummaryMu.Unlock()
	prefix := botID + ":"
	for k := range s.ttsSummaries {
		if strings.HasPrefix(k, prefix) {
			delete(s.ttsSummaries, k)
		}
	}
	s.rebuildTTSSummaryOrderLocked()
}

func (s *Server) purgePodTTSSummaries(ctx context.Context, podID string) {
	if s.deps.Store == nil {
		return
	}
	bots, err := s.deps.Store.ListBotsByPod(ctx, podID)
	if err != nil {
		return
	}
	s.ttsSummaryMu.Lock()
	defer s.ttsSummaryMu.Unlock()
	for _, b := range bots {
		prefix := b.ID + ":"
		for k := range s.ttsSummaries {
			if strings.HasPrefix(k, prefix) {
				delete(s.ttsSummaries, k)
			}
		}
	}
	s.rebuildTTSSummaryOrderLocked()
}

func (s *Server) rebuildTTSSummaryOrderLocked() {
	order := s.ttsSummaryOrder[:0]
	seen := make(map[string]bool, len(order))
	for _, k := range s.ttsSummaryOrder {
		if _, ok := s.ttsSummaries[k]; !ok || seen[k] {
			continue
		}
		seen[k] = true
		order = append(order, k)
	}
	s.ttsSummaryOrder = order
}

// --- handlers --------------------------------------------------------------

func (s *Server) handleUpdateBotTTS(w http.ResponseWriter, r *http.Request) {
	existing, err := s.deps.Store.GetBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if existing.IsTask() {
		writeError(w, http.StatusBadRequest, "tasks inherit TTS live from their parent bot")
		return
	}
	var req model.BotTTSUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, updated, err := s.deps.Store.EditBot(r.Context(), existing.ID, func(cur model.Bot) (model.BotChange, error) {
		next := cur
		setIfGiven(&next.TTSEnabled, req.TTSEnabled)
		if req.TTSVoice != nil {
			next.TTSVoice = strings.TrimSpace(*req.TTSVoice)
			if strings.EqualFold(next.TTSVoice, "default") {
				next.TTSVoice = ""
			}
		}
		err := applyBotVoiceStyle(&next, req.TTSStyle, req.TTSStylePrompt)
		return botChange(cur, next), err
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.TTSStyle != nil || req.TTSStylePrompt != nil {
		// Cached spoken summaries were written in the previous style.
		s.purgeBotTTSSummaries(updated.ID)
	}
	s.applyBotLiveState(&updated)
	if pod, perr := s.deps.Store.GetPod(r.Context(), updated.PodID); perr == nil && s.isPodLocked(pod) {
		updated.LatestReplySeq = 0
	}
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "bot_updated", PodID: updated.PodID, BotID: updated.ID, Payload: updated})
	}
	writeJSON(w, http.StatusOK, updated)
}

// applyBotVoiceStyle validates and applies an optional voice-style change to
// bot. A nil pointer leaves that field untouched. The custom prompt is kept
// only for the "prompt" style.
func applyBotVoiceStyle(bot *model.Bot, style, prompt *string) error {
	if style != nil {
		id, ok := voicestyle.Normalize(*style)
		if !ok {
			return fmt.Errorf("unknown voice style %q", strings.TrimSpace(*style))
		}
		bot.TTSStyle = id
	}
	if prompt != nil {
		bot.TTSStylePrompt = voicestyle.NormalizePrompt(*prompt)
	}
	if bot.TTSStyle != voicestyle.Custom {
		bot.TTSStylePrompt = ""
	}
	return nil
}

// ttsStyleInfos lists the selectable voice styles for the settings UI.
func ttsStyleInfos() []model.TTSStyleInfo {
	presets := voicestyle.Presets()
	out := make([]model.TTSStyleInfo, 0, len(presets))
	for _, p := range presets {
		out = append(out, model.TTSStyleInfo{
			ID: p.ID, Label: p.Label, Description: p.Description,
			Prompt: p.Prompt, Editable: p.Editable, Renderer: p.Renderer,
		})
	}
	return out
}

// streamTone answers a speech request addressed to a reserved tone voice
// (Morse or chime) with locally synthesized PCM. It reports false, writing
// nothing, when voice is an ordinary TTS voice.
func (s *Server) streamTone(w http.ResponseWriter, voice, text string) bool {
	if !tone.IsToneVoice(voice) {
		return false
	}
	voice = strings.ToLower(strings.TrimSpace(voice))
	spoken := text
	if voice == tone.VoiceMorse {
		spoken = tone.SanitizeMorse(text)
	} else {
		spoken = tone.ClassifyChime(text)
	}
	lw := &lazyPCMResponseWriter{ResponseWriter: w, voice: voice, summary: truncateHeaderSummary(spoken), sampleRate: tone.SampleRate}
	if _, err := tone.Render(lw, voice, spoken); err != nil {
		return true // client went away mid-stream
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
	return true
}

func (s *Server) handleListTTSVoices(w http.ResponseWriter, r *http.Request) {
	enabled := s.deps.TTS != nil && s.deps.TTS.Enabled()
	defVoice := "default"
	var voices []string
	if enabled {
		defVoice = s.deps.TTS.DefaultVoice()
		v, err := s.deps.TTS.ListVoices(r.Context())
		if err != nil && s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{Level: "error", Source: "tts", Message: "TTS voice list failed", Details: err.Error()})
		}
		voices = v
	}
	if len(voices) == 0 {
		voices = tts.DefaultCatalogVoices()
	}
	writeJSON(w, http.StatusOK, model.TTSVoicesResponse{
		Enabled:      enabled,
		DefaultVoice: defVoice,
		Voices:       voices,
		Styles:       ttsStyleInfos(),
	})
}

// handleGetAccountTTSPronunciations returns the authenticated user's global TTS
// pronunciation guide. When the stored JSON is empty (never customized), the
// built-in defaults are returned with is_custom=false.
func (s *Server) handleGetAccountTTSPronunciations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	user := s.deps.UserFromContext(r.Context())
	us, err := s.deps.Store.GetUserSettings(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var raw string
	if us != nil {
		raw = us.TTSPronunciationsJSON
	}
	rules, isCustom := tts.ParsePronunciationsJSON(raw)
	writeJSON(w, http.StatusOK, model.AccountTTSPronunciationsResponse{
		User:     user,
		IsCustom: isCustom,
		Rules:    rules,
		Defaults: tts.DefaultPronunciations(),
	})
}

// handleUpdateAccountTTSPronunciations persists the user's pronunciation guide
// without clobbering their image-generation settings (or vice versa).
func (s *Server) handleUpdateAccountTTSPronunciations(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req model.AccountTTSPronunciationsUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stored := "" // the defaults
	if !req.ResetDefaults {
		normalized := tts.NormalizePronunciations(req.Rules)
		b, merr := json.Marshal(normalized)
		if merr != nil {
			writeError(w, http.StatusInternalServerError, merr.Error())
			return
		}
		stored = string(b)
	}
	if _, _, err := s.deps.Store.EditUserSettings(r.Context(), user, func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{TTSPronunciationsJSON: &stored}, nil
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}
	// The user's running Pods carry a copy for programs that speak for
	// themselves; bring it up to date without holding up the response.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		s.syncUserPodPronunciations(ctx, user)
	}()
	rules, isCustom := tts.ParsePronunciationsJSON(stored)
	writeJSON(w, http.StatusOK, model.AccountTTSPronunciationsResponse{
		User:     user,
		IsCustom: isCustom,
		Rules:    rules,
		Defaults: tts.DefaultPronunciations(),
	})
}

// resolveTTSPronunciations returns the user's effective pronunciation rules, or
// the built-in defaults when no store/user/customization is available.
func (s *Server) resolveTTSPronunciations(ctx context.Context, user string) []model.TTSPronunciationRule {
	if s.deps.Store != nil && user != "" {
		if us, err := s.deps.Store.GetUserSettings(ctx, user); err == nil && us != nil {
			rules, _ := tts.ParsePronunciationsJSON(us.TTSPronunciationsJSON)
			return rules
		}
	}
	return tts.DefaultPronunciations()
}

// lazyPCMResponseWriter defers committing the HTTP status + audio streaming
// headers until the first non-empty Write, so a TTS failure that writes zero
// bytes can still be answered with a clean JSON error status.
type lazyPCMResponseWriter struct {
	http.ResponseWriter
	voice       string
	summary     string
	sampleRate  int
	wroteHeader bool
}

// SetSampleRate updates the outgoing PCM sample-rate headers before the first
// audio byte commits WriteHeader, guaranteeing X-TTS-Sample-Rate and
// Content-Type always match the backend that actually streams the audio.
func (lw *lazyPCMResponseWriter) SetSampleRate(rate int) {
	if !lw.wroteHeader && rate > 0 {
		lw.sampleRate = rate
	}
}

func (lw *lazyPCMResponseWriter) setHeaders() {
	rate := lw.sampleRate
	if rate <= 0 {
		rate = 24000
	}
	h := lw.ResponseWriter.Header()
	h.Set("Content-Type", fmt.Sprintf("audio/pcm; rate=%d; encoding=signed-integer; bits=16; channels=1", rate))
	h.Set("X-TTS-Sample-Rate", strconv.Itoa(rate))
	h.Set("X-TTS-Voice", lw.voice)
	if lw.summary != "" {
		h.Set("X-TTS-Summary", url.PathEscape(lw.summary))
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Accel-Buffering", "no")
}

func (lw *lazyPCMResponseWriter) WriteHeader(status int) {
	if lw.wroteHeader {
		return
	}
	lw.wroteHeader = true
	lw.setHeaders()
	lw.ResponseWriter.WriteHeader(status)
}

func (lw *lazyPCMResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
	return lw.ResponseWriter.Write(p)
}

func (lw *lazyPCMResponseWriter) Flush() {
	if f, ok := lw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func capSpeechRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return tts.StripTrailingPartialPauseMarker(string(r[:max]))
	}
	return s
}

func (s *Server) handleTTSSpeak(w http.ResponseWriter, r *http.Request) {
	var req model.SpeechRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Text = capSpeechRunes(req.Text, 1000)
	if req.Text == "" || strings.TrimSpace(tts.StripPauseMarkers(req.Text)) == "" {
		writeError(w, http.StatusBadRequest, "text cannot be empty")
		return
	}
	req.Tone = tts.NormalizeCaramelTone(req.Tone)
	// Morse and chime cues are synthesized here, not by the TTS backend.
	if s.streamTone(w, req.Voice, tts.StripPauseMarkers(req.Text)) {
		return
	}
	if s.deps.TTS == nil || !s.deps.TTS.Enabled() {
		writeError(w, http.StatusServiceUnavailable, "text-to-speech is not configured (set RATCHET_TTS_BASE_URL or RATCHET_CARAMEL_BASE_URL)")
		return
	}
	if !req.SkipPronunciations {
		rules := s.resolveTTSPronunciations(r.Context(), s.deps.UserFromContext(r.Context()))
		req.Text = capSpeechRunes(tts.ApplyPronunciations(req.Text, rules), 1000)
		if req.Text == "" || strings.TrimSpace(tts.StripPauseMarkers(req.Text)) == "" {
			writeError(w, http.StatusBadRequest, "text cannot be empty")
			return
		}
	}
	req.Voice = strings.TrimSpace(req.Voice)
	if req.Voice == "" || strings.EqualFold(req.Voice, "default") {
		req.Voice = s.deps.TTS.DefaultVoice()
	}

	lw := &lazyPCMResponseWriter{ResponseWriter: w, voice: req.Voice, sampleRate: s.deps.TTS.SampleRateForVoice(req.Voice)}
	if err := s.deps.TTS.StreamSpeech(r.Context(), req, lw); err != nil {
		if !lw.wroteHeader {
			if s.deps.Logs != nil {
				s.deps.Logs.Record(model.LogEntry{Level: "error", Source: "tts", Message: "TTS synthesis failed", Details: err.Error()})
			}
			writeError(w, ttsErrorStatus(err), s.publicSpeechError(r.Context(), s.deps.UserFromContext(r.Context()), err))
			return
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{Level: "error", Source: "tts", Message: "TTS synthesis failed mid-stream", Details: err.Error()})
		}
		return
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
}

func (s *Server) handleListBotSpeech(w http.ResponseWriter, r *http.Request) {
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	var beforeID int64
	if v := r.URL.Query().Get("before_id"); v != "" {
		beforeID, _ = strconv.ParseInt(v, 10, 64)
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	events, err := s.deps.Store.ListSpeechEvents(r.Context(), bot.ID, beforeID, limit+1)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	hasMore := false
	if len(events) > limit {
		hasMore = true
		events = events[1:]
	}
	if events == nil {
		events = []model.SpeechEvent{}
	}
	writeJSON(w, http.StatusOK, model.SpeechHistoryResponse{Events: events, HasMore: hasMore})
}

func (s *Server) handleSpeakBotMessage(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	effBot := s.effectiveBotForRequest(r.Context(), bot)
	style := voicestyle.Resolve(effBot.TTSStyle, effBot.TTSStylePrompt)
	if style.Renderer == voicestyle.RendererTTS && (s.deps.TTS == nil || !s.deps.TTS.Enabled()) {
		writeError(w, http.StatusServiceUnavailable, "text-to-speech is not configured (set RATCHET_TTS_BASE_URL or RATCHET_CARAMEL_BASE_URL)")
		return
	}
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq <= 0 {
		writeError(w, http.StatusBadRequest, "invalid message seq")
		return
	}
	var req model.MessageSpeechRequest
	if derr := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); derr != nil && derr != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	msgs, err := s.deps.Store.ListMessagesRange(r.Context(), bot.ID, seq, 1)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(msgs) == 0 || msgs[0].Seq != seq {
		writeError(w, http.StatusNotFound, "message not found")
		return
	}
	msg := msgs[0]
	if strings.TrimSpace(msg.Content) == "" {
		writeError(w, http.StatusBadRequest, "message content is empty")
		return
	}

	// The verbose style reads the message itself; every other style speaks a
	// summary written in that style.
	var chunks []string
	if style.ReadAloud {
		chunks = voicestyle.ReadAloudChunks(thinkBlockRe.ReplaceAllString(msg.Content, " "))
	} else {
		summary, err := s.summarizeMessageForSpeech(r.Context(), pod, effBot, style, msg)
		if err != nil {
			s.writeOperationError(w, r, "tts", err)
			return
		}
		chunks = []string{summary}
	}
	if len(chunks) == 0 {
		writeError(w, http.StatusBadRequest, "message has nothing to speak")
		return
	}
	caption := truncateHeaderSummary(strings.Join(chunks, " "))

	if style.Renderer != voicestyle.RendererTTS {
		s.streamTone(w, style.Voice(""), chunks[0])
		return
	}

	voice := strings.TrimSpace(req.Voice)
	if voice == "" || tone.IsToneVoice(voice) {
		voice = strings.TrimSpace(effBot.TTSVoice)
	}
	if voice == "" || strings.EqualFold(voice, "default") {
		voice = s.deps.TTS.DefaultVoice()
	}
	if voice == "" {
		voice = "default"
	}

	rules := s.resolveTTSPronunciations(r.Context(), s.deps.UserFromContext(r.Context()))
	lw := &lazyPCMResponseWriter{ResponseWriter: w, voice: voice, summary: caption, sampleRate: s.deps.TTS.SampleRateForVoice(voice)}
	// Chunks are synthesized one after another into the same PCM stream.
	for _, chunk := range chunks {
		spokenText := capRunes(strings.TrimSpace(tts.ApplyPronunciations(chunk, rules)), 1000)
		if spokenText == "" {
			spokenText = chunk
		}
		if err := s.deps.TTS.StreamSpeech(r.Context(), model.SpeechRequest{Text: spokenText, Voice: voice, Format: "pcm"}, lw); err != nil {
			if !lw.wroteHeader {
				if s.deps.Logs != nil {
					s.deps.Logs.Record(model.LogEntry{Level: "error", Source: "tts", Message: "TTS synthesis failed", Details: err.Error()})
				}
				writeError(w, ttsErrorStatus(err), s.publicSpeechError(r.Context(), s.deps.UserFromContext(r.Context()), err))
			}
			return
		}
		if s.isPodLocked(pod) {
			return
		}
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
}

// publicSpeechError is the text of err, of the speech servers, for user (see publicError).
func (s *Server) publicSpeechError(ctx context.Context, user string, err error) string {
	return s.publicError(ctx, user, err, s.deps.Cfg.TTSBaseURL, s.deps.Cfg.CaramelBaseURL).Error()
}

// ttsErrorStatus maps a synthesis failure to 503 when the backend is busy or
// unconfigured, and 502 otherwise.
func ttsErrorStatus(err error) int {
	if err == nil {
		return http.StatusBadGateway
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "not configured") || strings.Contains(low, "busy") || strings.Contains(low, "429") || strings.Contains(low, "too many") {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// --- spoken summary generation ---------------------------------------------

func (s *Server) summarizeMessageForSpeech(ctx context.Context, pod model.Pod, bot model.Bot, style voicestyle.Style, msg model.Message) (string, error) {
	// The quiet style only decides when the bot speaks unprompted; an explicit
	// request to hear a message gets the default summary.
	if style.ExplicitOnly {
		style = voicestyle.Resolve(voicestyle.Default, "")
	}
	key := bot.ID + ":" + strconv.FormatInt(msg.Seq, 10)

	// Consult the RAM cache only while the pod is unlocked.
	if !s.isPodLocked(pod) {
		if cached, ok := s.cachedTTSSummary(key); ok {
			return cached, nil
		}
	}

	// Fast path: already-concise plain spoken text needs no LLM round-trip.
	if isAlreadyConciseSpokenTextMax(msg.Content, style.VerbatimRunes) {
		if cleaned := cleanConciseSpokenText(msg.Content); cleaned != "" {
			return cleaned, nil
		}
	}

	var summary string
	if s.deps.LLM != nil {
		condensed := condenseForSpeechPrompt(msg.Content)
		llmCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		effBot := s.effectiveBotForRequest(llmCtx, bot)
		target, rerr := s.resolveBotModel(llmCtx, pod, effBot, "chat")
		if rerr == nil {
			ownerID := strings.TrimSpace(pod.OwnerUserID)
			if ownerID == "" {
				ownerID = strings.TrimSpace(pod.CreatedBy)
			}
			if ownerID == "" && s.deps.UserFromContext != nil {
				ownerID = strings.TrimSpace(s.deps.UserFromContext(ctx))
			}
			reqModel := effBot.Model
			if target != nil && target.ModelID != "" {
				reqModel = target.ModelID
			}
			usageBotID, usageTaskID := model.BotUsageIDs(effBot)
			resp, lerr := s.deps.LLM.CompleteStream(llmCtx, model.ChatRequest{
				Priority:        model.PriorityUI,
				UserID:          ownerID,
				BotID:           usageBotID,
				TaskID:          usageTaskID,
				Purpose:         model.UsagePurposeTTSText,
				Model:           reqModel,
				Target:          target,
				ReasoningEffort: "low",
				MaxTokens:       1024,
				Tools:           nil,
				Messages: []model.ChatMessage{
					{Role: "system", Content: style.SummarizerSystemPrompt()},
					{Role: "user", Content: "Assistant reply to summarize aloud:\n\n" + condensed},
				},
			}, func(model.StreamDelta) {})
			if lerr == nil {
				summary = cleanSpokenSummaryLimits(resp.Content, style.MaxSentences, style.MaxRunes)
			}
		}
		cancel()
	}

	if summary == "" {
		summary = extractFallbackSpokenSummary(msg.Content, style.MaxSentences, style.MaxRunes)
	}
	if finalized := style.Finalize(summary); finalized != "" {
		summary = finalized
	}

	// If the pod locked mid-flight, do not cache or stream anything.
	if err := s.cacheTTSSummary(pod, key, summary); err != nil {
		return "", err
	}
	return summary, nil
}

// isAlreadyConciseSpokenText reports whether text is already short, plain prose
// that can be spoken verbatim without an LLM summarization pass.
func isAlreadyConciseSpokenText(text string) bool {
	return isAlreadyConciseSpokenTextMax(text, 320)
}

// isAlreadyConciseSpokenTextMax is isAlreadyConciseSpokenText with a voice
// style's verbatim threshold (0 = never verbatim).
func isAlreadyConciseSpokenTextMax(text string, maxRunes int) bool {
	text = strings.TrimSpace(thinkBlockRe.ReplaceAllString(text, " "))
	if maxRunes <= 0 || text == "" || len([]rune(text)) > maxRunes {
		return false
	}
	if strings.Contains(text, "```") || strings.Contains(text, "~~~") || strings.Contains(text, "|") || strings.Contains(text, "`") || strings.Contains(text, "](") {
		return false
	}
	if urlRe.MatchString(text) || filePathRe.MatchString(text) {
		return false
	}
	nonEmpty := 0
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		nonEmpty++
		if nonEmpty > 6 {
			return false
		}
		if strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "##") || strings.HasPrefix(t, ">") ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") ||
			strings.HasPrefix(t, "+ ") {
			return false
		}
		if numberedItemRe.MatchString(t) {
			return false
		}
	}
	return nonEmpty > 0
}

// cleanConciseSpokenText prepares an already-concise plain-spoken reply for
// verbatim playback: strips think blocks and lightweight inline emphasis,
// collapses whitespace, and preserves all sentences up to 320 runes.
func cleanConciseSpokenText(raw string) string {
	s := thinkBlockRe.ReplaceAllString(raw, " ")
	s = strings.NewReplacer(
		"**", "",
		"__", "",
		"~~", "",
		"*", "",
	).Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	return capRunes(s, 320)
}

// cleanSpokenSummary strips think blocks, markdown formatting, code, tables,
// URLs and file paths, then collapses whitespace and caps to 2 sentences / 320
// characters.
func cleanSpokenSummary(raw string) string {
	return cleanSpokenSummaryLimits(raw, 2, 320)
}

// cleanSpokenSummaryLimits is cleanSpokenSummary with a voice style's budget
// (maxSentences 0 = no sentence cap; maxRunes 0 = 320).
func cleanSpokenSummaryLimits(raw string, maxSentences, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 320
	}
	s := thinkBlockRe.ReplaceAllString(raw, " ")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = urlRe.ReplaceAllString(s, " ")
	s = filePathRe.ReplaceAllString(s, " ")

	lines := strings.Split(s, "\n")
	var out []string
	inFence := false
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(trimmed, "|") {
			continue
		}
		trimmed = strings.TrimPrefix(trimmed, ">")
		trimmed = strings.TrimLeft(trimmed, "#")
		trimmed = trimListMarker(trimmed)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	s = strings.Join(out, " ")

	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = inlineSpokenTermRe.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "*", "")

	s = strings.Join(strings.Fields(s), " ")
	if maxSentences > 0 {
		s = capSentences(s, maxSentences)
	}
	return capRunes(s, maxRunes)
}

// condenseForSpeechPrompt reduces a large reply into the head + tail needed for
// a compact summarization prompt.
func condenseForSpeechPrompt(content string) string {
	s := stripFencedBlocksToMarker(content)
	s = collapseTablesToMarker(s)
	s = strings.TrimSpace(s)
	const head = 2800
	const tail = 1000
	r := []rune(s)
	if len(r) <= head+tail {
		return s
	}
	return string(r[:head]) + "\n…\n" + string(r[len(r)-tail:])
}

func stripFencedBlocksToMarker(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	inFence := false
	fence := ""
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				inFence = true
				fence = trimmed[:3]
				out = append(out, "[code block]")
				continue
			}
			out = append(out, l)
			continue
		}
		if strings.HasPrefix(trimmed, fence) {
			inFence = false
		}
	}
	return strings.Join(out, "\n")
}

func collapseTablesToMarker(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
			out = append(out, "[table]")
			for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "|") {
				i++
			}
			continue
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

// extractFallbackSpokenSummary deterministically turns a reply into 1-2 spoken
// sentences without an LLM.
func extractFallbackSpokenSummary(content string, maxSentences, maxRunes int) string {
	s := stripFencedBlocksToMarker(content)
	s = collapseTablesToMarker(s)
	s = strings.ReplaceAll(s, "[code block]", " ")
	s = strings.ReplaceAll(s, "[table]", " ")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = urlRe.ReplaceAllString(s, " ")
	s = filePathRe.ReplaceAllString(s, " ")

	var prose []string
	for _, l := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "|") {
			continue
		}
		trimmed = strings.TrimPrefix(trimmed, ">")
		trimmed = strings.TrimLeft(trimmed, "#")
		trimmed = trimListMarker(trimmed)
		if trimmed == "" {
			continue
		}
		prose = append(prose, trimmed)
	}
	joined := cleanSpokenSummaryLimits(strings.Join(prose, " "), maxSentences, maxRunes)
	if joined == "" {
		return "I finished the response."
	}
	return joined
}

func trimListMarker(s string) string {
	for _, p := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	if len(s) >= 3 && s[0] >= '0' && s[0] <= '9' {
		if i := strings.Index(s, ". "); i > 0 && i <= 3 {
			return strings.TrimSpace(s[i+2:])
		}
	}
	return s
}

func capSentences(s string, n int) string {
	runes := []rune(s)
	var out []rune
	count := 0
	for i := 0; i < len(runes); i++ {
		out = append(out, runes[i])
		if runes[i] == '.' || runes[i] == '!' || runes[i] == '?' {
			if i+1 >= len(runes) || runes[i+1] == ' ' {
				count++
				if count >= n {
					break
				}
			}
		}
	}
	return strings.TrimSpace(string(out))
}

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n]))
}

func truncateHeaderSummary(s string) string {
	return capRunes(s, 900)
}
