package model

import (
	"time"

	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// MeResponse is returned by GET /api/me.
type MeResponse struct {
	User                      string  `json:"user"`
	Username                  string  `json:"username,omitempty"`
	DisplayName               string  `json:"display_name,omitempty"`
	Email                     string  `json:"email,omitempty"`
	Role                      string  `json:"role,omitempty"`
	MaxPods                   int     `json:"max_pods,omitempty"`
	MaxRunningPods            int     `json:"max_running_pods,omitempty"`
	MaxTotalCPUs              float64 `json:"max_total_cpus,omitempty"`
	MaxTotalMemoryMB          int64   `json:"max_total_memory_mb,omitempty"`
	AuthMode                  string  `json:"auth_mode"`
	SearXNGEnabled            bool    `json:"searxng_enabled"`
	STTEnabled                bool    `json:"stt_enabled"`
	STTModel                  string  `json:"stt_model,omitempty"`
	TTSEnabled                bool    `json:"tts_enabled"`
	TTSDefaultVoice           string  `json:"tts_default_voice,omitempty"`
	DefaultModel              string  `json:"default_model"`
	VisionModel               string  `json:"vision_model,omitempty"`
	LLMBaseURL                string  `json:"llm_base_url"`
	DefaultLLMModelID         string  `json:"default_llm_model_id"`
	DefaultLLMModelName       string  `json:"default_llm_model_name"`
	DefaultVisionLLMModelID   string  `json:"default_vision_llm_model_id"`
	DefaultVisionLLMModelName string  `json:"default_vision_llm_model_name"`
	LLMModelCount             int     `json:"llm_model_count"`
	LLMReady                  bool    `json:"llm_ready"`
	AllowPrivateLLMEndpoints  bool    `json:"allow_private_llm_endpoints"`
	MaxBotHops                int     `json:"max_bot_hops"`
	DefaultPodCPUs            float64 `json:"default_pod_cpus,omitempty"`
	DefaultPodMemoryMB        int64   `json:"default_pod_memory_mb,omitempty"`
	MaxPodCPUs                float64 `json:"max_pod_cpus,omitempty"`
	MaxPodMemoryMB            int64   `json:"max_pod_memory_mb,omitempty"`
	DefaultAutoLockSeconds    int     `json:"default_auto_lock_seconds"`
	HasUnlockFactors          bool    `json:"has_unlock_factors"`
	VaultInitialized          bool    `json:"vault_initialized"`
	WebAuthnCount             int     `json:"webauthn_count"`
	VaultKeyCount             int     `json:"vault_key_count"` // credentials with a Vault slot; the rest are login-only passkeys
	ImageGenEnabled           bool    `json:"image_gen_enabled"`
	ImageGenModel             string  `json:"image_gen_model,omitempty"`
	AvatarShadersEnabled      bool    `json:"avatar_shaders_enabled"`
	PreviewEnabled            bool    `json:"preview_enabled"`         // Pod Preview is configured (RATCHET_PREVIEW_DOMAIN)
	PodPreviewEnabled         bool    `json:"pod_preview_enabled"`     // Native <iframe> & standalone tab preview enabled (RATCHET_PREVIEW_DOMAIN)
	PodPreviewCDPEnabled      bool    `json:"pod_preview_cdp_enabled"` // Live Headless Chrome CDP preview enabled
	MatrixEnabled             bool    `json:"matrix_enabled"`          // Matrix bridge is on (RATCHET_MATRIX_ENABLED); when false the UI shows nothing about Matrix
	// EncryptedPodsUnavailable, when set, is why new encrypted Pods cannot be
	// created on this container host (SELinux); empty when they can.
	EncryptedPodsUnavailable string `json:"encrypted_pods_unavailable,omitempty"`
}

// APIConfig is returned by GET /api/config to advertise server capabilities.
type APIConfig struct {
	PodPreviewEnabled    bool `json:"pod_preview_enabled"`     // true when RATCHET_PREVIEW_DOMAIN != "" (native <iframe> & standalone tab)
	PodPreviewCDPEnabled bool `json:"pod_preview_cdp_enabled"` // true when Docker/sandbox Live Chrome CDP preview is available
}

// AccountProfileResponse is returned by GET/PUT /api/account/profile.
type AccountProfileResponse struct {
	ID               string  `json:"id"`
	Username         string  `json:"username"`
	DisplayName      string  `json:"display_name"`
	Email            string  `json:"email"`
	Role             string  `json:"role"`
	MaxPods          int     `json:"max_pods"`
	MaxRunningPods   int     `json:"max_running_pods"`
	MaxTotalCPUs     float64 `json:"max_total_cpus"`
	MaxTotalMemoryMB int64   `json:"max_total_memory_mb"`
}

// AccountProfileUpdateRequest is sent to PUT /api/account/profile.
type AccountProfileUpdateRequest struct {
	// Username is read-only for the account itself: omit it, or send the
	// current value. Admins rename accounts via AdminUpdateUserRequest.
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
}

// AdminUserSummary is returned by GET /api/admin/users.
type AdminUserSummary struct {
	User
	PodCount              int `json:"pod_count"`
	SessionCount          int `json:"session_count"`
	CredentialCount       int `json:"credential_count"`
	SharedLLMGranteeCount int `json:"shared_llm_grantee_count"`
}

// AdminUpdateUserRequest is sent to PUT /api/admin/users/{id}.
type AdminUpdateUserRequest struct {
	Username                 *string  `json:"username,omitempty"`
	Role                     *string  `json:"role,omitempty"`
	Disabled                 *bool    `json:"disabled,omitempty"`
	AllowPrivateLLMEndpoints *bool    `json:"allow_private_llm_endpoints,omitempty"`
	MaxPods                  *int     `json:"max_pods,omitempty"`
	MaxRunningPods           *int     `json:"max_running_pods,omitempty"`
	MaxTotalCPUs             *float64 `json:"max_total_cpus,omitempty"`
	MaxTotalMemoryMB         *int64   `json:"max_total_memory_mb,omitempty"`
}

// AdminCreateInviteRequest is sent to POST /api/admin/invites.
type AdminCreateInviteRequest struct {
	Username                string  `json:"username,omitempty"`
	Role                    string  `json:"role,omitempty"` // "user" (default) | "admin"
	TTLSeconds              int     `json:"ttl_seconds,omitempty"`
	GrantedLLMModelID       string  `json:"granted_llm_model_id,omitempty"`
	GrantedVisionLLMModelID string  `json:"granted_vision_llm_model_id,omitempty"`
	MaxPods                 int     `json:"max_pods,omitempty"`
	MaxRunningPods          int     `json:"max_running_pods,omitempty"`
	MaxTotalCPUs            float64 `json:"max_total_cpus,omitempty"`
	MaxTotalMemoryMB        int64   `json:"max_total_memory_mb,omitempty"`
}

// AdminInviteResponse is returned by POST /api/admin/invites and POST /api/admin/users/{id}/recovery-link.
type AdminInviteResponse struct {
	ID                        string    `json:"id"`
	Purpose                   string    `json:"purpose"`
	Username                  string    `json:"username,omitempty"`
	Role                      string    `json:"role,omitempty"`
	Token                     string    `json:"token"`
	URL                       string    `json:"url"`
	ExpiresAt                 time.Time `json:"expires_at"`
	GrantedLLMModelID         string    `json:"granted_llm_model_id,omitempty"`
	GrantedLLMModelName       string    `json:"granted_llm_model_name,omitempty"`
	GrantedVisionLLMModelID   string    `json:"granted_vision_llm_model_id,omitempty"`
	GrantedVisionLLMModelName string    `json:"granted_vision_llm_model_name,omitempty"`
	MaxPods                   int       `json:"max_pods,omitempty"`
	MaxRunningPods            int       `json:"max_running_pods,omitempty"`
	MaxTotalCPUs              float64   `json:"max_total_cpus,omitempty"`
	MaxTotalMemoryMB          int64     `json:"max_total_memory_mb,omitempty"`
}

// AccountImageSettingsResponse is returned by GET/PUT /api/account/image-settings.
type AccountImageSettingsResponse struct {
	User           string `json:"user"`
	Enabled        bool   `json:"enabled"`
	HasAPIKey      bool   `json:"has_api_key"`
	APIKeyHint     string `json:"api_key_hint,omitempty"`
	KeyNotice      string `json:"key_notice,omitempty"` // the own URL gets no key, or is not used
	ImageBaseURL   string `json:"image_base_url"`
	DefaultBaseURL string `json:"default_base_url"`
	ImageModel     string `json:"image_model"`
	DefaultModel   string `json:"default_model"`
}

// AccountImageSettingsUpdateRequest is posted to PUT /api/account/image-settings.
type AccountImageSettingsUpdateRequest struct {
	ImageBaseURL *string `json:"image_base_url,omitempty"` // nil = keep existing
	ImageModel   *string `json:"image_model,omitempty"`    // nil = keep existing
	ImageAPIKey  *string `json:"image_api_key,omitempty"`  // nil = keep existing; non-nil "" = clear; non-empty = replace
	ClearAPIKey  bool    `json:"clear_api_key,omitempty"`
}

// AccountImageModelsRequest is posted to POST /api/account/image-settings/models.
type AccountImageModelsRequest struct {
	ImageBaseURL *string `json:"image_base_url,omitempty"` // nil = the saved one; "" = the server's
	ImageAPIKey  string  `json:"image_api_key,omitempty"`  // optional override; falls back to the saved key if that is for this server
}

// AccountImageModelsResponse is returned by POST /api/account/image-settings/models.
type AccountImageModelsResponse struct {
	Models      []string `json:"models"`
	Recommended string   `json:"recommended,omitempty"`
}

// SpeechRequest is posted to POST /api/tts/speak.
type SpeechRequest struct {
	Text               string `json:"text"`
	Voice              string `json:"voice,omitempty"`
	Tone               string `json:"tone,omitempty"`
	Format             string `json:"format,omitempty"` // default "pcm" (16-bit signed LE mono)
	SkipPronunciations bool   `json:"skip_pronunciations,omitempty"`
}

// SpeechHistoryResponse is returned by GET /api/bots/{botID}/speech.
type SpeechHistoryResponse struct {
	Events  []SpeechEvent `json:"events"`
	HasMore bool          `json:"has_more"`
}

// TTSVoicesResponse is returned by GET /api/tts/voices.
type TTSVoicesResponse struct {
	Enabled      bool           `json:"enabled"`
	DefaultVoice string         `json:"default_voice"`
	Voices       []string       `json:"voices"`
	Styles       []TTSStyleInfo `json:"styles"`
}

// TTSStyleInfo describes one selectable voice style (see internal/voicestyle).
type TTSStyleInfo struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`   // preset spoken-style prompt ("" when the style has none)
	Editable    bool   `json:"editable"` // editing the prompt turns the selection into the "prompt" style
	Renderer    string `json:"renderer"` // "tts" | "morse" | "chime"
}

// AccountTTSPronunciationsResponse is returned by GET/PUT /api/account/tts-pronunciations.
type AccountTTSPronunciationsResponse struct {
	User     string                 `json:"user"`
	IsCustom bool                   `json:"is_custom"`
	Rules    []TTSPronunciationRule `json:"rules"`
	Defaults []TTSPronunciationRule `json:"defaults"`
}

// AccountTTSPronunciationsUpdateRequest is posted to PUT /api/account/tts-pronunciations.
type AccountTTSPronunciationsUpdateRequest struct {
	Rules         []TTSPronunciationRule `json:"rules"`
	ResetDefaults bool                   `json:"reset_defaults,omitempty"`
}

// BotTTSUpdateRequest is posted to POST /api/bots/{botID}/tts.
type BotTTSUpdateRequest struct {
	TTSEnabled     *bool   `json:"tts_enabled,omitempty"`
	TTSVoice       *string `json:"tts_voice,omitempty"`
	TTSStyle       *string `json:"tts_style,omitempty"`
	TTSStylePrompt *string `json:"tts_style_prompt,omitempty"`
}

// MessageSpeechRequest is posted to POST /api/bots/{botID}/messages/{seq}/speech.
type MessageSpeechRequest struct {
	Voice string `json:"voice,omitempty"`
}

// KillProcessRequest is posted to POST /api/pods/{podID}/processes/{pid}/kill.
type KillProcessRequest struct {
	Signal string `json:"signal,omitempty"` // "TERM" (default) | "KILL"
}

// PodWithDetails bundles a Pod with its bots and live VM status for GET /api/pods.
type PodWithDetails struct {
	Pod
	MemberRole PodRole     `json:"member_role,omitempty"`
	VMStatus   PodVMStatus `json:"vm_status"`
	Bots       []Bot       `json:"bots"`
	// ServicesSummary is the live part of a running Pod's services (the shape
	// of a pod_services event: names and states, and views' names, titles,
	// modes and services) from the sandbox's cache, so the UI need not ask
	// GET /api/pods/{id}/services per Pod. Omitted for a locked or stopped
	// Pod, or when nothing is cached yet; clients then use that GET.
	ServicesSummary *podsvc.Event `json:"services_summary,omitempty"`
	// PendingApprovalCount is the lock-safe count of non-expired pending bash
	// command approvals across this Pod's bots and tasks. Safe to expose even
	// when an encrypted Pod is locked (reveals no bot name or command text).
	PendingApprovalCount int `json:"pending_approval_count,omitempty"`
	// PendingBootApprovalCount counts the Pod's start-up files waiting for
	// the owner's approval (bash approval mode "all"). As lock-safe.
	PendingBootApprovalCount int `json:"pending_boot_approval_count,omitempty"`
}

// BuildPodPackagesRequest is posted to POST /api/pods/{podID}/packages/build.
// When Packages is nil, the Pod's persisted ExtraPackages are rebuilt. Restart
// defaults to true when omitted.
type BuildPodPackagesRequest struct {
	Packages *[]string `json:"packages,omitempty"`
	Restart  *bool     `json:"restart,omitempty"`
}

// UpdatePodFirewallResponse is returned by PUT /api/pods/{podID}/firewall.
type UpdatePodFirewallResponse struct {
	EgressPolicy PodEgressPolicy `json:"egress_policy"`
	Applied      string          `json:"applied"` // "live" | "restarted" | "on_next_boot"
}

// ReorderPodsRequest is posted to PUT /api/pods/order to persist a new
// drag-and-drop ordering for all Pods.
type ReorderPodsRequest struct {
	PodIDs []string `json:"pod_ids"`
}

// ReorderPodBotsRequest is posted to PUT /api/pods/{podID}/bots/order to persist
// a new drag-and-drop ordering for a Pod's Bots.
type ReorderPodBotsRequest struct {
	BotIDs []string `json:"bot_ids"`
}

// ThreadResponse is returned by GET /api/bots/{botID}/messages.
type ThreadResponse struct {
	Messages         []Message            `json:"messages"`
	Checkpoints      []Checkpoint         `json:"checkpoints"`
	PausedEvents     []MailboxEvent       `json:"paused_events"`
	PendingApprovals []BashApprovalPrompt `json:"pending_approvals,omitempty"`
	BudgetPause      *BotBudgetPause      `json:"budget_pause,omitempty"`
	Live             *BotLiveState        `json:"live,omitempty"`
}

// SendMessageRequest is posted to POST /api/bots/{botID}/messages.
type SendMessageRequest struct {
	Content              string `json:"content"`
	ConfirmCrossEndpoint bool   `json:"confirm_cross_endpoint,omitempty"`
}

// TaskReopenRequest is optionally posted to POST /api/bots/{taskID}/reopen.
type TaskReopenRequest struct {
	ConfirmCrossEndpoint bool `json:"confirm_cross_endpoint,omitempty"`
}

// TaskCreateRequest is posted to POST /api/bots/{botID}/tasks to create a task
// child of a real bot. Prompt defaults to Description when omitted.
type TaskCreateRequest struct {
	Title                string `json:"title,omitempty"`
	Description          string `json:"description,omitempty"`
	Prompt               string `json:"prompt,omitempty"`
	LLMModelID           string `json:"llm_model_id,omitempty"`
	ConfirmCrossEndpoint bool   `json:"confirm_cross_endpoint,omitempty"`
}

// ScheduleListItem is a Schedule enriched with its owning bot's task lineage so
// the Web UI can group task schedules under their parent bot. BotKind is "bot"
// or "task"; the task fields are populated only for task-owned schedules.
type ScheduleListItem struct {
	Schedule
	BotKind     string `json:"bot_kind,omitempty"`
	ParentBotID string `json:"parent_bot_id,omitempty"`
	TaskTitle   string `json:"task_title,omitempty"`
	TaskSeq     int    `json:"task_seq,omitempty"`
}

// SkillsListResponse is returned by GET /api/skills.
type SkillsListResponse struct {
	Skills  []SkillMeta   `json:"skills"`
	Sources []SkillSource `json:"sources"`
}

// InstallSkillRequest is posted to POST /api/skills/install.
type InstallSkillRequest struct {
	Scope   string `json:"scope"` // global | pod
	PodID   string `json:"pod_id,omitempty"`
	RepoURL string `json:"repo_url"`
	Ref     string `json:"ref,omitempty"`
}

// InterviewPrompt is stored as the JSON Content of an EventInterviewPrompt
// (role="tool") message when a bot calls ask_questions / interview.
type InterviewPrompt struct {
	ID              string                 `json:"id"`
	Title           string                 `json:"title,omitempty"`
	Questions       []InterviewQuestion    `json:"questions"`
	OriginNonHuman  bool                   `json:"origin_non_human,omitempty"`
	OriginHop       int                    `json:"origin_hop,omitempty"`
	OriginChainID   string                 `json:"origin_chain_id,omitempty"`
	OriginRequester *BashApprovalRequester `json:"origin_requester,omitempty"`
}

// InterviewQuestion describes one multiple-choice or free-text interview step.
type InterviewQuestion struct {
	ID          string   `json:"id"`
	Header      string   `json:"header,omitempty"`
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"`
	AllowOther  bool     `json:"allow_other"`
	Placeholder string   `json:"placeholder,omitempty"`
}

// InterviewAnswer captures the user's answer to a single InterviewQuestion.
type InterviewAnswer struct {
	QuestionID string   `json:"question_id"`
	Header     string   `json:"header,omitempty"`
	Question   string   `json:"question,omitempty"`
	Selected   []string `json:"selected,omitempty"`
	Other      string   `json:"other,omitempty"`
	Skipped    bool     `json:"skipped,omitempty"`
}

// InterviewReplyRequest is posted to POST /api/bots/{botID}/interview-reply.
type InterviewReplyRequest struct {
	InterviewID          string            `json:"interview_id"`
	Title                string            `json:"title,omitempty"`
	Answers              []InterviewAnswer `json:"answers"`
	Notes                string            `json:"notes,omitempty"`
	Skipped              bool              `json:"skipped,omitempty"`
	ConfirmCrossEndpoint bool              `json:"confirm_cross_endpoint,omitempty"`
}

// SecretPrompt is stored as JSON in a role="tool", event_type="secret_prompt"
// message when a bot calls request_secret_file or request_secret_env.
type SecretPrompt struct {
	ID              string                 `json:"id"`                 // "sec-" + 8 chars
	Kind            string                 `json:"kind"`               // "file" | "env"
	Name            string                 `json:"name"`               // human-readable secret name (or var_name)
	Description     string                 `json:"description"`        // why the secret is needed
	Path            string                 `json:"path"`               // cleaned /workspace/... path
	VarName         string                 `json:"var_name,omitempty"` // for kind == "env"
	Overwrite       bool                   `json:"overwrite,omitempty"`
	TrailingNewline bool                   `json:"trailing_newline,omitempty"` // for kind == "file"
	FileExists      bool                   `json:"file_exists,omitempty"`
	VarExists       bool                   `json:"var_exists,omitempty"`
	OriginNonHuman  bool                   `json:"origin_non_human,omitempty"`
	OriginHop       int                    `json:"origin_hop,omitempty"`
	OriginChainID   string                 `json:"origin_chain_id,omitempty"`
	OriginRequester *BashApprovalRequester `json:"origin_requester,omitempty"`
}

// SecretSubmitRequest is posted to POST /api/bots/{botID}/secret.
type SecretSubmitRequest struct {
	SecretID  string `json:"secret_id"`
	Value     string `json:"value,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

// UserAlert is stored as JSON in a role="tool", event_type="user_alert"
// message when a bot calls flag_alert. It remains pinned/active in the UI
// until an explicit EventAlertDismissed message with matching alert_id exists.
type UserAlert struct {
	ID        string `json:"id"`       // "al-" + 8 chars
	Severity  string `json:"severity"` // "critical" | "warning" | "info"
	Category  string `json:"category"` // "secret_exposure" | "security" | "action_required" | "notice"
	Title     string `json:"title"`
	Message   string `json:"message"`
	CreatedAt string `json:"created_at,omitempty"`
}

// UploadMediaRequest is posted to POST /api/pods/{podID}/media (sketches,
// annotations, or pasted/uploaded images).
type UploadMediaRequest struct {
	Filename string `json:"filename"`
	DataURL  string `json:"data_url"` // data:image/<ext>;base64,<payload>
}

// UploadMediaResponse is returned by POST /api/pods/{podID}/media.
type UploadMediaResponse struct {
	Filename      string `json:"filename"`
	URL           string `json:"url"`
	WorkspacePath string `json:"workspace_path"`
	Markdown      string `json:"markdown"`
}

// TranscribeRequest carries an audio clip submitted to POST /api/transcribe.
type TranscribeRequest struct {
	Audio          []byte `json:"-"`
	Filename       string `json:"filename,omitempty"`
	ContentType    string `json:"content_type,omitempty"`
	Language       string `json:"language,omitempty"`        // optional ISO-639-1 code (e.g. "en"); empty = auto-detect
	TranscriptMode string `json:"transcript_mode,omitempty"` // "clean" (default) | "verbatim"
}

// TranscribeResponse is returned by POST /api/transcribe.
type TranscribeResponse struct {
	Text       string `json:"text"`
	Language   string `json:"language,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	Model      string `json:"model,omitempty"`
}

// SecurityStatusResponse is returned by GET /api/security/status.
type SecurityStatusResponse struct {
	User              string               `json:"user"`
	AuthMode          string               `json:"auth_mode"`
	RPID              string               `json:"rp_id,omitempty"`
	VaultInitialized  bool                 `json:"vault_initialized"`
	HasUnlockFactors  bool                 `json:"has_unlock_factors"`
	WebAuthn          []WebAuthnCredential `json:"webauthn"`
	RecoveryKeyActive bool                 `json:"recovery_key_active"`
	RecoveryRotatedAt *time.Time           `json:"recovery_rotated_at,omitempty"`
	VaultCreatedAt    *time.Time           `json:"vault_created_at,omitempty"`
}

// ArchiveKeyringCredential is one enrolled FIDO2 PRF key slot returned by
// GET /api/security/archive-keyring for offline `.7z.fido` archive decryption.
type ArchiveKeyringCredential struct {
	CredentialIDB64  string   `json:"credential_id"`
	Name             string   `json:"name"`
	PRFSaltB64       string   `json:"prf_salt_b64"`
	WrappedKey       string   `json:"wrapped_key"`
	UserVerification string   `json:"user_verification,omitempty"`
	Transports       []string `json:"transports,omitempty"`
}

// ArchiveKeyringResponse is returned by GET /api/security/archive-keyring. It
// carries everything the offline CLI needs to embed a `vault_envelope` in an
// exported `.7z.fido` archive so ANY enrolled key or the Offline Recovery Key
// can decrypt it later.
type ArchiveKeyringResponse struct {
	RPID               string                     `json:"rp_id"`
	VaultInitialized   bool                       `json:"vault_initialized"`
	User               string                     `json:"user"`
	PublicKeyB64       string                     `json:"public_key_b64,omitempty"`
	PRFSaltB64         string                     `json:"prf_salt_b64,omitempty"`
	RecoverySaltB64    string                     `json:"recovery_salt_b64,omitempty"`
	RecoveryWrappedKey string                     `json:"recovery_wrapped_key,omitempty"`
	PBKDF2Iter         int                        `json:"pbkdf2_iter,omitempty"`
	Credentials        []ArchiveKeyringCredential `json:"credentials"`
}

// WebAuthnBeginRegisterRequest starts hardware key enrollment.
type WebAuthnBeginRegisterRequest struct {
	Name        string `json:"name,omitempty"`
	StepUpToken string `json:"step_up_token,omitempty"`
	RequirePIN  bool   `json:"require_pin,omitempty"`
}

// WebAuthnBeginAuthenticateRequest optionally selects the purpose of a Security
// assertion. An empty body (or empty purpose) starts the default Vault-unlock
// PRF assertion; "step_up" also lets login-only passkeys verify the user when
// no Vault exists yet.
type WebAuthnBeginAuthenticateRequest struct {
	Purpose string `json:"purpose,omitempty"`
}

// WebAuthnBeginResponse wraps PublicKeyCredentialCreationOptions or
// PublicKeyCredentialRequestOptions with a server challenge ID and 32-byte PRF salt.
type WebAuthnBeginResponse struct {
	ChallengeID string `json:"challenge_id"`
	PRFSalt     string `json:"prf_salt"`
	PublicKey   any    `json:"public_key"`
}

// WebAuthnRegistrationPayload carries browser PublicKeyCredential creation data (base64url).
type WebAuthnRegistrationPayload struct {
	ID                string   `json:"id"`
	RawID             string   `json:"raw_id"`
	Type              string   `json:"type"`
	ClientDataJSON    string   `json:"client_data_json"`
	AttestationObject string   `json:"attestation_object"`
	Transports        []string `json:"transports,omitempty"`
}

// WebAuthnFinishRegisterRequest completes hardware key enrollment.
// When the authenticator supports 1-touch PRF on create (YubiKey 5.8+), PRFOutput
// carries the 32-byte base64url PRF output directly. On 2-touch authenticators
// (YubiKey 5.2-5.7), PRFOutput is empty and the server responds with
// ActivationRequired=true + an assertion challenge for register/activate.
type WebAuthnFinishRegisterRequest struct {
	ChallengeID string                      `json:"challenge_id"`
	Name        string                      `json:"name,omitempty"`
	StepUpToken string                      `json:"step_up_token,omitempty"`
	PRFOutput   string                      `json:"prf_output,omitempty"`
	Credential  WebAuthnRegistrationPayload `json:"credential"`
}

// WebAuthnFinishRegisterResponse returns either the finalized credential (plus
// the one-time Offline Recovery Key on initial Vault creation) or a 2nd-touch
// PRF activation challenge for pre-5.8 authenticators.
type WebAuthnFinishRegisterResponse struct {
	ActivationRequired bool                `json:"activation_required"`
	PendingID          string              `json:"pending_id,omitempty"`
	ChallengeID        string              `json:"challenge_id,omitempty"`
	PRFSalt            string              `json:"prf_salt,omitempty"`
	PublicKey          any                 `json:"public_key,omitempty"`
	Credential         *WebAuthnCredential `json:"credential,omitempty"`
	RecoveryKey        string              `json:"recovery_key,omitempty"` // returned ONCE on initial Vault creation
}

// WebAuthnActivateRegisterRequest completes the 2nd-touch PRF derivation step
// for authenticators that do not emit PRF results during MakeCredential.
type WebAuthnActivateRegisterRequest struct {
	PendingID   string                   `json:"pending_id"`
	ChallengeID string                   `json:"challenge_id"`
	StepUpToken string                   `json:"step_up_token,omitempty"`
	PRFOutput   string                   `json:"prf_output"`
	Credential  WebAuthnAssertionPayload `json:"credential"`
}

// WebAuthnAssertionPayload carries browser PublicKeyCredential assertion data (base64url).
type WebAuthnAssertionPayload struct {
	ID                string `json:"id"`
	RawID             string `json:"raw_id"`
	Type              string `json:"type"`
	ClientDataJSON    string `json:"client_data_json"`
	AuthenticatorData string `json:"authenticator_data"`
	Signature         string `json:"signature"`
	UserHandle        string `json:"user_handle,omitempty"`
}

// PINMigrationChallenge is returned when a legacy PIN-enrolled ("preferred")
// security key is touched without a PIN ("discouraged"): the browser performs a
// one-time PIN assertion so Ratchet can re-wrap the key's PRF slot for PIN-free
// single-touch unlock from then on.
type PINMigrationChallenge struct {
	MigrationID string `json:"migration_id"`
	ChallengeID string `json:"challenge_id"`
	PRFSalt     string `json:"prf_salt"`
	PublicKey   any    `json:"public_key"`
}

// StepUpVerifyRequest verifies an existing WebAuthn PRF hardware key or Offline
// Recovery Key, holding the unwrapped Vault private key in RAM for 3 minutes so
// a backup hardware key can be enrolled or removed.
type StepUpVerifyRequest struct {
	Method      string                    `json:"method"` // "webauthn" | "recovery"
	ChallengeID string                    `json:"challenge_id,omitempty"`
	MigrationID string                    `json:"migration_id,omitempty"`
	Credential  *WebAuthnAssertionPayload `json:"credential,omitempty"`
	PRFOutput   string                    `json:"prf_output,omitempty"`
	RecoveryKey string                    `json:"recovery_key,omitempty"`
}

// StepUpVerifyResponse returns a short-lived token authorizing factor changes.
type StepUpVerifyResponse struct {
	StepUpToken  string                 `json:"step_up_token,omitempty"`
	ExpiresAt    time.Time              `json:"expires_at,omitempty"`
	PINMigration *PINMigrationChallenge `json:"pin_migration,omitempty"`
}

// RotateRecoveryKeyRequest verifies an existing WebAuthn PRF hardware key or
// current Offline Recovery Key and issues a fresh 256-bit Offline Recovery Key.
type RotateRecoveryKeyRequest struct {
	Method      string                    `json:"method"` // "webauthn" | "recovery"
	ChallengeID string                    `json:"challenge_id,omitempty"`
	MigrationID string                    `json:"migration_id,omitempty"`
	Credential  *WebAuthnAssertionPayload `json:"credential,omitempty"`
	PRFOutput   string                    `json:"prf_output,omitempty"`
	RecoveryKey string                    `json:"recovery_key,omitempty"`
}

// RotateRecoveryKeyResponse returns the newly generated one-time Offline Recovery Key.
type RotateRecoveryKeyResponse struct {
	RecoveryKey  string                 `json:"recovery_key,omitempty"`
	RotatedAt    time.Time              `json:"rotated_at,omitempty"`
	PINMigration *PINMigrationChallenge `json:"pin_migration,omitempty"`
}

// DeleteFactorRequest authorizes deletion of an enrolled WebAuthn key.
type DeleteFactorRequest struct {
	StepUpToken string `json:"step_up_token,omitempty"`
}

// UnlockPodRequest unwraps an encrypted Pod's 256-bit volume key into Control
// Plane RAM using either a WebAuthn PRF assertion or the Offline Recovery Key.
type UnlockPodRequest struct {
	Method      string                    `json:"method"` // "webauthn" | "recovery"
	ChallengeID string                    `json:"challenge_id,omitempty"`
	MigrationID string                    `json:"migration_id,omitempty"`
	Credential  *WebAuthnAssertionPayload `json:"credential,omitempty"`
	PRFOutput   string                    `json:"prf_output,omitempty"`
	RecoveryKey string                    `json:"recovery_key,omitempty"`
}

// UnlockPodResponse reports the newly unlocked Pod state.
type UnlockPodResponse struct {
	PodID         string                 `json:"pod_id"`
	Unlocked      bool                   `json:"unlocked"`
	UnlockedUntil *time.Time             `json:"unlocked_until,omitempty"`
	VMStatus      PodVMStatus            `json:"vm_status"`
	PINMigration  *PINMigrationChallenge `json:"pin_migration,omitempty"`
}

// DeletePodRequest supplies a fresh WebAuthn PRF hardware-key touch (or Offline
// Recovery Key) required before deleting an encrypted Pod.
type DeletePodRequest struct {
	Method      string                    `json:"method"` // "webauthn" | "recovery"
	ChallengeID string                    `json:"challenge_id,omitempty"`
	MigrationID string                    `json:"migration_id,omitempty"`
	Credential  *WebAuthnAssertionPayload `json:"credential,omitempty"`
	PRFOutput   string                    `json:"prf_output,omitempty"`
	RecoveryKey string                    `json:"recovery_key,omitempty"`
}

// DeletePodResponse is returned with HTTP 200 only when a legacy PIN-wrapped
// hardware key triggers a one-time PIN-to-touch migration handoff; normal Pod
// deletion responds with 204 No Content.
type DeletePodResponse struct {
	PINMigration *PINMigrationChallenge `json:"pin_migration,omitempty"`
}

// WorkspaceDeleteRequest is posted to POST /api/pods/{podID}/workspace/delete.
type WorkspaceDeleteRequest struct {
	Paths []string `json:"paths"`
}

// WorkspaceDeleteResponse is returned by POST /api/pods/{podID}/workspace/delete.
type WorkspaceDeleteResponse struct {
	Deleted []string `json:"deleted"`
}

// WorkspaceRenameRequest is posted to POST /api/pods/{podID}/workspace/rename.
type WorkspaceRenameRequest struct {
	Path    string `json:"path"`
	NewName string `json:"new_name"`
}

// WorkspaceRenameResponse is returned by POST /api/pods/{podID}/workspace/rename.
type WorkspaceRenameResponse struct {
	From string `json:"from"`
	To   string `json:"to"`
	Path string `json:"path"`
	Name string `json:"name"`
}

// WorkspaceMoveRequest is posted to POST /api/pods/{podID}/workspace/move.
type WorkspaceMoveRequest struct {
	Paths   []string `json:"paths"`
	DestDir string   `json:"dest_dir"`
}

// WorkspaceMoveResponse is returned by POST /api/pods/{podID}/workspace/move.
type WorkspaceMoveResponse struct {
	DestDir string               `json:"dest_dir"`
	Moved   []WorkspaceMovedItem `json:"moved"`
}
