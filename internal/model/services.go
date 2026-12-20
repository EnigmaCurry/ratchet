package model

import (
	"context"
	"errors"
	"io"
	"time"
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

// Synthesizer streams server-side text-to-speech audio (Gradium Phonon 24 kHz
// or Caramel-2 48 kHz 16-bit signed LE mono PCM) into an io.Writer.
type Synthesizer interface {
	Enabled() bool
	DefaultVoice() string
	SampleRateForVoice(voice string) int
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
	InputFidelity  string // optional: "high" or "low" for GPT image /images/edits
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
	const spec = `The output MUST be a full-bleed 1024x1024 unwrapped 2D cylindrical head skin UV texture atlas (GOLDENEYE_UV_V1, origin top-left: u in [0,1] left-to-right, v in [0,1] top-to-bottom), filling the ENTIRE square edge-to-edge. It is a flat, unfolded face pelt, NOT a 3D perspective portrait, NOT a multi-view character sheet, and NOT a framed portrait bust.

STRICT 1:1 UV TEMPLATE REPAINT: When a reference UV template image is supplied, lock every facial feature (hairline, eyebrows, left & right eyes, nose bridge & tip, closed lip parting seam, chin tip, left & right ears) to the EXACT same pixel positions and scale as the reference UV template image. Do NOT shift the face upward, do NOT shrink the face, and do NOT re-frame into a portrait bust.

NO CLOTHING OR COLLAR: Paint ONLY bare head/neck skin, facial features, ears, and hair. ABSOLUTELY NO CLOTHING, NO COLLAR, NO JACKET, NO ARMOR, NO SHIRT, NO SHOULDERS, NO NECKLACE, AND NO DARK FRAME OR BORDER. The entire bottom 20% (v = 0.80..1.00, below the chin all the way to the bottom edge) MUST be continuous bare human neck/throat skin.

Clear visual percentage layout (all percentages measured from the top edge, left-to-right):
- Top 25% (v = 0.00..0.25): scalp & hair crown, wrapping down the far-left u < 0.16 and far-right u > 0.84 rear occiput edges to v ≈ 0.62, seamless across the left/right wrap edges.
- 25%–36% from top (v = 0.255..0.365): forehead; eyebrows at ~36% down (u = 0.328..0.444 and 0.556..0.672).
- ~44.5% from top (just above the horizontal midline, v = 0.420..0.470): left eye centered at u = 0.393 (0.340..0.444) and right eye centered at u = 0.607 (0.556..0.660).
- ~56%–59% from top (v = 0.365..0.610): nose bridge, tip at (0.500, 0.558), nostrils at v = 0.585.
- ~68% from top (two-thirds down the image, u = 0.408..0.592, v = 0.645..0.715): relaxed closed neutral lips with the horizontal lip parting seam at v = 0.680.
- ~80% from top (v = 0.798): chin tip; 80%–100% (v = 0.80..1.00): bare continuous neck skin only.
- Side profiles & unfolded ears: left ear centered at u = 0.202 (u = 0.155..0.255, v = 0.388..0.575) and right ear centered at u = 0.798 (u = 0.745..0.845, v = 0.388..0.575).

Use even, neutral diffuse albedo lighting (no harsh directional shadows or specular glare).`
	return spec + "\n\nCharacter appearance to paint: " + prompt
}

// GoldeneyeTorsoUVPrompt wraps a character-appearance prompt with the canonical
// GOLDENEYE_TORSO_UV_V1 unfolded upper-torso/cloth UV-atlas contract so an image
// model produces a flat 2D torso texture (coat collar, lapels, undershirt
// V-chest, shoulders) rather than a 3D portrait, head, or character sheet.
func GoldeneyeTorsoUVPrompt(prompt string) string {
	const spec = `The output MUST be a full-bleed 1024x1024 unwrapped 2D upper-torso cloth/armor UV texture atlas (GOLDENEYE_TORSO_UV_V1, origin top-left: u in [0,1] left-to-right, v in [0,1] top-to-bottom), filling the ENTIRE square edge-to-edge. It is a flat, unfolded upper torso, NOT a 3D perspective figure, NOT a multi-view character sheet, NOT a head/face texture, and NOT a framed portrait.

NO FACE, NO HEAD, NO HAIR, NO EYES: paint ONLY the torso, coat/jacket, collar, lapels, undershirt V-chest, and shoulders. ABSOLUTELY NO BACKGROUND, NO TEXT, NO WATERMARK, NO BORDER OR FRAME.

STRICT 1:1 UV TEMPLATE REPAINT: When a reference torso UV template image is supplied, lock every region (collar strip, lapel notches, undershirt V-panel, shoulder seam shading) to the EXACT same pixel positions and scale as the reference torso UV template image. Do NOT shift, scale, or re-frame.

Clear visual percentage layout (all percentages measured from the top edge, left-to-right):
- v = 0.00..0.30 across u = 0.06..0.94: the unfolded stood-up outer & inner coat/jacket collar strip. Left lapel notch at u = 0.08, left jaw collar wing at u = 0.26, rear collar center at u = 0.50, right jaw collar wing at u = 0.74, right lapel notch at u = 0.92. Top collar rim highlight at v = 0.02, collar-to-shoulder seam at v = 0.28.
- u = 0.34..0.66, v = 0.30..0.78: the front-center undershirt / ribbed tactical turtleneck / dress-shirt & tie / chest core panel. v = 0.30..0.46 is the throat collar ring; v = 0.46..0.78 is the front V-opening between the coat lapels.
- u = 0.00..0.34 and u = 0.66..1.00, v = 0.30..1.00 (plus v = 0.78..1.00 lower torso): the left & right outer coat/jacket lapels (lapel edges along u ≈ 0.33 and u ≈ 0.67), broad low-poly shoulders, fabric/leather folds, seams, and upper back.

Use even, neutral diffuse albedo lighting (no harsh directional shadows or specular glare).`
	return spec + "\n\nCharacter torso/clothing appearance to paint: " + prompt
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
// PeekPodDEK reads the active FIDO-authenticated DEK without extending its
// auto-lockout window. The returned DEK is a fresh copy the caller owns and
// must zero after use.
type PodKeyring interface {
	PeekPodDEK(podID string) ([]byte, bool)
}

// BlobSpiller implements Tier 1 Pod-scoped >12 KB output spilling and ACL-checked reads.
type BlobSpiller interface {
	MaybeSpill(podID, output string) (inlineText string, blobID string, err error)
	ReadBlob(podID, blobID string, startLine, endLine int) (string, error)
}

// PromptOverhead is what a turn's LLM request carries beside the transcript,
// which the compactor must count when it compares the prompt with the window.
type PromptOverhead struct {
	// Tools are the tool schemas sent with the request.
	Tools []ToolDefinition
	// MaxTokens is the reply budget reserved out of the window (0 means 16384).
	MaxTokens int
}

// ContextCompactor implements Tier 2 high/low watermark compaction and KV-stable prompt assembly.
type ContextCompactor interface {
	EstimateTokens(text string) int
	ShouldCompact(bot Bot, checkpoint *Checkpoint, recent []Message, systemPrefix string, overhead PromptOverhead) bool
	// ContextUsage measures the prompt against the window and the automatic
	// compaction trigger, exactly as ShouldCompact does (for the UI's gauge).
	ContextUsage(bot Bot, checkpoint *Checkpoint, recent []Message, systemPrefix string, overhead PromptOverhead) ContextUsage
	// CompactionCheck is ShouldCompact plus the ContextUsage it decided on.
	CompactionCheck(bot Bot, checkpoint *Checkpoint, recent []Message, systemPrefix string, overhead PromptOverhead) (ContextUsage, bool)
	Compact(ctx context.Context, pod Pod, bot Bot, systemPrefix string, overhead PromptOverhead) (*Checkpoint, error)
	CompactNow(ctx context.Context, pod Pod, bot Bot, systemPrefix string) (*Checkpoint, error)
	BuildPromptMessages(systemPrefix string, checkpoint *Checkpoint, recent []Message) []ChatMessage
	// RecordPromptUsage remembers the provider-reported prompt size of a bot's
	// latest LLM call, made on checkpointID's prompt and covering transcript
	// rows through throughSeq. promptTokens <= 0 (no usage reported) is ignored.
	RecordPromptUsage(botID, checkpointID string, promptTokens int, throughSeq int64)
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

// PreviewDriveRequest configures a bot-driven Pod preview navigation, viewport
// override, optional JS evaluation, and optional zoom-independent exact-state
// screenshot capture.
type PreviewDriveRequest struct {
	Port              int     `json:"port,omitempty"`               // 0 = reuse active live CDP session port if open
	Path              string  `json:"path,omitempty"`               // "" = "/" (or reuse active live session path when Port == 0)
	Mode              string  `json:"mode,omitempty"`               // "cdp" (default) | "iframe"
	ViewportMode      string  `json:"viewport_mode,omitempty"`      // "" (keep/responsive) | "responsive" | "fixed"
	Width             int     `json:"width,omitempty"`              // 0 = keep current / default 1280
	Height            int     `json:"height,omitempty"`             // 0 = keep current / default 800
	DPR               float64 `json:"dpr,omitempty"`                // default 1
	Mobile            bool    `json:"mobile,omitempty"`             // mobile touch/viewport emulation
	CaptureScreenshot bool    `json:"capture_screenshot,omitempty"` // capture zoom-independent PNG screenshot
	ScreenshotPath    string  `json:"screenshot_path,omitempty"`    // optional custom /workspace/...png destination
	FullPage          bool    `json:"full_page,omitempty"`          // capture full scrollable page height
	WaitMS            int     `json:"wait_ms,omitempty"`            // optional post-navigation settle wait (clamped 0..5000 ms)
	EvalJS            string  `json:"eval_js,omitempty"`            // optional JS expression evaluated via Runtime.evaluate
}

// PreviewDriveResult reports the resulting live preview state, recent JS/page
// errors, optional eval_js output, and any saved screenshot metadata.
type PreviewDriveResult struct {
	Port             int      `json:"port,omitempty"`
	Path             string   `json:"path,omitempty"`
	URL              string   `json:"url,omitempty"`
	ViewportMode     string   `json:"viewport_mode,omitempty"`
	Width            int      `json:"width,omitempty"`
	Height           int      `json:"height,omitempty"`
	ScreenshotPath   string   `json:"screenshot_path,omitempty"`
	ScreenshotWidth  int      `json:"screenshot_width,omitempty"`
	ScreenshotHeight int      `json:"screenshot_height,omitempty"`
	ScreenshotBytes  int64    `json:"screenshot_bytes,omitempty"`
	ConsoleErrors    []string `json:"console_errors,omitempty"`
	EvalResult       string   `json:"eval_result,omitempty"`
	EvalError        string   `json:"eval_error,omitempty"`
}

// PreviewController drives a Pod's shared live CDP preview session on behalf
// of the show_preview bot tool without coupling internal/actor to internal/server.
type PreviewController interface {
	DrivePodPreview(ctx context.Context, pod Pod, req PreviewDriveRequest) (PreviewDriveResult, error)
}

// ShaderRenderer is an optional SandboxManager capability used by the
// shader_screenshot and shader_filmstrip bot tools: it loads a self-contained
// harness page in a fresh, short-lived headless Chromium inside the Pod's own
// container (software WebGL2 via SwiftShader, no GPU device, no network),
// kills it after timeout, and returns Chromium's --dump-dom output (at most
// maxOutput bytes). Locked encrypted Pods return ErrPodLocked.
type ShaderRenderer interface {
	RenderShaderPage(ctx context.Context, pod Pod, page []byte, timeout time.Duration, maxOutput int) ([]byte, error)
}

// ErrShaderTimeout reports a shader render killed at its wall-clock timeout.
var ErrShaderTimeout = errors.New("shader render timed out and was killed")

// PreviewPortValidator is an optional capability on PreviewController used to
// reject internal reserved ports (such as a Pod's active CDP debugging port)
// even when show_preview runs in pure iframe mode.
type PreviewPortValidator interface {
	ValidatePreviewPort(ctx context.Context, pod Pod, port int) error
}
