package model

import (
	"context"
	"io"
)

// WebSearcher queries SearXNG when configured.
type WebSearcher interface {
	Enabled() bool
	Search(ctx context.Context, query, categories, timeRange string, limit int) ([]SearchResult, error)
}

// WebFetcher fetches HTTP(S) URLs and extracts Markdown/text/raw content.
type WebFetcher interface {
	Fetch(ctx context.Context, rawURL, format string, maxChars, offset int) (FetchResult, error)
}

// Transcriber forwards recorded user voice clips to a server-side speech-to-text
// backend (CohereLabs/cohere-transcribe-2.0 via /v1/audio/transcriptions).
type Transcriber interface {
	Enabled() bool
	Model() string
	Transcribe(ctx context.Context, req TranscribeRequest) (TranscribeResponse, error)
}

// Synthesizer streams server-side text-to-speech audio (Gradium Phonon /
// ptts-openai-server via /v1/audio/speech) into an io.Writer.
type Synthesizer interface {
	Enabled() bool
	DefaultVoice() string
	ListVoices(ctx context.Context) ([]string, error)
	StreamSpeech(ctx context.Context, req SpeechRequest, dst io.Writer) error
}

// SkillManager discovers layered SKILL.md files and manages Git skill repositories.
type SkillManager interface {
	ResolveForBot(ctx context.Context, pod Pod, bot Bot) ([]SkillMeta, error)
	ListAll(ctx context.Context, pod *Pod, bot *Bot) ([]SkillMeta, error)
	FormatSkillsIndex(skills []SkillMeta) string
	InstallFromGit(ctx context.Context, req InstallSkillRequest, pod *Pod) (SkillSource, error)
	UpdateSource(ctx context.Context, sourceID string) (SkillSource, error)
	RemoveSource(ctx context.Context, sourceID string) error
}

// PodKeyring exposes non-mutating read access to a Pod's in-memory 32-byte DEK.
// PeekPodDEK must NOT refresh the keyring's inactivity auto-lock window, so it
// is safe for background schedule polling and passive reads. The returned DEK is
// a fresh copy the caller owns and must zero after use.
type PodKeyring interface {
	PeekPodDEK(podID string) ([]byte, bool)
}

// BlobSpiller implements Tier 1 Pod-scoped >12 KB output spilling and ACL-checked reads.
type BlobSpiller interface {
	MaybeSpill(podID, output string) (inlineText string, blobID string, err error)
	ReadBlob(podID, blobID string, startLine, endLine int) (string, error)
}

// ContextCompactor implements Tier 2 75% -> 35% watermark compaction and KV-stable prompt assembly.
type ContextCompactor interface {
	EstimateTokens(text string) int
	ShouldCompact(bot Bot, checkpoint *Checkpoint, recent []Message, systemPrefix string) bool
	Compact(ctx context.Context, pod Pod, bot Bot, systemPrefix string) (*Checkpoint, error)
	CompactNow(ctx context.Context, pod Pod, bot Bot, systemPrefix string) (*Checkpoint, error)
	BuildPromptMessages(systemPrefix string, checkpoint *Checkpoint, recent []Message) []ChatMessage
}

// EventBroadcaster publishes live SSE events to connected UI subscribers.
type EventBroadcaster interface {
	Publish(ev SSEEvent)
	Subscribe() (ch <-chan SSEEvent, unsubscribe func())
}

// LogEntry represents an operational or error log surfaced in the Web UI.
type LogEntry struct {
	ID      int64  `json:"id"`
	Time    string `json:"time"`
	Level   string `json:"level"`  // error | warn | info
	Source  string `json:"source"` // llm | sandbox | actor | tool | compaction | webhook
	PodID   string `json:"pod_id,omitempty"`
	PodSlug string `json:"pod_slug,omitempty"`
	BotID   string `json:"bot_id,omitempty"`
	BotName string `json:"bot_name,omitempty"`
	Message string `json:"message"`
	Details string `json:"details,omitempty"`
}

// LogStore records and queries Control Plane operational/error logs.
type LogStore interface {
	Record(entry LogEntry) LogEntry
	List() []LogEntry
	Clear()
}
