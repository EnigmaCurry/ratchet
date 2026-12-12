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

// ImageGenRequest configures a single OpenAI-compatible image generation or edit.
type ImageGenRequest struct {
	BaseURL        string // optional override from UserSettings
	APIKey         string // optional override from UserSettings
	Model          string // optional override from UserSettings
	Prompt         string
	Size           string // e.g. "1024x1024" (default), "1536x1024", "1024x1536"
	Quality        string // optional: "auto", "low", "medium", "high"
	ReferenceImage []byte // optional PNG/JPEG/WebP bytes; when non-empty uses /images/edits multipart
	ReferenceName  string // filename for multipart (default "template.png")
	ReferenceMIME  string // MIME for multipart (default "image/png")
}

// ImageGenResult carries a generated/edited image's raw bytes and metadata.
type ImageGenResult struct {
	Data          []byte // raw PNG/WebP/JPEG bytes
	MIME          string // detected MIME (e.g. "image/png")
	RevisedPrompt string
	Model         string
}

// ImageGenerator generates and edits images through an OpenAI-compatible backend.
type ImageGenerator interface {
	Generate(ctx context.Context, req ImageGenRequest) (ImageGenResult, error)
	ListModels(ctx context.Context, baseURL, apiKey string) ([]string, string, error)
}

// GoldeneyeUVPrompt wraps a character-appearance prompt with the canonical
// GOLDENEYE_UV_V1 unfolded face-pelt UV-atlas contract (exact top-left normalized
// mesh UV bounds from web/goldeneye.js) so an image model produces a flat 2D
// skin texture rather than a 3D portrait or character sheet.
func GoldeneyeUVPrompt(prompt string) string {
	const spec = `The output MUST be a flat unfolded 2D UV texture atlas (1024x1024 pixels, GOLDENEYE_UV_V1 continuous pelt layout, origin top-left: u in [0,1] left-to-right, v in [0,1] top-to-bottom), NOT a 3D perspective portrait or multi-view character sheet. If a reference UV template image is supplied, preserve its exact facial feature placement and unfolded pelt layout while repainting the character identity. Lay out the diffuse albedo skin/hair texture at these exact UV coordinates:
- Outer pelt bounds: u = 0.075..0.925, v = 0.105..0.915 (extend base skin/hair color cleanly past the outer perimeter; primary vertical rear wrap seam at u = 0.075 <-> 0.925).
- SCALP & hair crown band across the top (u = 0.085..0.915, v = 0.105..0.325; frontal hairline around v ≈ 0.250).
- FRONT face centered (u = 0.300..0.700, v = 0.255..0.805): forehead (v = 0.255..0.365), left eyebrow (u = 0.328..0.444, v = 0.346..0.392), right eyebrow (u = 0.556..0.672, v = 0.346..0.392), left eye socket opening (u = 0.340..0.444, v = 0.420..0.470), right eye socket opening (u = 0.556..0.660, v = 0.420..0.470), nose bridge & tip (u = 0.442..0.558, v = 0.365..0.610, tip at [0.500, 0.558]), closed neutral relaxed lips (u = 0.408..0.592, upper lip v = 0.645..0.680, closed lip parting line at v = 0.680, lower lip v = 0.680..0.715), chin & jaw (u = 0.285..0.715, v = 0.680..0.805).
- LEFT PROFILE cheek/temple/occiput (u = 0.075..0.300, v = 0.280..0.785; left ear at u = 0.155..0.255, v = 0.388..0.575) and RIGHT PROFILE (u = 0.700..0.925, v = 0.280..0.785; right ear at u = 0.745..0.845, v = 0.388..0.575).
- NECK collar band below (u = 0.090..0.910, v = 0.785..0.915).
Use neutral, even diffuse albedo lighting with NO harsh directional shadows or specular highlights; keep the mouth relaxed and closed along v = 0.680; and maintain seamless color continuity across the rear seam (u = 0.075 and u = 0.925).`
	return spec + "\n\nCharacter appearance to paint: " + prompt
}

// SecretTargetInfo is the result of a zero-exposure secret preflight: it never
// carries secret bytes, only whether a target path exists, its kind, whether it
// can be atomically written by the sandbox user (1000:1000), and its size.
type SecretTargetInfo struct {
	ResolvedPath string
	Exists       bool
	IsRegular    bool
	IsDir        bool
	Writable     bool
	Size         int64
}

// SecretWorkspaceAccessor is the optional, narrowed sandbox capability used for
// zero-exposure secret input. It is deliberately NOT part of SandboxManager so
// unrelated test fakes (e2e/skills) need zero edits; *sandbox.SandboxManager and
// the actor's fakeSandbox both implement it.
type SecretWorkspaceAccessor interface {
	InspectSecretTarget(ctx context.Context, pod Pod, path string) (SecretTargetInfo, error)
	WriteSecretBytes(ctx context.Context, pod Pod, path string, data []byte) error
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
