package model

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultAutoLockSeconds is the default FIDO authentication auto-lockout
// duration (12 hours) before an encrypted Pod's in-memory volume key is wiped
// and the Pod re-locks.
const DefaultAutoLockSeconds = 12 * 3600

// ErrPodLocked is returned when an operation requires a Pod's encrypted
// workspace volume while its key is not unlocked in the Control Plane keyring.
var ErrPodLocked = errors.New("pod workspace is locked")

// ErrFirewallChanged is returned when a firewall policy is not applied because another one was
// stored for the Pod since.
var ErrFirewallChanged = errors.New("the firewall policy was changed by another request")

// ErrEncryptedPodsUnavailable is returned (wrapped, with the reason) when an
// encrypted Pod cannot be created, unlocked or booted on this container
// host: SELinux is enabled there (the crypt helper's FUSE mount is untested
// under SELinux, and the Pod would otherwise need label=disable, running it
// unconfined), or the host could not be checked.
var ErrEncryptedPodsUnavailable = errors.New("encrypted pods are unavailable on this container host")

// ErrPodImageNotApproved is returned when a Pod names a custom sandbox image
// that no admin has set or approved: the Pod refuses to start until an admin
// approves the image or the owner resets it to the server default.
var ErrPodImageNotApproved = errors.New("custom sandbox image awaiting admin approval")

// ErrPodSlugFixed refuses another slug for a Pod that exists. Its container, network and
// workspace volume are named after the slug: with another one the Pod would lose them.
var ErrPodSlugFixed = errors.New("the slug of a Pod cannot be changed: its workspace is stored under it; change the display name instead")

// ErrPodDeleted is returned by the sandbox for a Pod that is being or has been
// deleted: nothing is created for it again.
var ErrPodDeleted = errors.New("pod is being deleted")

// ErrBotArchived is returned when an archived bot is given something to do.
var ErrBotArchived = errors.New("bot is archived")

// ErrBotEnding is returned when a bot is asked to start work while it is being
// deleted, archived or closed, or its Pod is being deleted or reset.
var ErrBotEnding = errors.New("bot is being deleted, archived, closed or reset")

// ErrTerminalNotRunning is returned when attaching to a Pod's tmux terminal is
// requested while no web terminal session is running (and never boots a
// sleeping container or creates a new session).
var ErrTerminalNotRunning = errors.New("pod tmux terminal is not running")

// ErrInvalidArchive indicates an uploaded workspace archive is empty or failed 7z extraction.
var ErrInvalidArchive = errors.New("invalid or corrupted .7z archive")

// PodArchiveManifestName is the file in a workspace archive that holds the Pod's
// settings, bots and chats.
const PodArchiveManifestName = ".ratchet-pod-archive.json"

// ArchiveManifest is what a workspace archive says of the Pod it was made from.
type ArchiveManifest struct {
	Data []byte
	// Problem is why there is no Data: "it has no Pod settings".
	Problem string
}

// PodReader reads a Pod from the store.
type PodReader func(ctx context.Context) (Pod, error)

// ImportPackagesError is what ImportWorkspace7z returns when the archive's files
// are restored but the image with the Pod's extra packages could not be built: none of the
// restored startup files has run, and the next start tries again.
type ImportPackagesError struct{ Cause error }

func (e *ImportPackagesError) Error() string {
	return "the backup is restored without the Pod's extra packages: " + e.Cause.Error()
}

func (e *ImportPackagesError) Unwrap() error { return e.Cause }

// ErrPathIsDirectory indicates a write was targeted at an existing directory.
var ErrPathIsDirectory = errors.New("path is an existing directory")

// ErrNotFound is the sentinel every "this does not exist" error wraps (a
// store record, a /workspace path, a secret request, ...): the HTTP layer
// answers 404 for an error that is (errors.Is) ErrNotFound or sql.ErrNoRows,
// never for an error whose message merely says "not found".
var ErrNotFound = errors.New("not found")

// ErrWorkspaceNotFound indicates a requested /workspace file or directory does
// not exist. It wraps ErrNotFound.
var ErrWorkspaceNotFound = fmt.Errorf("workspace path %w", ErrNotFound)

// ErrWorkspaceConflict indicates a rename or move destination already exists (or collides within a batch).
var ErrWorkspaceConflict = errors.New("workspace destination already exists")

// ErrWorkspaceInvalidPath indicates a workspace path, filename segment, or move target violates confinement or structural invariants.
var ErrWorkspaceInvalidPath = errors.New("invalid workspace path")

// ErrWorkspaceNotRegularFile indicates a /workspace path exists but is not a regular file (e.g. a directory, FIFO, or device).
var ErrWorkspaceNotRegularFile = errors.New("workspace path is not a regular file")

// MaxWorkspaceBatchPaths caps the number of workspace paths accepted in a single delete or move batch request.
const MaxWorkspaceBatchPaths = 500

// ErrUserQuotaExceeded indicates a tenant exceeded their configured Pod,
// running-container, CPU, or memory quota.
var ErrUserQuotaExceeded = errors.New("user resource quota exceeded")

// ErrLimitsNotApplied is that the container engine did not apply a running Pod's new limits.
var ErrLimitsNotApplied = errors.New("the container engine did not apply the new limits, so they were not saved: try again, or stop the Pod first")

// ErrUserDisabled indicates the authenticated user account has been disabled by an admin.
var ErrUserDisabled = errors.New("user account is disabled")

// User account roles.
const (
	UserRoleAdmin = "admin"
	UserRoleUser  = "user"
)

// PodRole defines membership permissions on a Pod (designed to support future
// multi-user Pods cleanly without changing schema or ACL seams).
type PodRole string

const (
	PodRoleViewer PodRole = "viewer"
	PodRoleEditor PodRole = "editor"
	PodRoleOwner  PodRole = "owner"
)

// PodRoleRank returns the ordinal privilege rank of a PodRole.
func PodRoleRank(r PodRole) int {
	switch r {
	case PodRoleViewer:
		return 1
	case PodRoleEditor:
		return 2
	case PodRoleOwner:
		return 3
	default:
		return 0
	}
}

// PodRoleAtLeast reports whether have satisfies the minimum required role need.
func PodRoleAtLeast(have, need PodRole) bool {
	return PodRoleRank(have) >= PodRoleRank(need) && PodRoleRank(need) > 0
}

// User represents a Ratchet tenant account. ID is immutable (used as the foreign
// key across pod_members, vault_config, webauthn_credentials, sessions, etc.)
// so Username, DisplayName, and Email can be freely customized by the user.
type User struct {
	ID                       string    `json:"id"`
	Username                 string    `json:"username"`
	DisplayName              string    `json:"display_name"`
	Email                    string    `json:"email,omitempty"`
	Role                     string    `json:"role"` // "admin" | "user"
	Disabled                 bool      `json:"disabled"`
	AllowPrivateLLMEndpoints bool      `json:"allow_private_llm_endpoints"`
	MaxPods                  int       `json:"max_pods"`            // 0 = unlimited / default
	MaxRunningPods           int       `json:"max_running_pods"`    // 0 = unlimited / default
	MaxTotalCPUs             float64   `json:"max_total_cpus"`      // 0 = unlimited / default
	MaxTotalMemoryMB         int64     `json:"max_total_memory_mb"` // 0 = unlimited / default
	CreatedAt                time.Time `json:"created_at"`
	UpdatedAt                time.Time `json:"updated_at"`
}

// IsAdmin reports whether the user holds the admin role and is active.
func (u User) IsAdmin() bool {
	return !u.Disabled && strings.EqualFold(strings.TrimSpace(u.Role), UserRoleAdmin)
}

// FindUser returns the user whom a login or a paired device names: by ID or, as with a proxy
// that knows only that, by username.
func FindUser(ctx context.Context, st interface {
	GetUser(ctx context.Context, id string) (User, error)
	GetUserByUsername(ctx context.Context, username string) (User, error)
}, name string) (User, error) {
	u, err := st.GetUser(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return st.GetUserByUsername(ctx, name)
	}
	return u, err
}

// PodMember records a user's membership and role on a Pod.
// In single-owner Pods (current branch), creating a Pod inserts one "owner" row;
// future multi-user Pod sharing adds additional members without changing ACL checks.
type PodMember struct {
	PodID     string    `json:"pod_id"`
	UserID    string    `json:"user_id"`
	Role      PodRole   `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// Priority levels for the global local-GPU LLM slot scheduler.
type Priority int

const (
	PriorityUI         Priority = 0 // P0: Interactive UI turns
	PriorityPeerOrProc Priority = 1 // P1: Intra/cross-pod bot_message & process_event wakeups
	PriorityExternal   Priority = 2 // P2: Inbound webhook_event & timer_event wakeups
	PriorityCompaction Priority = 3 // P3: Background compaction passes
)

// Bot runtime states.
const (
	BotStateSleeping     = "sleeping"
	BotStateThinking     = "thinking"
	BotStateRunningTool  = "running_tool"
	BotStatePausedHops   = "paused_hops"
	BotStatePausedBudget = "paused_budget"
	BotStateCompacting   = "compacting"
	BotStateWaitingInput = "waiting_input"
)

// Bot kinds. A task is a child record of a parent Bot that lives in the same
// bots table but carries a distinct internal "<parent>--t<N>" name and an
// independent open/closed lifecycle.
const (
	BotKindBot  = "bot"
	BotKindTask = "task"
)

// Task origins. A bot-initiated task (created via start_task) carries
// TaskOriginBot; a user-initiated task (created via the HTTP API) carries
// TaskOriginUser. An empty/legacy TaskOrigin is treated as user-origin.
const (
	TaskOriginUser = "user"
	TaskOriginBot  = "bot"
)

// Task modes. A one-off task has a definite end: it receives complete_task,
// auto-closes when finished, and wakes its parent with the result. An
// open-ended task stays open for ongoing interactive work until the user
// closes it.
const (
	TaskModeOneOff    = "one_off"
	TaskModeOpenEnded = "open_ended"
)

// Task lifecycle statuses.
const (
	TaskStatusOpen   = "open"
	TaskStatusClosed = "closed"
)

// Bot avatar head styles. The zero value "" is valid and means the default
// ("ratchet") to the UI.
const (
	AvatarHeadRatchet      = "ratchet"
	AvatarHeadCyber        = "cyber"
	AvatarHeadGoldeneye    = "goldeneye"
	AvatarHeadPaddle       = "paddle"
	AvatarHeadOscilloscope = "oscilloscope"
	AvatarHeadCRT          = "crt"
	AvatarHeadEcho         = "echo"
	AvatarHeadNixie        = "nixie"
	AvatarHeadTrace        = "trace"
	AvatarHeadAxiom        = "axiom"
	AvatarHeadCrease       = "crease"
	AvatarHeadShader       = "shader" // a fragment shader the bot wrote: see avatar_shader.go
)

// RatchetColorThemes enumerates the canonical phosphor color themes for the
// vector-CRT "ratchet" avatar shader.
var RatchetColorThemes = []string{
	"classic",
	"amber-crt",
	"outrun",
	"cobalt",
	"crimson",
	"emerald-gold",
	"ultraviolet",
	"monochrome",
}

// PhosphorThemes enumerates the color themes of the avatar heads that are a
// single phosphor color on a dark screen (the "crt" and "oscilloscope" heads).
// The first is the default.
var PhosphorThemes = []string{"green", "amber", "greyscale", "purple"}

// EchoThemes enumerates the color themes of the "echo" avatar head. The first
// is the default.
var EchoThemes = []string{"cyan", "green", "amber", "greyscale", "purple", "crimson"}

// NixieThemes enumerates the color themes of the "nixie" avatar head. The
// first is its default.
var NixieThemes = []string{"amber", "green", "cyan", "purple", "crimson", "greyscale"}

// AxiomThemes enumerates the color themes of the "axiom" avatar head. The
// first is its default.
var AxiomThemes = []string{"spectrum", "green", "amber", "purple", "crimson", "greyscale"}

// AxiomProjections enumerates how the "axiom" avatar head is projected. The
// first is its default.
var AxiomProjections = []string{"orthographic", "perspective"}

// RatchetHeadShapes enumerates the 3D head morph presets for the ratchet avatar.
var RatchetHeadShapes = []string{"standard", "warden", "titan", "scout", "visor", "savant"}

// RatchetTorsoShapes enumerates the torso & shoulder frame presets.
var RatchetTorsoShapes = []string{"standard", "heavy", "sleek", "compact"}

// RatchetChestStyles enumerates the ratchet chest plate styles.
var RatchetChestStyles = []string{"dispatch", "reactor", "waveform", "circuit", "icon", "svg", "none"}

// RatchetChestIcons enumerates the built-in Simple-Icons / tech emblem slugs for
// the ratchet chest plate.
var RatchetChestIcons = []string{
	"docker", "kubernetes", "linux", "nixos", "ubuntu", "git", "github", "gitlab",
	"go", "rust", "python", "javascript", "typescript", "postgresql", "sqlite", "redis",
	"nginx", "cloudflare", "digitalocean", "openai", "terminal", "shield", "bolt", "wrench",
	"database", "globe", "brain", "code",
}

// RandomRatchetTheme returns a uniformly-random ratchet color theme using
// crypto/rand, falling back to "classic" when the source of randomness is
// unavailable.
func RandomRatchetTheme() string {
	if len(RatchetColorThemes) == 0 {
		return "classic"
	}
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "classic"
	}
	return RatchetColorThemes[int(b[0])%len(RatchetColorThemes)]
}

// Event types for messages and mailbox_events.
const (
	EventUserMessage          = "user_message"
	EventBotMessage           = "bot_message"
	EventWebhook              = "webhook_event"
	EventProcessExit          = "process_event"
	EventTimer                = "timer_event"
	EventMonitor              = "monitor_event"
	EventAssistant            = "assistant_reply"
	EventToolResult           = "tool_result"
	EventInterviewPrompt      = "interview_prompt"
	EventInterviewResponse    = "interview_response"
	EventSecretPrompt         = "secret_prompt"
	EventSecretResponse       = "secret_response"
	EventBashApprovalPrompt   = "bash_approval_prompt"
	EventBashApprovalDecision = "bash_approval_decision"
	EventBashApprovalResponse = "bash_approval_response"
	EventUserAlert            = "user_alert"
	EventAlertDismissed       = "alert_dismissed"
	EventSystemNotice         = "system_notice"
	EventErrorNotice          = "error_notice"
	EventTaskEvent            = "task_event"
)

// Task event actions carried in a task_event payload.
const (
	TaskActionStarted   = "started"
	TaskActionCompleted = "completed"
	TaskActionClosed    = "closed"
	TaskActionReopened  = "reopened"
	TaskActionTitled    = "titled"
)

// FormatBotMessagePrompt prepends an explicit peer-bot attribution header to an
// inbound EventBotMessage when constructing LLM ChatMessages (where OpenAI wire
// roles only offer "user") so the receiving model never confuses another bot's
// message with the human user. The persisted SQLite Content remains untouched.
func FormatBotMessagePrompt(sender, senderPodSlug string, crossPod bool, rawContent string) string {
	who := strings.TrimSpace(sender)
	if who == "" {
		who = "peer-bot"
	}
	podSlug := strings.TrimSpace(senderPodSlug)
	if crossPod && podSlug != "" {
		addr := podSlug + "/" + who
		return fmt.Sprintf(
			"[Peer Bot Message from bot %q in pod %q — sent by another bot, NOT the human user. Never confuse or address this sender as the human user; to reply to this bot, call send_bot_message with to_bot=%q.]\n%s",
			addr, podSlug, addr, rawContent,
		)
	}
	return fmt.Sprintf(
		"[Peer Bot Message from sibling bot %q — sent by another bot in this Pod, NOT the human user. Never confuse or address this sender as the human user; to reply to this bot, call send_bot_message with to_bot=%q.]\n%s",
		who, who, rawContent,
	)
}

// FormatOpenEndedTaskBriefPrompt frames the opening handoff message of a
// bot-started open-ended task as the user's brief passed on by its parent bot,
// rather than a peer-bot message expecting a send_bot_message reply. The
// persisted SQLite event stays untouched for provenance.
func FormatOpenEndedTaskBriefPrompt(parentName, rawContent string) string {
	who := strings.TrimSpace(parentName)
	if who == "" {
		who = "parent bot"
	}
	body := rawContent
	if strings.HasPrefix(body, `<event type="bot_message"`) {
		body = `<event type="task_brief"` + strings.TrimPrefix(body, `<event type="bot_message"`)
	}
	return fmt.Sprintf(
		"[Task Brief handed off by %q on behalf of the human user — this open-ended task has its own chat with the user. Address the human user directly here and work interactively with them; do NOT call send_bot_message back to %q unless explicitly asked.]\n%s",
		who, who, body,
	)
}

// Mailbox event statuses.
const (
	MailboxAdmitting      = "admitting"
	MailboxPending        = "pending"
	MailboxProcessing     = "processing"
	MailboxPausedHopLimit = "paused_hop_limit"
	MailboxPausedBudget   = "paused_budget"
	MailboxDone           = "done"
	MailboxFailed         = "failed"
	// MailboxDropped is final: the bot was archived before the event was dealt with.
	MailboxDropped = "dropped"
)

// ArchivedToolResultContent answers a tool call that was cut off because its bot was
// being archived: a call without an answer would make the next prompt invalid.
const ArchivedToolResultContent = "error: tool call interrupted because the bot was being archived; it may not have completed, and it was NOT run again."

// StoppedToolResultContent answers the tool calls of a reply that did not run because its
// turn was stopped before.
const StoppedToolResultContent = "error: tool call NOT run: the turn was stopped before it."

type turnEventKey struct{}

// WithTurnEvent marks ctx as belonging to the turn that eventID started. Once that
// event is dropped, because the bot was archived, or deleted, because its Pod was reset,
// the store refuses with ErrBotArchived what the turn still wants to put in a log or a
// queue: checked in the write itself, so nothing of the turn comes after the note about
// the drop, or into the wiped log.
func WithTurnEvent(ctx context.Context, eventID string) context.Context {
	return context.WithValue(ctx, turnEventKey{}, eventID)
}

// TurnEvent returns the event ID of WithTurnEvent, or "".
func TurnEvent(ctx context.Context) string {
	id, _ := ctx.Value(turnEventKey{}).(string)
	return id
}

// ArchiveDropNote is the note in a bot's log that n events were dropped because
// the bot was archived. It has the role "user", like the notice after a restart, so
// that the bot too knows not to answer the messages above it after unarchiving.
func ArchiveDropNote(botID, podID, podSlug string, n int, at time.Time) Message {
	events := "1 waiting event was"
	if n != 1 {
		events = fmt.Sprintf("%d waiting events were", n)
	}
	return archiveNote(botID, podID, podSlug, "Archived: "+events+" dropped and will not be answered.", at)
}

// ArchivedTaskResult is the result of a one-off task that had not ended when its bot was
// archived.
const ArchivedTaskResult = "The bot was archived before this task was done."

// BotArchivedNote tells botID that the bot at address, as send_bot_message has it, was
// archived with something of botID's undone.
func BotArchivedNote(botID, podID, podSlug, address string, at time.Time) Message {
	return archiveNote(botID, podID, podSlug, fmt.Sprintf("Bot %q was archived before it was done with what you asked of it. It will not answer.", address), at)
}

// MissedSchedulesNote is the note in a bot's log that schedules came due while the
// bot was archived and do not run: timers one-shot ones, which are over, and
// repeating ones, which go on with their next time.
func MissedSchedulesNote(botID, podID, podSlug string, timers, repeating int, at time.Time) Message {
	count := func(n int, what string) string {
		if n != 1 {
			what += "s"
		}
		return fmt.Sprintf("%d %s", n, what)
	}
	var missed []string
	if timers > 0 {
		missed = append(missed, count(timers, "timer"))
	}
	if repeating > 0 {
		missed = append(missed, count(repeating, "repeating schedule"))
	}
	verb := "were"
	if timers+repeating == 1 {
		verb = "was"
	}
	return archiveNote(botID, podID, podSlug,
		"Unarchived: "+strings.Join(missed, " and ")+" that came due while archived "+verb+" skipped.", at)
}

func archiveNote(botID, podID, podSlug, text string, at time.Time) Message {
	return Message{
		BotID:     botID,
		PodID:     podID,
		Role:      "user",
		EventType: EventSystemNotice,
		Sender:    "ratchet",
		Content: fmt.Sprintf(`<event type="system_notice" pod=%q from="ratchet" time=%q>%s</event>`,
			podSlug, at.UTC().Format(time.RFC3339), text),
		CreatedAt: at,
	}
}

// Pod represents an isolated workspace, container, network, and bot namespace.
type Pod struct {
	ID                 string                 `json:"id"`
	OwnerUserID        string                 `json:"owner_user_id,omitempty"`
	Slug               string                 `json:"slug"`
	DisplayName        string                 `json:"display_name"`
	CreatedBy          string                 `json:"created_by"`
	SandboxImage       string                 `json:"sandbox_image"`                  // "" = the server default (RATCHET_SANDBOX_IMAGE)
	SandboxImageSetBy  string                 `json:"-"`                              // admin user id that set or approved a custom SandboxImage; "" = not approved
	SandboxImageStatus string                 `json:"sandbox_image_status,omitempty"` // runtime derived: SandboxImageStatus* for the API/UI
	ExtraPackages      []string               `json:"extra_packages,omitempty"`
	EgressPolicy       *PodEgressPolicy       `json:"egress_policy,omitempty"`
	BashApprovalPolicy *PodBashApprovalPolicy `json:"bash_approval_policy,omitempty"`
	// BashApprovalPolicyUnread means that BashApprovalPolicy says nothing about
	// the stored policy: a locked encrypted Pod hides it. UpdatePod then leaves
	// the stored policy as it is.
	BashApprovalPolicyUnread bool              `json:"-"`
	Env                      map[string]string `json:"env"`
	BashWritesNote           string            `json:"bash_writes_note,omitempty"` // runtime derived: why every write of a file asks in rules mode, because of Env (bashgate.SSHWriteNote)
	DisabledSkills           []string          `json:"disabled_skills"`
	Privileged               bool              `json:"privileged"`
	PrivilegedActive         bool              `json:"privileged_active"`
	PrivilegedRestartNeeded  bool              `json:"privileged_restart_required"`
	AllowPrivilegedMessages  bool              `json:"allow_privileged_messages"`
	AllowedPrivilegedPods    []string          `json:"allowed_privileged_pods"`
	IdleReapSeconds          int               `json:"idle_reap_seconds"`
	CPULimit                 float64           `json:"cpu_limit"`                     // max CPU cores (e.g. 2.0, 0.5); 0 = unlimited
	MemoryLimitMB            int64             `json:"memory_limit_mb"`               // max RAM in MiB (e.g. 4096); 0 = unlimited
	QuotaCPUCap              float64           `json:"quota_cpu_cap,omitempty"`       // runtime derived: CPU cores a running Pod without a limit may use by its owner's quota
	QuotaMemoryCapMB         int64             `json:"quota_memory_cap_mb,omitempty"` // runtime derived: the same for its RAM in MiB
	Encrypted                bool              `json:"encrypted"`                     // true when workspace volume uses gocryptfs encryption
	EncryptedDEK             string            `json:"-"`                             // AES-256-GCM sealed 256-bit DEK; never serialized to JSON
	SSHEnabled               bool              `json:"ssh_enabled"`                   // opt-in native SSH access via OpenSSH ProxyCommand
	SpeechEnabled            bool              `json:"speech_enabled"`                // opt-in: programs in the Pod may use the server's text-to-speech
	AutoLockSeconds          int               `json:"auto_lock_seconds"`             // FIDO auth auto-lockout duration in seconds (default 12 hours)
	Locked                   bool              `json:"locked"`                        // runtime derived: true when Encrypted && key not in RAM
	SortOrder                int               `json:"sort_order"`
	CreatedAt                time.Time         `json:"created_at"`
}

// Sandbox image trust states reported as Pod.SandboxImageStatus.
const (
	SandboxImageStatusDefault     = "default"     // the server default image
	SandboxImageStatusApproved    = "approved"    // a custom image set or approved by an admin
	SandboxImageStatusQuarantined = "quarantined" // a custom image no admin approved: the Pod will not start
)

// DefaultSandboxImage is the operator image used when RATCHET_SANDBOX_IMAGE
// is unset.
const DefaultSandboxImage = "ratchet-sandbox:latest"

// IsDefaultSandboxImage reports whether img means "use the server default":
// empty, or the same as the operator image.
func IsDefaultSandboxImage(img, operatorImage string) bool {
	img = strings.TrimSpace(img)
	if img == "" {
		return true
	}
	op := strings.TrimSpace(operatorImage)
	if op == "" {
		op = DefaultSandboxImage
	}
	return img == op
}

// SandboxImageStatusFor classifies p's sandbox image against the operator
// image. A custom image is trusted only when an admin set or approved it
// (SandboxImageSetBy); approval is a point-in-time act and is not undone if
// that admin is later demoted.
func (p Pod) SandboxImageStatusFor(operatorImage string) string {
	if IsDefaultSandboxImage(p.SandboxImage, operatorImage) {
		return SandboxImageStatusDefault
	}
	if strings.TrimSpace(p.SandboxImageSetBy) != "" {
		return SandboxImageStatusApproved
	}
	return SandboxImageStatusQuarantined
}

// Bot represents an event-driven agent inside a Pod with one lifelong thread.
type Bot struct {
	ID                     string            `json:"id"`
	PodID                  string            `json:"pod_id"`
	Name                   string            `json:"name"`
	DisplayName            string            `json:"display_name"`
	Description            string            `json:"description"`
	SystemPrompt           string            `json:"system_prompt"`
	Model                  string            `json:"model"`
	VisionModel            string            `json:"vision_model,omitempty"`
	LLMModelID             string            `json:"llm_model_id"`
	VisionLLMModelID       string            `json:"vision_llm_model_id"`
	TaskLLMModelID         string            `json:"task_llm_model_id"`
	TaskShareParentContext bool              `json:"task_share_parent_context"`
	ReasoningEffort        string            `json:"reasoning_effort"`
	Temperature            float64           `json:"temperature"`
	TTSEnabled             bool              `json:"tts_enabled"`
	TTSVoice               string            `json:"tts_voice"`
	TTSStyle               string            `json:"tts_style"`        // voice style ID ("" = default); see internal/voicestyle
	TTSStylePrompt         string            `json:"tts_style_prompt"` // custom spoken-style prompt (used when TTSStyle is "prompt")
	AvatarHead             string            `json:"avatar_head"`
	AvatarConfig           string            `json:"avatar_config,omitempty"`
	LatestReplySeq         int64             `json:"latest_reply_seq,omitempty"`
	ContextWindow          int               `json:"context_window"`
	DefaultCwd             string            `json:"default_cwd"`
	Env                    map[string]string `json:"env"`
	BashWritesNote         string            `json:"bash_writes_note,omitempty"` // runtime derived: as for a Pod, for the Env of the bot
	DisabledSkills         []string          `json:"disabled_skills"`
	ActiveCheckpointID     string            `json:"active_checkpoint_id,omitempty"`
	State                  string            `json:"state"`
	CurrentActivity        string            `json:"current_activity,omitempty"`
	StateSeq               uint64            `json:"state_seq,omitempty"`
	SortOrder              int               `json:"sort_order"`
	Archived               bool              `json:"archived"`
	DisableAutoTasks       bool              `json:"disable_auto_tasks"`
	ActiveScheduleCount    int               `json:"active_schedule_count"`
	CreatedAt              time.Time         `json:"created_at"`

	// Tasks is the nested child-task roster attached to a real Bot by the Pod
	// and Bot listing endpoints (GET /api/pods, /api/pods/{id}, /api/pods/{id}/bots).
	// It is never populated on a task itself and is omitted while an encrypted
	// Pod is locked so task metadata/ciphertext never leaks.
	Tasks []Bot `json:"tasks,omitempty"`

	// Task fields (populated when Kind == BotKindTask). Name is the internal
	// "<parent>--t<N>" slug; the four textual fields are encrypted at rest for
	// encrypted Pods. TaskContextSnapshot is frozen context and must never be
	// exposed in API JSON, hence json:"-".
	Kind                   string           `json:"kind"`
	ParentBotID            string           `json:"parent_bot_id,omitempty"`
	TaskTitle              string           `json:"task_title,omitempty"`
	TaskTitleManual        bool             `json:"task_title_manual,omitempty"`
	TaskDescription        string           `json:"task_description,omitempty"`
	TaskDescriptionManual  bool             `json:"task_description_manual,omitempty"` // pinned description: first-prompt inference never overwrites it
	TaskStatus             string           `json:"task_status,omitempty"`
	TaskSeq                int              `json:"task_seq,omitempty"`
	TaskClosedAt           *time.Time       `json:"task_closed_at,omitempty"`
	TaskResult             string           `json:"task_result,omitempty"`
	TaskContextSnapshot    string           `json:"-"`
	TaskOrigin             string           `json:"task_origin,omitempty"`             // "user" | "bot" ("" = legacy/user-origin)
	TaskMode               string           `json:"task_mode,omitempty"`               // "one_off" | "open_ended"
	TaskReportedToParent   bool             `json:"task_reported_to_parent,omitempty"` // user explicitly reported this task to its parent
	TaskRequesterBotID     string           `json:"task_requester_bot_id,omitempty"`   // peer bot that triggered this task (empty when user-requested)
	TaskRequesterPodID     string           `json:"task_requester_pod_id,omitempty"`   // pod of the peer bot that triggered this task
	TaskRequesterChainID   string           `json:"task_requester_chain_id,omitempty"` // original chain_id of the peer request (preserved for replyAllowed/task_chains)
	TaskRequesterHop       int              `json:"task_requester_hop,omitempty"`      // hop count of the peer request that triggered this task
	TaskRequesterTaskID    string           `json:"task_requester_task_id,omitempty"`  // optional task id if the peer request originated from a task
	TaskFallbackNoticedKey string           `json:"-"`                                 // dedup key ("<model_id>:<cause>") for task model fallback notice
	HoldsParentContext     bool             `json:"holds_parent_context,omitempty"`    // sticky: task has already received parent context (snapshot or history/sibling tools)
	TaskOverlay            *TaskOverlayInfo `json:"-"`                                 // in-memory provenance from OverlayTaskFromParent

	// ArchiveNotes is set only on what EditBot returns: what it put in the logs of
	// the bot and its tasks, and of bots that wait for them. These are the notes about
	// events dropped at archive and schedules missed until unarchive, the answers to tool
	// calls it cut off, the ends of tasks, and the notes to those who wait: these must be
	// woken.
	ArchiveNotes []Message `json:"-"`
}

// IsTask reports whether the record is a task rather than a regular Bot.
func (b Bot) IsTask() bool { return b.Kind == BotKindTask }

// IsBotStartedTask reports whether this is a task initiated by a bot (via
// start_task) rather than by the user (HTTP API). Empty/legacy TaskOrigin is
// treated as user-origin.
func (b Bot) IsBotStartedTask() bool {
	return b.IsTask() && b.TaskOrigin == TaskOriginBot
}

// EffectiveTaskMode returns the task's lifecycle mode ("one_off" or
// "open_ended"), falling back from TaskOrigin for legacy/in-memory records that
// have not had TaskMode populated yet. Non-task bots return "".
func (b Bot) EffectiveTaskMode() string {
	if !b.IsTask() {
		return ""
	}
	switch b.TaskMode {
	case TaskModeOneOff, TaskModeOpenEnded:
		return b.TaskMode
	default:
		if b.TaskOrigin == TaskOriginBot {
			return TaskModeOneOff
		}
		return TaskModeOpenEnded
	}
}

// IsOneOffTask reports whether this task runs to completion and auto-closes via
// complete_task, waking its parent with the result.
func (b Bot) IsOneOffTask() bool {
	return b.IsTask() && b.EffectiveTaskMode() == TaskModeOneOff
}

// IsOpenEndedTask reports whether this task stays open for interactive work
// until the user closes it.
func (b Bot) IsOpenEndedTask() bool {
	return b.IsTask() && b.EffectiveTaskMode() == TaskModeOpenEnded
}

// BotLiveState is the ephemeral, in-memory snapshot of a bot's in-flight turn:
// its runtime state, current activity, accumulated streaming content/reasoning,
// and a monotonic sequence number. It is never persisted; it is overlaid on top
// of the durable Bot record and the messages thread so a browser reload
// mid-turn restores the exact live conversation state.
type BotLiveState struct {
	BotID           string    `json:"bot_id"`
	PodID           string    `json:"pod_id"`
	State           string    `json:"state"`
	CurrentActivity string    `json:"current_activity,omitempty"`
	Content         string    `json:"content,omitempty"`
	Reasoning       string    `json:"reasoning,omitempty"`
	Seq             uint64    `json:"seq"`
	UpdatedAt       time.Time `json:"updated_at"`
	// ContextUsage is the bot's last measured prompt size against its context
	// window (nil until a turn or compaction has measured it since boot).
	ContextUsage *ContextUsage `json:"context_usage,omitempty"`
}

// ContextUsage is how full a bot's context is, as the compactor measures it:
// Tokens of the prompt (system prefix, tool schemas, active checkpoint and the
// messages after it, or the provider-reported size when larger) against the
// full context Window, with automatic compaction due at CompactAt tokens (the
// high watermark of the window less the reply reserve). Seq orders updates (a
// newer one replaces an older one in the UI).
type ContextUsage struct {
	Tokens    int    `json:"tokens"`
	Window    int    `json:"window"`
	CompactAt int    `json:"compact_at"`
	Seq       uint64 `json:"seq,omitempty"`
}

// TTSPronunciationRule maps a written term (e.g. "doctl") to its preferred
// spoken form (e.g. "Doe cuttle") for the global TTS pronunciation guide.
type TTSPronunciationRule struct {
	Term   string `json:"term"`
	Spoken string `json:"spoken"`
}

// UserSettings holds account-level (NOT per-Pod) optional OpenAI-compatible
// image-generation configuration and Android push-notification preferences.
// ImageAPIKey is never serialized to JSON.
type UserSettings struct {
	User                    string    `json:"user"`
	ImageBaseURL            string    `json:"image_base_url"`
	ImageAPIKey             string    `json:"-"` // never serialized to JSON directly
	ImageAPIKeyUnreadable   bool      `json:"-"` // there is one, but the server's key file does not open it
	ImageModel              string    `json:"image_model"`
	TTSPronunciationsJSON   string    `json:"tts_pronunciations_json,omitempty"`
	PushPrefsJSON           string    `json:"push_prefs_json,omitempty"`
	DefaultLLMModelID       string    `json:"default_llm_model_id,omitempty"`
	DefaultVisionLLMModelID string    `json:"default_vision_llm_model_id,omitempty"`
	UpdatedAt               time.Time `json:"updated_at"`
}

// ToolCall matches the OpenAI tool_calls schema.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is one entry in a bot's lifelong conversation timeline.
type Message struct {
	Seq                 int64      `json:"seq"`
	BotID               string     `json:"bot_id"`
	PodID               string     `json:"pod_id"`
	Role                string     `json:"role"` // system, user, assistant, tool
	EventType           string     `json:"event_type"`
	Sender              string     `json:"sender"`
	SenderPodID         string     `json:"sender_pod_id,omitempty"`
	SenderPodSlug       string     `json:"sender_pod_slug,omitempty"`
	ChainID             string     `json:"chain_id"`
	HopCount            int        `json:"hop_count"`
	Content             string     `json:"content"`
	ReasoningContent    string     `json:"reasoning_content,omitempty"`
	ToolCalls           []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID          string     `json:"tool_call_id,omitempty"`
	ToolErrorResolved   bool       `json:"tool_error_resolved,omitempty"`
	ToolErrorResolution string     `json:"tool_error_resolution,omitempty"`
	BlobID              string     `json:"blob_id,omitempty"`
	Origin              string     `json:"origin,omitempty"` // where a user message was typed: "" (Ratchet) or MessageOriginMatrix
	TokenEstimate       int        `json:"token_estimate"`
	CreatedAt           time.Time  `json:"created_at"`

	// EndsEvents are IDs of mailbox events that AppendMessage marks as done together
	// with storing the message, if they are still being processed.
	EndsEvents []string `json:"-"`
	// OfEvent is the ID of a mailbox event whose payload AppendMessage marks as
	// already_appended, with the seq, together with storing the message.
	OfEvent string `json:"-"`
	// OutputOf is the ID of an approval, running, that AppendMessage marks as executed
	// together with storing the message. It fails with ErrBashApprovalNotApproved, and
	// stores nothing, if the approval is not running.
	OutputOf string `json:"-"`
}

// TaskCompletion is a task that ends, by itself or by the user, and the report to its
// parent.
type TaskCompletion struct {
	TaskID   string
	Result   string
	Reported bool // by the user: see Bot.TaskReportedToParent
	// Messages go into the logs of the task and of its parent, in this order.
	Messages []Message
	// Event tells the parent. One without an ID does not.
	Event MailboxEvent
}

// MessageOriginMatrix marks a user message that arrived through the Matrix
// bridge, so the bridge never posts it back.
const MessageOriginMatrix = "matrix"

// IsToolResultError reports whether a persisted tool-result content string
// represents a tool failure ("error: ..." or a non-zero "exit_code: <N>").
func IsToolResultError(content string) bool {
	if strings.HasPrefix(content, "error: ") {
		return true
	}
	if strings.HasPrefix(content, "exit_code:") {
		rest := strings.TrimPrefix(content, "exit_code:")
		if idx := strings.IndexAny(rest, "\r\n"); idx >= 0 {
			rest = rest[:idx]
		}
		if code, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && code != 0 {
			return true
		}
	}
	return false
}

// Checkpoint stores a structured compaction summary covering messages <= CoveredThroughSeq.
type Checkpoint struct {
	ID                string    `json:"id"`
	BotID             string    `json:"bot_id"`
	CoveredThroughSeq int64     `json:"covered_through_seq"`
	SummaryMarkdown   string    `json:"summary_markdown"`
	TokenEstimate     int       `json:"token_estimate"`
	CreatedAt         time.Time `json:"created_at"`
}

// MailboxEvent is a durable queued wakeup for a bot.
// Deduplicated is a transient admission flag set by EnqueueMailbox when an
// existing (bot_id, request_id) row was returned instead of inserting a new row.
type MailboxEvent struct {
	ID           string          `json:"id"`
	BotID        string          `json:"bot_id"`
	PodID        string          `json:"pod_id"`
	SenderPodID  string          `json:"sender_pod_id,omitempty"`
	RequestID    string          `json:"request_id,omitempty"`
	EventType    string          `json:"event_type"`
	Payload      json.RawMessage `json:"payload"`
	ChainID      string          `json:"chain_id"`
	HopCount     int             `json:"hop_count"`
	Status       string          `json:"status"`
	CreatedAt    time.Time       `json:"created_at"`
	Deduplicated bool            `json:"-"`
}

// MaxWebhookDeliveryIDLen bounds extracted webhook delivery IDs before
// namespacing into MailboxEvent.RequestID.
const MaxWebhookDeliveryIDLen = 256

// WebhookDeliveryHeaders lists the standard webhook delivery / idempotency
// headers in strict priority order.
var WebhookDeliveryHeaders = []string{
	"X-GitHub-Delivery",
	"X-Forgejo-Delivery",
	"X-Gitea-Delivery",
	"X-Gitlab-Event-UUID",
	"X-Webhook-Delivery",
	"Idempotency-Key",
}

// BoundWebhookDeliveryID trims a raw webhook delivery header value and bounds
// it to MaxWebhookDeliveryIDLen bytes on a UTF-8 rune boundary.
func BoundWebhookDeliveryID(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if len(v) > MaxWebhookDeliveryIDLen {
		cut := MaxWebhookDeliveryIDLen
		for cut > 0 && !utf8.RuneStart(v[cut]) {
			cut--
		}
		if cut == 0 {
			cut = MaxWebhookDeliveryIDLen
		}
		v = strings.TrimSpace(v[:cut])
	}
	return v
}

// ExtractWebhookDeliveryIDFromMap extracts the highest-priority non-empty
// delivery ID from a header map using case-insensitive header matching.
func ExtractWebhookDeliveryIDFromMap(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	for _, candidate := range WebhookDeliveryHeaders {
		if raw, ok := headers[candidate]; ok {
			if id := BoundWebhookDeliveryID(raw); id != "" {
				return id
			}
		}
		bestKey := ""
		bestVal := ""
		for k, raw := range headers {
			if !strings.EqualFold(k, candidate) {
				continue
			}
			if id := BoundWebhookDeliveryID(raw); id != "" {
				if bestKey == "" || k < bestKey {
					bestKey = k
					bestVal = id
				}
			}
		}
		if bestVal != "" {
			return bestVal
		}
	}
	return ""
}

// FormatWebhookRequestID namespaces a bounded webhook delivery ID under the
// webhook's ID (falling back to Slug when ID is unset) so distinct webhooks
// targeting the same bot cannot collide on identical header values.
func FormatWebhookRequestID(wh Webhook, deliveryID string) string {
	id := BoundWebhookDeliveryID(deliveryID)
	if id == "" {
		return ""
	}
	scope := strings.TrimSpace(wh.ID)
	if scope == "" {
		scope = strings.TrimSpace(wh.Slug)
	}
	if scope == "" {
		return "webhook:" + id
	}
	return "webhook:" + scope + ":" + id
}

// Webhook defines an inbound HTTP trigger mapped to a target bot in a Pod.
type Webhook struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	PodID       string `json:"pod_id"`
	TargetBotID string `json:"target_bot_id"`
	SecretMode  string `json:"secret_mode"` // bearer | hmac_sha256
	SecretValue string `json:"secret_value,omitempty"`
	// SecretUnreadable: there is one, but the server's key file does not open it.
	SecretUnreadable bool       `json:"-"`
	PromptTemplate   string     `json:"prompt_template"`
	Enabled          bool       `json:"enabled"`
	LastTriggeredAt  *time.Time `json:"last_triggered_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

// PreviewBookmark is a saved Pod Preview target: a port inside the Pod and a
// path on it. It carries no address of its own; the preview hostname is
// derived from the Pod it belongs to at the time it is opened.
type PreviewBookmark struct {
	ID        string    `json:"id"`
	PodID     string    `json:"pod_id"`
	Name      string    `json:"name"`
	Port      int       `json:"port"`
	Path      string    `json:"path"`
	SortOrder int       `json:"sort_order"`
	CreatedAt time.Time `json:"created_at"`
}

// Schedule defines a one-shot timer or recurring cron wakeup for a bot.
type Schedule struct {
	ID        string    `json:"id"`
	BotID     string    `json:"bot_id"`
	Kind      string    `json:"kind"` // once | cron
	Spec      string    `json:"spec"`
	Prompt    string    `json:"prompt"`
	NextRunAt time.Time `json:"next_run_at"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskChain records a message chain_id owned by a task so inbound replies on
// that chain can be routed back to the owning task.
type TaskChain struct {
	ChainID   string    `json:"chain_id"`
	TaskID    string    `json:"task_id"`
	PodID     string    `json:"pod_id"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskEventPayload is the structured JSON payload of a task_event message,
// appended to a bot's thread on every task lifecycle transition. TaskID is a
// clean top-level field so downstream consumers (pod archive remapping, task
// cards in the UI) can find it without decoding nested structures.
type TaskEventPayload struct {
	TaskID               string   `json:"task_id"`
	TaskTitle            string   `json:"task_title,omitempty"`
	TaskMode             string   `json:"task_mode,omitempty"`
	Action               string   `json:"action"` // started | completed | closed | reopened | titled
	Summary              string   `json:"summary,omitempty"`
	Output               string   `json:"output,omitempty"`
	Facts                string   `json:"facts,omitempty"`
	RequesterBotID       string   `json:"requester_bot_id,omitempty"`
	RequesterName        string   `json:"requester_name,omitempty"`
	RequesterTaskID      string   `json:"requester_task_id,omitempty"`
	RequesterUnreachable bool     `json:"requester_unreachable,omitempty"`
	CancelledTimers      []string `json:"cancelled_timers,omitempty"`
	HandedOverProcs      []string `json:"handed_over_procs,omitempty"`
}

// TaskCloseOptions configures an explicit user Close of a task. NotifyParent
// opts into reporting the completion back to the parent bot (marking the task
// reported and waking the parent); Summary/Output/Facts describe the deliverable
// when it is reported.
type TaskCloseOptions struct {
	NotifyParent bool   `json:"notify_parent"`
	Summary      string `json:"summary"`
	Output       string `json:"output"`
	Facts        string `json:"facts"`
}

// FormatForPrompt renders a concise human-readable one-line summary of the
// event for inclusion in an LLM prompt. The persisted DB message content stays
// the raw JSON so Slice 4 archive remapping and Slice 5 UI cards can read the
// structured fields directly.
func (p TaskEventPayload) FormatForPrompt() string {
	action := strings.TrimSpace(p.Action)
	if action == "" {
		action = "updated"
	}
	title := strings.TrimSpace(p.TaskTitle)
	if title == "" {
		title = p.TaskID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Task event: task %q %s", title, action)
	if p.TaskID != "" {
		fmt.Fprintf(&b, " (id=%s)", p.TaskID)
	}
	b.WriteString("]")
	if s := strings.TrimSpace(p.Summary); s != "" {
		fmt.Fprintf(&b, " %s", s)
	}
	if o := strings.TrimSpace(p.Output); o != "" {
		fmt.Fprintf(&b, "\nTask output:\n%s", o)
	}
	if f := strings.TrimSpace(p.Facts); f != "" {
		fmt.Fprintf(&b, "\nFacts: %s", f)
	}
	if action == TaskActionCompleted {
		if req := strings.TrimSpace(p.RequesterName); req != "" {
			if rt := strings.TrimSpace(p.RequesterTaskID); rt != "" {
				fmt.Fprintf(&b, "\n[This task just completed. It was requested by peer bot %q (task=%s), which cannot see this thread or the completion card. You MUST now reply to %q by calling send_bot_message(to_bot=%q, reply_to_task=%q, ...) with the complete outcome/deliverable (including any key details, file paths, or findings) so %q can finish its request. If the output above looks truncated or you need the full transcript, call read_task(task_id=%q); if revisions are needed before replying, call send_to_task(task_id=%q). Never invent or replace the task's work.]", req, rt, req, req, rt, req, p.TaskID, p.TaskID)
			} else {
				fmt.Fprintf(&b, "\n[This task just completed. It was requested by peer bot %q, which cannot see this thread or the completion card. You MUST now reply to %q by calling send_bot_message(to_bot=%q, ...) with the complete outcome/deliverable (including any key details, file paths, or findings) so %q can finish its request. If the output above looks truncated or you need the full transcript, call read_task(task_id=%q); if revisions are needed before replying, call send_to_task(task_id=%q). Never invent or replace the task's work.]", req, req, req, req, p.TaskID, p.TaskID)
			}
		} else {
			fmt.Fprintf(&b, "\n[This task just completed. The user already sees this task's completion card (summary, output, and facts) directly above in this thread, so do NOT repeat, quote, or copy-paste the task's deliverable verbatim. Instead, briefly acknowledge, evaluate, or comment on it, consolidate any durable facts into MEMORY.md if warranted, or call send_to_task(task_id=%q) if revisions are needed. Never invent or replace the task's work, and if the output above looks truncated or you need the full transcript, call read_task(task_id=%q).]", p.TaskID, p.TaskID)
			if p.RequesterUnreachable {
				b.WriteString("\nNote: the requesting peer bot is no longer reachable, so do not attempt to reply to it.")
			}
		}
	}
	return b.String()
}

// FormatTaskEventContent renders a task_event message's raw JSON payload as a
// concise human-readable line for prompt building. If the content is not valid
// task_event JSON it is returned unchanged.
func FormatTaskEventContent(raw string) string {
	var p TaskEventPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return raw
	}
	return p.FormatForPrompt()
}

// SkillSource tracks a UI-installed Git skill repository.
type SkillSource struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"` // global | pod
	PodID     string    `json:"pod_id,omitempty"`
	Name      string    `json:"name"`
	RepoURL   string    `json:"repo_url"`
	Ref       string    `json:"ref"`
	LocalPath string    `json:"local_path"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SkillMeta holds parsed SKILL.md frontmatter and resolved sandbox-readable path.
type SkillMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Scope       string `json:"scope"`        // bot | pod | global
	SandboxPath string `json:"sandbox_path"` // path inside pod sandbox (e.g. /workspace/skills/foo/SKILL.md or /opt/ratchet/skills/foo/SKILL.md)
	HostPath    string `json:"host_path,omitempty"`
	Enabled     bool   `json:"enabled"`
}

// PodStateUnknown is the state of a Pod whose sandbox did not answer in time, or failed to. Only what the
// server knows by itself, such as the lock, is in that status; the page keeps the rest that it has.
const PodStateUnknown = "unknown"

// PodVMStatus describes the live container state of a Pod's stateless sandbox.
type PodVMStatus struct {
	PodID            string  `json:"pod_id"`
	PodSlug          string  `json:"pod_slug"`
	State            string  `json:"state"` // reaped | booting | active | idle_grace | locked | unknown
	ContainerName    string  `json:"container_name"`
	ContainerID      string  `json:"container_id,omitempty"`
	Image            string  `json:"image"`
	ActiveTurns      int     `json:"active_turns"`
	UserProcs        int     `json:"user_procs"`
	CPUPercent       float64 `json:"cpu_percent"`                  // 100.0 = 1 full CPU core
	CPUCores         int     `json:"cpu_cores,omitempty"`          // online CPUs available to container
	CPULimit         float64 `json:"cpu_limit,omitempty"`          // max CPU cores: what a running container has, else the configured limit (0 = unlimited)
	MemoryBytes      uint64  `json:"memory_bytes,omitempty"`       // current working-set RAM bytes
	MemoryLimitBytes uint64  `json:"memory_limit_bytes,omitempty"` // cgroup/host memory limit bytes
	MemoryLimitMB    int64   `json:"memory_limit_mb,omitempty"`    // max RAM in MiB, like CPULimit
	// The caps that a running Pod without such a limit has because of its owner's quota.
	QuotaCPUCap      float64       `json:"quota_cpu_cap,omitempty"`
	QuotaMemoryCapMB int64         `json:"quota_memory_cap_mb,omitempty"`
	Processes        []ProcessInfo `json:"processes,omitempty"`
	// Of the live top: newer processes are still being gathered. Processes are the last ones,
	// from so many seconds ago, or none if there were none lately.
	ProcessesPending bool    `json:"processes_pending,omitempty"`
	ProcessesAgeSec  float64 `json:"processes_age_seconds,omitempty"`
	// With ProcessesPending: a process was killed since Processes began to be gathered, and
	// why (and how long ago) the last gathering failed, if none succeeded since.
	ProcessesBeforeKill  bool    `json:"processes_before_kill,omitempty"`
	ProcessesError       string  `json:"processes_error,omitempty"`
	ProcessesErrorAgeSec float64 `json:"processes_error_age_seconds,omitempty"`
	// Of the live top: Processes are the engine's list, as there is none from inside the
	// container. Its PIDs are not those in the container and cannot be killed by.
	ProcessesFromEngine bool `json:"processes_from_engine,omitempty"`

	TmuxActive      bool       `json:"tmux_active,omitempty"`
	Encrypted       bool       `json:"encrypted,omitempty"`
	Locked          bool       `json:"locked,omitempty"`
	UnlockedUntil   *time.Time `json:"unlocked_until,omitempty"`
	AutoLockSeconds int        `json:"auto_lock_seconds,omitempty"`
	SampledAt       *time.Time `json:"sampled_at,omitempty"`
	IdleSince       *time.Time `json:"idle_since,omitempty"`
	// Error, when set, says why the Pod cannot boot (e.g. an encrypted Pod
	// on Podman); the Pod's state and data are otherwise unchanged.
	Error            string `json:"error,omitempty"`
	ImageQuarantined bool   `json:"image_quarantined,omitempty"` // custom sandbox image awaiting admin approval: the Pod will not start
	// BootHeld lists the start-up files this container did not run, because
	// the owner has not approved them (bash approval mode "all").
	BootHeld []BootHeld `json:"boot_held,omitempty"`
}

// PodVolumeUsage reports how much disk a Pod's persistent /workspace volume
// consumes on the container host. It is measured on the raw volume, so for an
// encrypted Pod it is the size of the gocryptfs ciphertext (which needs no
// key and works while the Pod is locked or its container is stopped).
type PodVolumeUsage struct {
	PodID      string `json:"pod_id"`
	VolumeName string `json:"volume_name"`
	// Exists is false when the volume has never been created (the Pod has not
	// booted yet); UsedBytes is then 0 and means "no volume", not "empty".
	Exists bool `json:"exists"`
	// UsedBytes is the disk space allocated to the volume's files (du).
	UsedBytes int64 `json:"used_bytes"`
	// Partial is set when some paths could not be read, so UsedBytes is a
	// lower bound.
	Partial bool `json:"partial,omitempty"`
	// Encrypted is set when the measured volume holds gocryptfs ciphertext.
	Encrypted  bool      `json:"encrypted,omitempty"`
	MeasuredAt time.Time `json:"measured_at"`
	// Cached is set when the result was served from the short server-side
	// cache rather than measured for this request.
	Cached bool `json:"cached,omitempty"`
	// Stale is set when a new measurement was wanted but could not start (the
	// host was busy measuring other volumes), so an older result is served.
	Stale bool `json:"stale,omitempty"`
}

// WebAuthnCredential stores an enrolled FIDO2 / WebAuthn PRF security key for a user.
// WrappedKey holds the user's Vault P-256 private key encrypted with AES-256-GCM
// under the 32-byte hardware-derived WebAuthn PRF (`hmac-secret`) output.
type WebAuthnCredential struct {
	ID               string     `json:"id"`
	User             string     `json:"user"`
	Name             string     `json:"name"`
	CredentialIDB64  string     `json:"credential_id"`               // base64url raw credential ID
	PublicKeyAlg     int        `json:"public_key_alg"`              // COSE alg: -7 (ES256), -8 (EdDSA), -257 (RS256)
	PublicKeyB64     string     `json:"-"`                           // base64 PKIX public key bytes
	PRFSaltB64       string     `json:"-"`                           // base64url 32-byte PRF salt
	WrappedKey       string     `json:"-"`                           // AES-256-GCM wrapped Vault private key under PRF output
	CanLogin         bool       `json:"can_login"`                   // true when this key may authenticate the FIDO2 login session
	VaultEnabled     bool       `json:"vault_enabled"`               // derived: true when WrappedKey is non-empty (a Vault-unlock factor)
	UserVerification string     `json:"user_verification,omitempty"` // "discouraged" (touch-only, default) | "required" (PIN) | "preferred" (legacy)
	SignCount        uint32     `json:"sign_count"`
	Transports       []string   `json:"transports,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
}

// AuthSession is a persistent, revocable FIDO2 login session. TokenHash is the
// SHA-256 hex of the session cookie value and is never serialized to clients.
type AuthSession struct {
	ID           string    `json:"id"`
	TokenHash    string    `json:"-"`
	User         string    `json:"user"`
	CredentialID string    `json:"credential_id,omitempty"`
	UserAgent    string    `json:"user_agent,omitempty"`
	IP           string    `json:"ip,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

// AuthBootstrapToken is a strictly single-use one-time token that bootstraps the
// first admin ("bootstrap"), invites a new tenant user ("invite"), or enrolls a
// recovery FIDO2 passkey for an existing user ("enroll"). TokenHash is the
// SHA-256 hex of the raw token and is never serialized.
type AuthBootstrapToken struct {
	ID                      string `json:"id"`
	TokenHash               string `json:"-"`
	User                    string `json:"user"`    // suggested username for bootstrap/invite, or target user ID for enroll
	Purpose                 string `json:"purpose"` // "bootstrap" | "invite" | "enroll"
	Role                    string `json:"role"`    // "admin" | "user" (for bootstrap/invite)
	InvitedBy               string `json:"invited_by,omitempty"`
	GrantedLLMModelID       string `json:"granted_llm_model_id,omitempty"`
	GrantedVisionLLMModelID string `json:"granted_vision_llm_model_id,omitempty"`
	// Transient display names populated for GET /api/admin/invites (never stored).
	GrantedLLMModelName       string     `json:"granted_llm_model_name,omitempty"`
	GrantedVisionLLMModelName string     `json:"granted_vision_llm_model_name,omitempty"`
	MaxPods                   int        `json:"max_pods,omitempty"`
	MaxRunningPods            int        `json:"max_running_pods,omitempty"`
	MaxTotalCPUs              float64    `json:"max_total_cpus,omitempty"`
	MaxTotalMemoryMB          int64      `json:"max_total_memory_mb,omitempty"`
	CreatedAt                 time.Time  `json:"created_at"`
	ExpiresAt                 time.Time  `json:"expires_at"`
	ConsumedAt                *time.Time `json:"consumed_at,omitempty"`
}

// VaultConfig stores a user's zero-knowledge Vault P-256 ECDH public key (used
// to ECIES-encrypt new Pod DEKs without storing any private key on the server),
// the user's WebAuthn PRF salt, and the Offline Recovery Key wrapped slot.
type VaultConfig struct {
	User               string     `json:"user"`
	PublicKeyB64       string     `json:"public_key_b64"`
	PRFSaltB64         string     `json:"prf_salt_b64"`
	RecoverySaltB64    string     `json:"-"`
	RecoveryWrappedKey string     `json:"-"`
	RecoveryRotatedAt  *time.Time `json:"recovery_rotated_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
}

// ProcessInfo represents either a tracked background job or a live container process.
type ProcessInfo struct {
	ProcID       string     `json:"proc_id,omitempty"`
	PID          int        `json:"pid,omitempty"`
	PPID         int        `json:"ppid,omitempty"`
	User         string     `json:"user,omitempty"`
	State        string     `json:"state,omitempty"` // R, S, D, Z, T, I
	Threads      int        `json:"threads,omitempty"`
	CPUPercent   float64    `json:"cpu_percent"`            // instantaneous delta %CPU (100.0 = 1 core)
	MemPercent   float64    `json:"mem_percent,omitempty"`  // RSS / MemoryLimitBytes * 100
	RSSBytes     uint64     `json:"rss_bytes,omitempty"`    // resident set size in bytes
	CPUTimeSec   float64    `json:"cpu_time_sec,omitempty"` // cumulative utime+stime seconds
	ElapsedSec   int64      `json:"elapsed_sec,omitempty"`  // process uptime in seconds
	BotID        string     `json:"bot_id,omitempty"`
	Command      string     `json:"command"`
	Cwd          string     `json:"cwd,omitempty"`
	Running      bool       `json:"running"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	NotifyOnExit bool       `json:"notify_on_exit,omitempty"`
	LogPath      string     `json:"log_path,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

// BashRequest configures a foreground or background shell command in a Pod sandbox.
type BashRequest struct {
	Pod          Pod
	BotID        string
	BotName      string
	BotEnv       map[string]string
	Command      string
	Cwd          string
	WaitSeconds  int
	Background   bool
	NotifyOnExit bool
}

// BashResult returns foreground execution results or background job metadata.
type BashResult struct {
	Backgrounded bool   `json:"backgrounded"`
	ProcID       string `json:"proc_id,omitempty"`
	LogPath      string `json:"log_path,omitempty"`
	Output       string `json:"output"`
	ExitCode     int    `json:"exit_code"`
}

// ProcessExitNotice is emitted by SandboxManager when a notify_on_exit background process exits.
type ProcessExitNotice struct {
	PodID      string    `json:"pod_id"`
	PodSlug    string    `json:"pod_slug"`
	BotID      string    `json:"bot_id"`
	ProcID     string    `json:"proc_id"`
	Command    string    `json:"command"`
	ExitCode   int       `json:"exit_code"`
	LogPath    string    `json:"log_path"`
	TailOutput string    `json:"tail_output"`
	FinishedAt time.Time `json:"finished_at"`
}

// MonitorRequest configures a background streaming shell monitor in a Pod sandbox.
type MonitorRequest struct {
	Pod            Pod
	BotID          string
	BotEnv         map[string]string
	Command        string
	Description    string
	Cwd            string
	TimeoutSeconds int
	Persistent     bool
}

// MonitorInfo describes one active (or just-started) background shell monitor.
type MonitorInfo struct {
	MonitorID      string    `json:"monitor_id"`
	PodID          string    `json:"pod_id"`
	PodSlug        string    `json:"pod_slug"`
	BotID          string    `json:"bot_id"`
	Description    string    `json:"description"`
	Command        string    `json:"command"`
	Cwd            string    `json:"cwd"`
	Persistent     bool      `json:"persistent"`
	TimeoutSeconds int       `json:"timeout_seconds,omitempty"`
	EventsSent     int       `json:"events_sent"`
	StartedAt      time.Time `json:"started_at"`
}

// MonitorNotice is emitted by SandboxManager whenever a running monitor
// flushes a batched stdout chunk or exits / times out / is rate-stopped.
type MonitorNotice struct {
	MonitorID   string
	PodID       string
	PodSlug     string
	BotID       string
	Description string
	Command     string
	Output      string // batched stdout lines (may be empty on pure exit/timeout)
	StderrTail  string // included only on non-zero exit / failure
	Exited      bool
	TimedOut    bool
	RateStopped bool
	ExitCode    int
}

// WorkspaceEntry is one directory entry in a Pod's /workspace file browser listing.
type WorkspaceEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Empty   bool      `json:"empty,omitempty"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

// WorkspaceFilePreview carries a bounded byte slice of a /workspace file read
// for the File Viewer, plus whether it was truncated to maxBytes.
type WorkspaceFilePreview struct {
	Path      string
	IsDir     bool
	Data      []byte
	TotalSize int64
	Truncated bool
}

// WorkspaceListResponse is returned by GET /api/pods/{podID}/workspace/list.
type WorkspaceListResponse struct {
	Path    string           `json:"path"`
	Entries []WorkspaceEntry `json:"entries"`
}

// WorkspaceFileViewResponse is returned by GET /api/pods/{podID}/workspace/view.
type WorkspaceFileViewResponse struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Kind        string `json:"kind"` // "markdown" | "image" | "video" | "text" | "binary"
	MIME        string `json:"mime"`
	Content     string `json:"content,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
	TotalSize   int64  `json:"total_size"`
	RawURL      string `json:"raw_url"`
	// Mtime is the file modification time; set for stat-only kinds such as
	// "video", whose bytes are never read by the view endpoint.
	Mtime *time.Time `json:"mtime,omitempty"`
}

// WorkspaceFileStat is size/mtime metadata for a /workspace path, obtained
// without reading the file's contents.
type WorkspaceFileStat struct {
	Path    string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

// WorkspaceMovedItem records one relocated /workspace entry from MoveWorkspacePaths.
type WorkspaceMovedItem struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ShowFilePayload is the SSE payload emitted by the agent show_file tool so the
// Web UI opens the File Viewer (or File Browser) scrolled to a section or line range.
type ShowFilePayload struct {
	PodID     string `json:"pod_id"`
	BotID     string `json:"bot_id"`
	Path      string `json:"path"`
	IsDir     bool   `json:"is_dir,omitempty"`
	Anchor    string `json:"anchor,omitempty"`
	Line      int    `json:"line,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// ShowPreviewPayload is the SSE payload emitted by the agent show_preview tool
// so the Web UI opens or updates the Pod Preview pane.
type ShowPreviewPayload struct {
	PodID          string `json:"pod_id"`
	BotID          string `json:"bot_id"`
	Port           int    `json:"port"`
	Path           string `json:"path"`
	Mode           string `json:"mode"`          // "cdp" | "iframe"
	ViewportMode   string `json:"viewport_mode"` // "responsive" | "fixed"
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	Zoom           string `json:"zoom,omitempty"`   // "fit" or percent string (e.g. "100")
	Preset         string `json:"preset,omitempty"` // "mobile" | "tablet" | "laptop" | "desktop"
	BookmarkID     string `json:"bookmark_id,omitempty"`
	BookmarkName   string `json:"bookmark_name,omitempty"`
	ScreenshotPath string `json:"screenshot_path,omitempty"`
}

// WorkspaceChangedPayload is the pod-scoped SSE payload emitted whenever a bot
// tool or HTTP mutation modifies files or directories under /workspace. An
// empty Paths slice signals a wildcard / unknown-scope mutation (e.g. bash or
// archive import) requiring a full workspace refresh.
type WorkspaceChangedPayload struct {
	PodID  string   `json:"pod_id"`
	Paths  []string `json:"paths,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// PodPathDir describes one directory entry on a Pod container's effective PATH.
type PodPathDir struct {
	Path     string `json:"path"`
	RealPath string `json:"real_path,omitempty"`
	Origin   string `json:"origin"` // "mise" | "workspace" | "local" | "system"
	Exists   bool   `json:"exists"`
	Count    int    `json:"count"` // winning (non-shadowed) executables resolved from this dir
}

// PodMiseTool summarizes an installed mise tool reported by `mise ls --json`.
type PodMiseTool struct {
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	RequestedVersion string   `json:"requested_version,omitempty"`
	Active           bool     `json:"active"`
	InstallPath      string   `json:"install_path,omitempty"`
	Source           string   `json:"source,omitempty"`
	Binaries         []string `json:"binaries,omitempty"`
}

// PodBinary describes one executable discovered on a Pod container's PATH.
type PodBinary struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`                // winning PATH entry (<dir>/<name>)
	Dir      string   `json:"dir"`                 // winning PATH directory
	RealPath string   `json:"real_path,omitempty"` // resolved target binary (for mise shims, resolved inside install_path)
	Origin   string   `json:"origin"`              // "mise" | "workspace" | "local" | "system"
	Tool     string   `json:"tool,omitempty"`      // mise tool name (e.g. "docker-cli", "node")
	Version  string   `json:"version,omitempty"`   // mise tool version
	Size     int64    `json:"size,omitempty"`
	ModTime  int64    `json:"mod_time,omitempty"` // unix seconds
	Shadowed []string `json:"shadowed,omitempty"` // lower-precedence PATH entries with the same binary name
}

// PodBinariesResponse is returned by GET /api/pods/{podID}/binaries.
type PodBinariesResponse struct {
	PodID     string        `json:"pod_id"`
	Active    bool          `json:"active"`
	State     string        `json:"state,omitempty"` // "active" | "reaped" | "locked"
	Encrypted bool          `json:"encrypted,omitempty"`
	Locked    bool          `json:"locked,omitempty"`
	Path      string        `json:"path,omitempty"`
	PathDirs  []PodPathDir  `json:"path_dirs"`
	MiseTools []PodMiseTool `json:"mise_tools"`
	Binaries  []PodBinary   `json:"binaries"`
	Truncated bool          `json:"truncated,omitempty"`
}

// SandboxManager manages per-pod stateless Docker containers, volumes, networks, processes, and files.
type SandboxManager interface {
	EnsurePodResources(ctx context.Context, pod Pod) error
	RunBash(ctx context.Context, req BashRequest) (BashResult, error)
	ManageProcess(ctx context.Context, pod Pod, action, procID string, tailLines int) (string, error)
	ReadFile(ctx context.Context, pod Pod, path string, startLine, endLine int) (string, error)
	ReadFileBytes(ctx context.Context, pod Pod, path string, maxBytes int) ([]byte, error)
	WriteFile(ctx context.Context, pod Pod, path, content string) error
	WriteFileBytesIfActive(ctx context.Context, pod Pod, path string, data []byte) (bool, error)
	EditFile(ctx context.Context, pod Pod, path, target, replacement string) error
	// WriteFileExact and EditFileExact fail and change nothing if a link is in the path:
	// for a write that the owner approved, or a rule allowed, for that path only.
	WriteFileExact(ctx context.Context, pod Pod, path, content string) error
	EditFileExact(ctx context.Context, pod Pod, path, target, replacement string) error
	ReadRawFileIfActive(ctx context.Context, pod Pod, path string) (string, bool, error)
	ListWorkspaceDir(ctx context.Context, pod Pod, dirPath string) ([]WorkspaceEntry, error)
	ReadWorkspaceFile(ctx context.Context, pod Pod, path string, maxBytes int) (WorkspaceFilePreview, error)
	// StatWorkspaceFile returns realpath-confined size/mtime metadata for a
	// /workspace path without reading its bytes.
	StatWorkspaceFile(ctx context.Context, pod Pod, path string) (WorkspaceFileStat, error)
	// OpenWorkspaceFileRange streams bytes [offset, offset+length) of a regular
	// /workspace file without buffering it; Close (or ctx cancel) aborts the stream.
	OpenWorkspaceFileRange(ctx context.Context, pod Pod, path string, offset, length int64) (io.ReadCloser, error)
	// ExportWorkspace7z packs /workspace; manifest is the Pod's own (nil: none).
	ExportWorkspace7z(ctx context.Context, pod Pod, manifest []byte, dst io.Writer) error
	// ImportWorkspace7z extracts a .7z archive into /workspace. apply gets the
	// archive's manifest once the upload is complete and before anything is
	// extracted, stores its settings and returns a function that reads the Pod as
	// it is stored now; its error ends the import. From there on the import does
	// not end with ctx. An *ImportPackagesError means that the files are restored.
	ImportWorkspace7z(ctx context.Context, pod Pod, src io.Reader, apply func(ctx context.Context, manifest ArchiveManifest) (PodReader, error)) error
	WriteWorkspaceFile(ctx context.Context, pod Pod, path string, src io.Reader) (int64, error)
	DeleteWorkspacePaths(ctx context.Context, pod Pod, paths []string) ([]string, error)
	RenameWorkspacePath(ctx context.Context, pod Pod, srcPath, newName string) (string, error)
	MoveWorkspacePaths(ctx context.Context, pod Pod, paths []string, destDir string) ([]WorkspaceMovedItem, error)
	ListPodSkillFilesIfActive(ctx context.Context, pod Pod, botName string) ([]SkillFileEntry, bool, error)
	PodStatus(ctx context.Context, pod Pod) (PodVMStatus, error)
	PodTop(ctx context.Context, pod Pod) (PodVMStatus, error)
	ListPodBinaries(ctx context.Context, pod Pod, wake bool) (PodBinariesResponse, error)
	ApplyPodLimits(ctx context.Context, pod Pod) error
	// ChangePodLimits applies a Pod's new CPU and memory limits, if it runs, and stores
	// them with save. On an error nothing is stored: an ErrUserQuotaExceeded if they would
	// take the owner of a running Pod over their quota, or that the engine failed. Only if
	// save stored other limits than pod's can an error come after it: that these were not
	// applied.
	ChangePodLimits(ctx context.Context, pod Pod, save func(ctx context.Context) (Pod, error)) (Pod, error)
	ApplyPodFirewall(ctx context.Context, pod Pod) (liveReloaded bool, needsReset bool, err error)
	// PodFirewallTakenBack says that the policy failed could not be applied, and that the one
	// of pod is stored again. It applies that one, unless another was stored since.
	PodFirewallTakenBack(ctx context.Context, pod Pod, failed *PodEgressPolicy) (needsReset bool, err error)
	KillPodPID(ctx context.Context, pod Pod, pid int, signal string) error
	ResetPodVM(ctx context.Context, pod Pod) error
	RemovePodResources(ctx context.Context, pod Pod, removeVolume bool) error
	RenameBotWorkspace(ctx context.Context, pod Pod, oldName, newName string) error
	BeginTurn(podID string)
	EndTurn(podID string)
	SetExitCallback(fn func(ProcessExitNotice))
	SetVMStatusCallback(fn func(PodVMStatus))
	StartReaper(ctx context.Context)
}

// SkillFileEntry carries raw SKILL.md content read from inside an active Pod container.
type SkillFileEntry struct {
	Scope       string // pod | bot
	SandboxPath string
	Content     string
}

// ToolDefinition is a GBNF-safe OpenAI function tool definition.
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function ToolFunctionSchema `json:"function"`
}

type ToolFunctionSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ChatMessage is an OpenAI-compatible chat message sent to bifrost.
// When ImageURLs is non-empty, the LLM client serializes `content` as an
// OpenAI multimodal array of `text` + `image_url` parts.
type ChatMessage struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ImageURLs        []string   `json:"-"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

// ChatRequest configures a streaming or non-streaming completion request.
type ChatRequest struct {
	Priority        Priority
	UserID          string // tenant user ID for fair per-user LLM slot scheduling
	BotID           string // parent bot ID (for tasks) or bot ID, for usage ledger attribution
	TaskID          string // child task ID when invoked by a task, for usage ledger attribution
	Purpose         string // usage ledger purpose (turn, compaction, vision, task_title, voice_summary, tts_text)
	Model           string
	Target          *LLMTarget `json:"-"` // resolved endpoint+model target (required by llm.Router)
	Messages        []ChatMessage
	Tools           []ToolDefinition
	Temperature     *float64
	MaxTokens       int
	ReasoningEffort string
}

// StreamDelta represents incremental tokens streamed from bifrost.
type StreamDelta struct {
	ContentDelta   string `json:"content_delta,omitempty"`
	ReasoningDelta string `json:"reasoning_delta,omitempty"`
}

// ChatResponse is the assembled assistant message at the end of a completion.
type ChatResponse struct {
	Content             string     `json:"content"`
	ReasoningContent    string     `json:"reasoning_content,omitempty"`
	ToolCalls           []ToolCall `json:"tool_calls,omitempty"`
	FinishReason        string     `json:"finish_reason,omitempty"`
	PromptTokens        int        `json:"prompt_tokens,omitempty"`
	CompletionTokens    int        `json:"completion_tokens,omitempty"`
	CachedPromptTokens  *int       `json:"cached_prompt_tokens,omitempty"` // nil when provider did not report cached prompt tokens
	UsageReported       bool       `json:"-"`                              // true when upstream returned a valid usage block
	UsageUntrusted      bool       `json:"-"`                              // true when upstream returned negative or out-of-range usage counts
	ReachedEndpoint     bool       `json:"-"`                              // true when request reached upstream endpoint (incl. mid-stream cancel/error)
	VisionFallbackError string     `json:"vision_fallback_error,omitempty"`
}

// LLMClient schedules and streams completions against bifrost / llama.cpp.
type LLMClient interface {
	CompleteStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta)) (ChatResponse, error)
}

// SearchResult is one compact item returned from SearXNG.
type SearchResult struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Snippet       string `json:"snippet"`
	Engine        string `json:"engine,omitempty"`
	PublishedDate string `json:"published_date,omitempty"`
}

// FetchResult is the extracted content returned by web_fetch.
type FetchResult struct {
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
	Format     string `json:"format"`
	Content    string `json:"content"`
	TotalChars int    `json:"total_chars"`
	Truncated  bool   `json:"truncated"`
	NextOffset int    `json:"next_offset,omitempty"`
}

// SSEEvent is broadcast to connected Web UI clients for live updates.
// UserID and AdminOnly control server-side tenant filtering and are never
// serialized into the SSE JSON frame.
type SSEEvent struct {
	Type      string `json:"type"` // message_created, token_delta, reasoning_delta, bot_state, pod_vm_status, checkpoint_created, bot_updated, show_file, show_preview, workspace_changed, tts_speak, pods_reordered, bots_reordered, pod_import, account_quota_updated, webhooks_changed
	PodID     string `json:"pod_id,omitempty"`
	BotID     string `json:"bot_id,omitempty"`
	Payload   any    `json:"payload"`
	UserID    string `json:"-"`
	AdminOnly bool   `json:"-"`
}

// PodImportLimit bounds what an import into a Pod does once the upload is
// complete.
const PodImportLimit = time.Hour

// PodImportPayload is the "pod_import" event: how an import ended. It goes to the
// Pod's owner and to who began it. Also the state of an import that can be asked for
// by its id.
type PodImportPayload struct {
	ImportID   string   `json:"import_id,omitempty"`
	State      string   `json:"state"` // running or ended
	PodID      string   `json:"pod_id"`
	Name       string   `json:"name"`
	ClientLeft bool     `json:"client_left"` // nobody got the answer to the request
	Restored   bool     `json:"restored"`
	Removed    bool     `json:"removed"` // it failed, and the new Pod was removed
	Error      string   `json:"error,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// TTSSpeakPayload is broadcast as an SSE "tts_speak" event whenever an actor
// turn emits an inline <voice>...</voice> spoken cue (or a post-turn fallback
// summary when TTS is enabled on the bot and no <voice> tag was emitted).
type TTSSpeakPayload struct {
	ID    int64  `json:"id,omitempty"`
	Text  string `json:"text"`
	Voice string `json:"voice,omitempty"`
	Tone  string `json:"tone,omitempty"`
	Phase string `json:"phase,omitempty"` // "opening" | "interim" | "followup" | "fallback" | "read"
	Seq   int64  `json:"seq,omitempty"`
	TS    string `json:"ts,omitempty"` // RFC 3339 UTC creation timestamp for client live-only staleness filtering
}

// SpeechEvent is a persisted spoken statement emitted by a bot via TTS.
type SpeechEvent struct {
	ID        int64     `json:"id"`
	BotID     string    `json:"bot_id"`
	PodID     string    `json:"pod_id"`
	Text      string    `json:"text"`
	Voice     string    `json:"voice,omitempty"`
	Tone      string    `json:"tone,omitempty"`
	Phase     string    `json:"phase,omitempty"` // "opening" | "interim" | "followup" | "fallback" | "read"
	Seq       int64     `json:"seq,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// StoreBusyTimeout is how long the Store waits for another process that writes to the
// database, before it gives up with SQLITE_BUSY. A write that fails can leave a message
// in the chat for which no bot is woken, so it is long.
const StoreBusyTimeout = 30 * time.Second

// StoreWriteTimeout is for the context of a write that has to be bounded: a shorter one
// than StoreBusyTimeout would end the wait before that does.
const StoreWriteTimeout = StoreBusyTimeout + 10*time.Second

// Store persists all Control Plane entities in SQLite (WAL + FTS5).
type Store interface {
	Close() error

	// Users & Multi-Tenant Membership
	CreateUser(ctx context.Context, u User) (User, error)
	GetUser(ctx context.Context, id string) (User, error)
	GetUserByUsername(ctx context.Context, username string) (User, error)
	EnsureUser(ctx context.Context, id, username, role string) (User, error)
	ListUsers(ctx context.Context) ([]User, error)
	// EditUser writes the settings that edit names, and no others, as EditPod does.
	// activeAdmins counts the admins that are not disabled, at that moment too.
	EditUser(ctx context.Context, id string, edit func(current User, activeAdmins int) (UserChange, error)) (before, after User, err error)
	CountUsers(ctx context.Context) (int, error)
	CountActiveAdmins(ctx context.Context) (int, error)
	GetFirstActiveAdmin(ctx context.Context) (User, error)

	// Pod membership (future-proof multi-user Pod ACL seam)
	SetPodMember(ctx context.Context, podID, userID string, role PodRole) error
	RemovePodMember(ctx context.Context, podID, userID string) error
	GetPodMemberRole(ctx context.Context, podID, userID string) (PodRole, error)
	ListPodMembers(ctx context.Context, podID string) ([]PodMember, error)
	CheckPodAccess(ctx context.Context, userID, podID string, minRole PodRole) (bool, error)

	// Pods
	CreatePod(ctx context.Context, pod Pod) (Pod, error)
	GetPod(ctx context.Context, id string) (Pod, error)
	GetPodBySlug(ctx context.Context, slug string) (Pod, error)
	GetPodBySlugForUser(ctx context.Context, userID, slug string) (Pod, error)
	GetPodBySlugOrID(ctx context.Context, ref string) (Pod, error)
	GetPodBySlugOrIDForUser(ctx context.Context, userID, ref string) (Pod, error)
	ListPods(ctx context.Context) ([]Pod, error)
	ListPodsForUser(ctx context.Context, userID string) ([]Pod, error)
	CountPodsByOwner(ctx context.Context, ownerUserID string) (int, error)
	// EditPod writes the settings that edit names, and no others. edit gets the Pod as it
	// is stored at that moment, and nothing changes it before the write; edit must not call
	// the store. An error of edit is returned, and nothing is written. before is the Pod
	// that edit got, after what is stored then.
	EditPod(ctx context.Context, podID string, edit func(current Pod) (PodChange, error)) (before, after Pod, err error)
	SetPodSandboxImage(ctx context.Context, podID, image, setBy string) (Pod, error)
	DeletePod(ctx context.Context, id string) error
	IsPodPrivilegedActive(podID string) bool
	ReorderPods(ctx context.Context, podIDs []string) error
	ReorderPodsForUser(ctx context.Context, userID string, podIDs []string) error

	// Bots
	CreateBot(ctx context.Context, bot Bot) (Bot, error)
	GetBot(ctx context.Context, id string) (Bot, error)
	GetBotByPodAndName(ctx context.Context, podID, name string) (Bot, error)
	ListBotsByPod(ctx context.Context, podID string) ([]Bot, error)
	ListAllBots(ctx context.Context) ([]Bot, error)
	// EditBot writes the settings that edit names, and no others, as EditPod does.
	EditBot(ctx context.Context, botID string, edit func(current Bot) (BotChange, error)) (before, after Bot, err error)
	UpdateBotState(ctx context.Context, botID, state string) error
	SetBotActiveCheckpoint(ctx context.Context, botID, checkpointID string) error
	DeleteBot(ctx context.Context, id string) error
	ReorderPodBots(ctx context.Context, podID string, botIDs []string) error

	// Bot tasks (Slice 2). Tasks are child rows of a parent Bot.
	CreateTask(ctx context.Context, task Bot) (Bot, error)
	// RestoreTask inserts a fully-populated task row during Pod archive restore,
	// preserving task_seq, status, closed_at, result and snapshot, remapping
	// parent_bot_id, and bumping the parent's next_task_seq so restored seqs are
	// never reused by tasks created after restore.
	RestoreTask(ctx context.Context, task Bot) (Bot, error)
	ListTasksByParent(ctx context.Context, parentBotID string) ([]Bot, error)
	ListTasksByPod(ctx context.Context, podID string) ([]Bot, error)
	// UpdateTaskMetadata sets a task's title and description together with
	// their manual (user-pinned) flags.
	UpdateTaskMetadata(ctx context.Context, taskID, title string, titleManual bool, description string, descriptionManual bool) (Bot, error)
	UpdateTaskTitle(ctx context.Context, taskID, title string, manual bool) (Bot, error)
	// UpdateTaskAutoMetadata atomically fills in auto-inferred metadata: title
	// is written only when non-empty and the stored title is blank and not
	// manually pinned; likewise for description. It reports which fields
	// actually changed.
	UpdateTaskAutoMetadata(ctx context.Context, taskID, title, description string) (updated Bot, titleChanged, descriptionChanged bool, err error)
	// PatchTaskMetadata applies a manual (user) edit atomically: nil fields are
	// left untouched (value and manual flag); a provided field is trimmed and
	// pinned manual unless both the stored and new values are blank. It reports
	// whether the title changed to a different non-empty value.
	PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (updated Bot, titleChanged bool, err error)
	CloseTask(ctx context.Context, taskID, result string) (Bot, error)
	// CompleteTask closes an open task, cancels its schedules and stores the report
	// to its parent, all or nothing. It returns the stored messages.
	CompleteTask(ctx context.Context, c TaskCompletion) ([]Message, error)
	MarkTaskReportedToParent(ctx context.Context, taskID string) error
	ReopenTask(ctx context.Context, taskID string) (Bot, error)
	SetTaskContextSnapshot(ctx context.Context, taskID, snapshot string) (Bot, error)
	SetTaskFallbackNoticedKey(ctx context.Context, taskID, key string) error
	SetTaskHoldsParentContext(ctx context.Context, taskID string) error

	// Task chains (Slice 2).
	RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error
	LookupTaskByChain(ctx context.Context, chainID string) (Bot, error)
	ListTaskChainsByPod(ctx context.Context, podID string) ([]TaskChain, error)

	// Messages & FTS5
	AppendMessage(ctx context.Context, msg Message) (Message, error)
	ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]Message, error)
	ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]Message, error)
	ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]Message, error)
	SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]Message, error)
	// SearchBotHistory returns a bot's messages within an optional seq range,
	// optionally filtered by a case-insensitive text query, bounded by limit.
	// Encrypted Pods are decrypted in Go; locked Pods return ErrPodLocked.
	SearchBotHistory(ctx context.Context, botID string, startSeq, endSeq int64, limit int, query string) ([]Message, error)

	// Speech history
	AppendSpeechEvent(ctx context.Context, ev SpeechEvent) (SpeechEvent, error)
	ListSpeechEvents(ctx context.Context, botID string, beforeID int64, limit int) ([]SpeechEvent, error)

	// Checkpoints
	CreateCheckpoint(ctx context.Context, cp Checkpoint) (Checkpoint, error)
	GetCheckpoint(ctx context.Context, id string) (Checkpoint, error)
	ListCheckpoints(ctx context.Context, botID string) ([]Checkpoint, error)

	// Mailbox
	EnqueueMailbox(ctx context.Context, ev MailboxEvent) (MailboxEvent, error)
	ClaimNextMailbox(ctx context.Context, botID string) (*MailboxEvent, error)
	DrainPendingMailbox(ctx context.Context, botID string) ([]MailboxEvent, error)
	UpdateMailboxStatus(ctx context.Context, id, status string) error
	DeleteAdmittingMailboxEvent(ctx context.Context, id string) error
	ListPausedMailbox(ctx context.Context, botID string) ([]MailboxEvent, error)
	ResumePausedMailbox(ctx context.Context, botID string) (int, error)
	ListBudgetPausedMailbox(ctx context.Context, botID string) ([]MailboxEvent, error)
	ResumeBudgetPausedMailbox(ctx context.Context, botID string) (int, error)
	ListBotsWithPendingMailbox(ctx context.Context) ([]string, error)
	ListProcessingMailboxEvents(ctx context.Context) ([]MailboxEvent, error)
	ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]MailboxEvent, error)

	// Webhooks
	CreateWebhook(ctx context.Context, wh Webhook) (Webhook, error)
	GetWebhook(ctx context.Context, id string) (Webhook, error)
	GetWebhookBySlug(ctx context.Context, slug string) (Webhook, error)
	ListWebhooksByPod(ctx context.Context, podID string) ([]Webhook, error)
	// EditWebhook writes the settings that edit names, and no others, as EditPod does.
	EditWebhook(ctx context.Context, id string, edit func(current Webhook) (WebhookChange, error)) (before, after Webhook, err error)
	TouchWebhookTriggered(ctx context.Context, id string, at time.Time) error
	DeleteWebhook(ctx context.Context, id string) error

	// Schedules
	CreateSchedule(ctx context.Context, sc Schedule) (Schedule, error)
	GetSchedule(ctx context.Context, id string) (Schedule, error)
	ListSchedulesByBot(ctx context.Context, botID string) ([]Schedule, error)
	ListDueSchedules(ctx context.Context, now time.Time) ([]Schedule, error)
	UpdateScheduleAfterRun(ctx context.Context, id string, nextRun time.Time, enabled bool) error
	CancelSchedule(ctx context.Context, id, botID string) error
	// CancelSchedulesByBot cancels every enabled schedule owned by botID and
	// returns the cancelled schedules for reporting (prompts redacted when the
	// Pod is locked).
	CancelSchedulesByBot(ctx context.Context, botID string) ([]Schedule, error)

	// Skill Sources & Cache
	CreateSkillSource(ctx context.Context, src SkillSource) (SkillSource, error)
	GetSkillSource(ctx context.Context, id string) (SkillSource, error)
	ListSkillSources(ctx context.Context, scope, podID string) ([]SkillSource, error)
	TouchSkillSource(ctx context.Context, id string, at time.Time) error
	DeleteSkillSource(ctx context.Context, id string) error
	SaveCachedMemory(ctx context.Context, botID, content string) error
	GetCachedMemory(ctx context.Context, botID string) (string, error)
	SaveCachedPodSkills(ctx context.Context, podID, botName string, skills []SkillMeta) error
	GetCachedPodSkills(ctx context.Context, podID, botName string) ([]SkillMeta, error)

	// User Settings (account-level optional image generation & default LLM)
	GetUserSettings(ctx context.Context, user string) (*UserSettings, error)
	// EditUserSettings writes the settings that edit names, and no others, as EditPod does.
	// A user who has none stored yet has empty ones, and a row with the first that is named.
	EditUserSettings(ctx context.Context, user string, edit func(current UserSettings) (UserSettingsChange, error)) (before, after UserSettings, err error)
	SetUserDefaultLLMModel(ctx context.Context, user, modelRowID string) error
	SetUserDefaultVisionLLMModel(ctx context.Context, user, modelRowID string) error

	// Per-User LLM Endpoints & Models
	CreateLLMEndpoint(ctx context.Context, ep LLMEndpoint) (LLMEndpoint, error)
	CreateLLMEndpointWithLimit(ctx context.Context, ep LLMEndpoint, maxPerUser int) (LLMEndpoint, error)
	GetLLMEndpoint(ctx context.Context, id string) (LLMEndpoint, error)
	GetLLMEndpointForOwner(ctx context.Context, ownerUserID, id string) (LLMEndpoint, error)
	ListLLMEndpointsByOwner(ctx context.Context, ownerUserID string) ([]LLMEndpoint, error)
	// EditLLMEndpoint writes the settings that edit names, and no others, as EditPod does.
	EditLLMEndpoint(ctx context.Context, ownerUserID, id string, edit func(current LLMEndpoint) (LLMEndpointChange, error)) (before, after LLMEndpoint, err error)
	UpdateLLMEndpointTestResult(ctx context.Context, id, status, errMsg string, at time.Time) error
	DeleteLLMEndpoint(ctx context.Context, ownerUserID, id string, resetBots bool) error
	CreateLLMModel(ctx context.Context, m LLMModel) (LLMModel, error)
	CreateLLMModelWithLimit(ctx context.Context, m LLMModel, maxPerEndpoint int) (LLMModel, error)
	GetLLMModel(ctx context.Context, id string) (LLMModel, error)
	GetLLMModelForOwner(ctx context.Context, ownerUserID, id string) (LLMModel, error)
	ListLLMModelsByOwner(ctx context.Context, ownerUserID string) ([]LLMModel, error)
	ListLLMModelsByEndpoint(ctx context.Context, endpointID string) ([]LLMModel, error)
	// EditLLMModel writes the settings that edit names, and no others, as EditPod does.
	EditLLMModel(ctx context.Context, ownerUserID, id string, edit func(current LLMModel) (LLMModelChange, error)) (before, after LLMModel, err error)
	UpdateLLMModelTestResult(ctx context.Context, id, status, testJSON string, supportsTools, supportsVision *bool, at time.Time) error
	DeleteLLMModel(ctx context.Context, ownerUserID, id string, resetBots bool) error
	GrantLLMModel(ctx context.Context, granteeUserID, grantorUserID, llmModelID string) (UserLLMGrant, error)
	UpdateLLMGrantBudget(ctx context.Context, grantorUserID, llmModelID, granteeUserID string, tokenLimit int64, budgetPeriod string) (UserLLMGrant, error)
	GrantLLMModelToAllActiveUsers(ctx context.Context, grantorUserID, llmModelID string) ([]string, error)
	ApplyInviteLLMGrantIfLive(ctx context.Context, granteeUserID, grantorUserID, llmModelID, purpose string) (bool, error)
	RevokeLLMModelGrant(ctx context.Context, grantorUserID, llmModelID, granteeUserID string) error
	RevokeLLMGrantByID(ctx context.Context, grantorUserID, grantID string) (string, error)
	ListLLMGrantsForGrantee(ctx context.Context, granteeUserID string) ([]UserLLMGrant, error)
	ListLLMGrantsByGrantor(ctx context.Context, grantorUserID string) ([]AdminGrantorGrantInfo, error)
	ListLLMGrantsForModel(ctx context.Context, grantorUserID, llmModelID string) ([]LLMModelGrantInfo, error)
	ListLLMGrantsForEndpoint(ctx context.Context, grantorUserID, endpointID string) ([]LLMModelGrantInfo, error)
	ListLLMGranteeUserIDsForModel(ctx context.Context, modelRowID string) ([]string, error)
	ListLLMGranteeUserIDsForEndpoint(ctx context.Context, endpointID string) ([]string, error)
	ListLLMGranteeUserIDsForGrantor(ctx context.Context, grantorUserID string) ([]string, error)
	ListAccessibleLLMModels(ctx context.Context, userID string) ([]AccessibleLLMModel, error)
	GetAccessibleLLMModel(ctx context.Context, userID, modelRowID string) (*AccessibleLLMModel, error)
	ListBotsUsingLLMModel(ctx context.Context, ownerUserID, modelRowID string) ([]LLMBotReference, error)
	ListBotsUsingLLMEndpoint(ctx context.Context, ownerUserID, endpointID string) ([]LLMBotReference, error)
	HasSealedSecrets(ctx context.Context) (bool, error)
	CountLLMEndpointsAndModels(ctx context.Context) (endpoints int, models int, err error)

	// Token Usage Ledger (raw 30-day rows + permanent UTC daily rollups) & Grant Budgets
	InsertLLMUsageBatch(ctx context.Context, events []LLMUsageEvent) error
	QueryUserLLMUsage(ctx context.Context, q LLMUsageQuery) (LLMUsageStoreReport, error)
	QueryGrantPeriodSpend(ctx context.Context, spenderUserID, llmModelID, fromDay, toDay string) (int64, error)
	QueryOwnerSharedLLMUsage(ctx context.Context, q OwnerSharedLLMUsageQuery) (OwnerSharedLLMUsageStoreReport, error)
	RollupLLMUsage(ctx context.Context, now time.Time) (LLMUsageRollupResult, error)
	RecordBudgetNoticeOnce(ctx context.Context, ownerUserID, granteeUserID, llmModelID, periodKey, threshold string, used, limit int64, sentAt time.Time) (bool, error)
	ClearBudgetNoticesForGrantPeriod(ctx context.Context, granteeUserID, llmModelID, periodKey string) error
	ListActiveBudgetNoticesForOwner(ctx context.Context, ownerUserID string, periodKeys []string) ([]LLMBudgetNotice, error)
	UpsertBotBudgetPause(ctx context.Context, pause BotBudgetPause) error
	GetBotBudgetPause(ctx context.Context, botID string) (*BotBudgetPause, error)
	DeleteBotBudgetPause(ctx context.Context, botID string) error
	// ReplaceBotBudgetPause stores next in place of prev, as that was read. It does nothing,
	// and returns false, if the pause has ended or was changed since.
	ReplaceBotBudgetPause(ctx context.Context, prev, next BotBudgetPause) (bool, error)
	// EndBudgetPause deletes a bot's pause and queues the events parked for it, together,
	// and returns how many those are. It does nothing, and returns false, if the pause is
	// not as it was read any more.
	EndBudgetPause(ctx context.Context, pause BotBudgetPause) (events int, ended bool, err error)
	ListBotBudgetPauses(ctx context.Context) ([]BotBudgetPause, error)
	ListBotBudgetPausesByGrant(ctx context.Context, spenderUserID, llmModelID string) ([]BotBudgetPause, error)
	ListBotBudgetPausesByPod(ctx context.Context, podID string) ([]BotBudgetPause, error)

	// Push Notifications (Android UnifiedPush devices & single-use pairing codes)
	CreatePushPairCode(ctx context.Context, code PushPairCode) (PushPairCode, error)
	ConsumePushPairCode(ctx context.Context, codeHash string) (PushPairCode, error)
	PruneExpiredPushPairCodes(ctx context.Context) (int, error)
	CreatePushDevice(ctx context.Context, dev PushDevice) (PushDevice, error)
	GetPushDevice(ctx context.Context, id string) (PushDevice, error)
	ListPushDevicesByUser(ctx context.Context, user string) ([]PushDevice, error)
	ListActivePushDevices(ctx context.Context) ([]PushDevice, error)
	// EditPushDevice writes the settings that edit names, and no others, as EditPod does.
	EditPushDevice(ctx context.Context, id string, edit func(current PushDevice) (PushDeviceChange, error)) (before, after PushDevice, err error)
	MarkPushDeviceResult(ctx context.Context, id, status, lastError string, sentAt *time.Time) error
	UpdatePushDeviceLatestEvent(ctx context.Context, id, lastEventID string, lastEventAt time.Time, lastPayloadJSON string) error
	DeletePushDevice(ctx context.Context, id string) error

	// SSH Access (workstation pairing codes, clients & authorized keys)
	CreateSSHPairCode(ctx context.Context, code SSHPairCode) (SSHPairCode, error)
	ConsumeSSHPairCode(ctx context.Context, codeHash string, now time.Time) (SSHPairCode, error)
	CreateSSHClient(ctx context.Context, client SSHClient) (SSHClient, error)
	GetSSHClient(ctx context.Context, id string) (SSHClient, error)
	ListSSHClientsByUser(ctx context.Context, userID string) ([]SSHClient, error)
	TouchSSHClient(ctx context.Context, id string, at time.Time) error
	DeleteSSHClient(ctx context.Context, id string) error
	CreateSSHAuthorizedKey(ctx context.Context, key SSHAuthorizedKey) (SSHAuthorizedKey, error)
	GetSSHAuthorizedKey(ctx context.Context, id string) (SSHAuthorizedKey, error)
	GetSSHAuthorizedKeyByFingerprint(ctx context.Context, userID, fingerprint string) (SSHAuthorizedKey, error)
	ListSSHAuthorizedKeys(ctx context.Context, userID string) ([]SSHAuthorizedKey, error)
	DeleteSSHAuthorizedKey(ctx context.Context, id string) error

	// Security (Zero-Knowledge Vault: WebAuthn PRF hardware keys & Offline Recovery Key slot).
	// Every write here is atomic and bound to the Vault it was authorized
	// against; the unconditional upsert/delete of a Vault row exist only on the
	// SQLite store, for tests and the admin vault-reset CLI.
	GetVaultConfig(ctx context.Context, user string) (*VaultConfig, error)
	// DeleteVaultConfigIfOrphan drops the Vault only if nothing can unlock it
	// and no encrypted Pod needs it, atomically.
	DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error)
	// RotateVaultRecoveryKey replaces the recovery slot only while the user's
	// Vault still has public key vaultPubB64 (ErrVaultChanged otherwise).
	RotateVaultRecoveryKey(ctx context.Context, user, vaultPubB64, recoverySaltB64, recoveryWrappedKey string, rotatedAt time.Time) error
	// CreateVaultWithCredential and CreateVaultForCredential create a Vault
	// atomically with its first PRF slot and fail (changing nothing) if the
	// user already has one.
	CreateVaultWithCredential(ctx context.Context, cfg VaultConfig, cred WebAuthnCredential) (WebAuthnCredential, error)
	CreateVaultForCredential(ctx context.Context, cfg VaultConfig, id, wrappedKey, prfSaltB64 string) error
	CreateWebAuthnCredential(ctx context.Context, cred WebAuthnCredential) (WebAuthnCredential, error)
	ListWebAuthnCredentials(ctx context.Context, user string) ([]WebAuthnCredential, error)
	GetWebAuthnCredentialByCredID(ctx context.Context, credIDB64 string) (WebAuthnCredential, error)
	UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, usedAt time.Time) error
	UpdateWebAuthnCredentialSlot(ctx context.Context, id, wrappedKey, userVerification string) error
	// EnableWebAuthnCredentialVault and CreateWebAuthnCredentialInVault fail
	// with ErrVaultChanged unless vaultPubB64 is the user's current Vault.
	EnableWebAuthnCredentialVault(ctx context.Context, id, user, wrappedKey, prfSaltB64, vaultPubB64 string) error
	CreateWebAuthnCredentialInVault(ctx context.Context, cred WebAuthnCredential, vaultPubB64 string) (WebAuthnCredential, error)
	DeleteWebAuthnCredential(ctx context.Context, id, user string) error
	// DeleteWebAuthnCredentialGuarded deletes a key and enforces the Vault
	// invariants in one transaction (see the SQLite implementation).
	DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, vaultPubB64 string) (vaultDropped bool, err error)

	// FIDO2 login sessions
	CreateAuthSession(ctx context.Context, s AuthSession) (AuthSession, error)
	GetAuthSessionByTokenHash(ctx context.Context, tokenHash string) (AuthSession, error)
	TouchAuthSession(ctx context.Context, id string, at time.Time) error
	ListAuthSessions(ctx context.Context, user string) ([]AuthSession, error)
	DeleteAuthSession(ctx context.Context, id, user string) error
	DeleteAllAuthSessions(ctx context.Context, user string) error
	DeleteOtherAuthSessions(ctx context.Context, user, currentID string) error
	PruneExpiredAuthSessions(ctx context.Context) (int, error)

	// FIDO2 bootstrap/invite tokens & login credentials
	CreateBootstrapToken(ctx context.Context, t AuthBootstrapToken) (AuthBootstrapToken, error)
	GetBootstrapTokenByHash(ctx context.Context, tokenHash string) (AuthBootstrapToken, error)
	ConsumeBootstrapToken(ctx context.Context, tokenHash string, now time.Time) (AuthBootstrapToken, error)
	ReleaseBootstrapToken(ctx context.Context, tokenHash string, consumedAt time.Time) error
	ListPendingBootstrapTokens(ctx context.Context, now time.Time) ([]AuthBootstrapToken, error)
	DeleteBootstrapToken(ctx context.Context, id string) error
	ListLoginCredentials(ctx context.Context) ([]WebAuthnCredential, error)
	ListLoginCredentialsForUser(ctx context.Context, user string) ([]WebAuthnCredential, error)
	CountLoginCredentials(ctx context.Context) (int, error)
	GetLoginOwnerUser(ctx context.Context) (string, error)
	SetWebAuthnCredentialCanLogin(ctx context.Context, credID string, canLogin bool) error

	// MigrateEncryptedPod re-encrypts legacy plaintext rows for an encrypted Pod
	// and scrubs its FTS entries. No-op for unencrypted Pods; requires an
	// unlocked DEK (returns ErrPodLocked while locked).
	MigrateEncryptedPod(ctx context.Context, podID string) error
}
