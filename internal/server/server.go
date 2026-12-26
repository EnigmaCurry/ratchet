package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/sshconn"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/google/uuid"
)

// ActorService abstracts the actor engine operations invoked by HTTP handlers.
type ActorService interface {
	SendUserMessage(ctx context.Context, botID, sender, content string) (model.Message, error)
	SubmitInterviewReply(ctx context.Context, botID, sender string, req model.InterviewReplyRequest) (model.Message, error)
	SubmitSecret(ctx context.Context, botID, sender string, req model.SecretSubmitRequest) (model.Message, error)
	BuiltinSystemPrompt(ctx context.Context, pod model.Pod, bot model.Bot) (string, error)
	DeliverWebhook(ctx context.Context, wh model.Webhook, headers map[string]string, rawBody, requestID string) (model.MailboxEvent, error)
	StopBot(botID string) bool
	// EndBot stops all work of a bot (and its child tasks) that is about to be
	// deleted or archived, and lets none start until release is called.
	EndBot(botID string) (release func())
	ResumeBotHops(ctx context.Context, botID string) (int, error)
	CompactBot(ctx context.Context, botID string) (*model.Checkpoint, error)
	LiveState(botID string) (model.BotLiveState, bool)
	// BootSeq is the state seq for a bot with no live state since boot.
	BootSeq() uint64
	RecoverPodInterruptedTurns(ctx context.Context, podID string)
	// Bot tasks (Slice 4).
	CreateTask(ctx context.Context, parentBotID, title, description, prompt string, hop int) (model.Bot, error)
	CreateTaskWithOptions(ctx context.Context, parentBotID string, req model.TaskCreateRequest, hop int) (model.Bot, error)
	CloseTaskWithOptions(ctx context.Context, taskID string, opts model.TaskCloseOptions) (model.Bot, error)
	ReopenTask(ctx context.Context, taskID string) (model.Bot, error)
}

// Deps bundles the dependencies required by the Ratchet HTTP server.
type Deps struct {
	Cfg             config.Config
	Store           model.Store
	Sandbox         model.SandboxManager
	Skills          model.SkillManager
	Hub             model.EventBroadcaster
	Logs            model.LogStore
	Actor           ActorService
	Vault           *vault.Vault
	Secrets         *secrets.Sealer
	LLM             model.LLMClient
	LLMRouter       *llm.Router
	Transcriber     model.Transcriber
	TTS             model.Synthesizer
	ImageGen        model.ImageGenerator
	SearXNGEnabled  bool
	AuthMiddleware  func(http.Handler) http.Handler
	UserFromContext func(context.Context) string
	VerifyWebhook   func(wh model.Webhook, headers http.Header, body []byte) error
	UIHandler       http.Handler

	// Matrix is the Matrix bridge; nil while RATCHET_MATRIX_ENABLED is off.
	Matrix *matrix.Bridge

	// Presence tracks per-SSE-connection focused-view state (optional).
	Presence model.PresenceTracker
	// Push is the shared RFC 8291 notification dispatcher (optional).
	Push model.PushNotifier
}

// Server serves Ratchet's Web UI, authenticated REST/SSE API, and webhook ingress.
type Server struct {
	deps Deps
	mux  *http.ServeMux

	podPolicies sync.Map // Pod ID -> *podPolicyState
	podImports  sync.Map // Pod ID -> *byte, one per import, while an archive is imported into it
	importRuns  importRuns

	firewallWrites firewallWrites

	openRequests openRequests
	userAccessMu sync.Mutex // held while applyUserAccess applies the user as stored

	// Which container of each Pod has had the owner's pronunciation guide
	// written into it (see pod_pronunciations.go).
	podPronMu     sync.Mutex
	podPronSynced map[string]string
	topFailures   topFailures

	// Speech relays running inside Pods that allow it (see pod_speech.go).
	podSpeechMu    sync.Mutex
	podSpeechOn    map[string]bool             // Pod ID -> speech allowed, as last read
	podSpeech      map[string]*podSpeechBridge // Pod ID -> live relay
	podSpeechTried map[string]time.Time        // Pod ID -> last attempt to start one

	ttsSummaryMu    sync.Mutex
	ttsSummaries    map[string]string
	ttsSummaryOrder []string

	pushRateLimit          *ipRateLimiter
	sshRateLimit           *ipRateLimiter
	authRateLimit          *ipRateLimiter
	authBurstLimit         *ipRateLimiter
	loginDecoyOnce         sync.Once
	loginDecoyKey          []byte
	webhookRateLimit       *ipRateLimiter
	matrixRateLimit        *ipRateLimiter
	llmProbeRateLimit      *ipRateLimiter
	llmUsageRateLimit      *ipRateLimiter
	llmUsageQueryTimeout   time.Duration
	llmProbeSemMu          sync.Mutex
	llmProbeInFlightGlobal int
	llmProbeInFlightByUser map[string]int
	llmDraftTestsMu        sync.Mutex
	llmDraftTests          map[string]cachedDraftModelTest
	fallbackSealerOnce     sync.Once
	fallbackSealer         *secrets.Sealer
	podSSH                 *podSSHManager
	preview                *previewProxy      // nil unless RATCHET_PREVIEW_DOMAIN is set
	previewCDP             *previewCDPManager // Pod-local headless Chromium CDP preview manager

	fidoChals fidoChallengeStore
}

// New constructs a Server with all routes registered.
func New(deps Deps) *Server {
	if deps.AuthMiddleware == nil {
		deps.AuthMiddleware = func(next http.Handler) http.Handler { return next }
	}
	if deps.UserFromContext == nil {
		deps.UserFromContext = func(context.Context) string { return "anonymous" }
	}
	if deps.Vault != nil {
		if ss, ok := deps.Store.(interface{ SetKeyring(model.PodKeyring) }); ok {
			ss.SetKeyring(deps.Vault)
		}
	}
	s := &Server{
		deps:                   deps,
		mux:                    http.NewServeMux(),
		pushRateLimit:          newIPRateLimiter(5, 15*time.Minute),
		sshRateLimit:           newIPRateLimiter(5, 15*time.Minute),
		authRateLimit:          newIPRateLimiter(20, 5*time.Minute),
		authBurstLimit:         newIPRateLimiter(300, 5*time.Minute),
		webhookRateLimit:       newIPRateLimiter(120, time.Minute),
		matrixRateLimit:        newIPRateLimiter(5, 15*time.Minute),
		llmProbeRateLimit:      newIPRateLimiter(20, time.Minute),
		llmUsageRateLimit:      newIPRateLimiter(llmUsageRateLimitMax, llmUsageRateLimitWindow),
		llmUsageQueryTimeout:   defaultLLMUsageQueryTimeout,
		llmProbeInFlightByUser: map[string]int{},
		podSSH:                 newPodSSHManager(),
	}
	if sb, ok := deps.Sandbox.(bootGateSetter); ok {
		sb.SetBootGate(s)
	}
	if deps.Cfg.PreviewEnabled() {
		s.preview = newPreviewProxy(s)
	}
	s.previewCDP = newPreviewCDPManager(s)
	if pcSetter, ok := deps.Actor.(interface{ SetPreviewController(model.PreviewController) }); ok {
		pcSetter.SetPreviewController(s)
	}
	if deps.Vault != nil {
		deps.Vault.OnLock(s.finishPodLock)
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Preview hostnames are split off before the mux and before the main
	// app's security headers: they serve only the Pod proxy, never the API or
	// the app shell, and the main host never proxies.
	if s.preview != nil {
		if target, isPreview, ok := parsePreviewHost(s.requestHost(r), s.preview.domain); isPreview {
			s.preview.ServeHTTP(w, r, target, ok)
			return
		}
	}
	if stop, _ := path.Match("/api/bots/*/stop", r.URL.EscapedPath()); stop && r.Method == http.MethodPost {
		r = r.WithContext(store.ForStop(r.Context()))
	}
	s.withSecurityHeaders(s.mux).ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Unauthenticated liveness probe & public webhook ingress (bypasses oauth2-proxy).
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("POST /api/webhooks/{slug}", s.handleWebhookIngress)

	// Public Android Digital Asset Links (fetched unauthenticated by Android/Chrome).
	s.mux.HandleFunc("GET /.well-known/assetlinks.json", s.handleAssetLinks)

	// Built-in FIDO2 login & session status (always registered; bootstrap/login
	// endpoints only registered in fido mode).
	s.mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	if s.deps.Cfg.EffectiveAuthMode() == "fido" {
		s.mux.HandleFunc("GET /login", s.handleLoginPage)
		login := http.NewServeMux() // only the login page calls these
		login.HandleFunc("POST /api/auth/invite/inspect", s.handleAuthInviteInspect)
		login.HandleFunc("POST /api/auth/bootstrap/begin", s.handleAuthBootstrapBegin)
		login.HandleFunc("POST /api/auth/bootstrap/finish", s.handleAuthBootstrapFinish)
		login.HandleFunc("POST /api/auth/login/begin", s.handleAuthLoginBegin)
		login.HandleFunc("POST /api/auth/login/finish", s.handleAuthLoginFinish)
		for _, p := range []string{"invite/inspect", "bootstrap/begin", "bootstrap/finish", "login/begin", "login/finish"} {
			s.mux.Handle("POST /api/auth/"+p, s.refuseForms(login, login))
		}
		for _, name := range []string{
			"favicon.svg", "favicon.ico", "apple-touch-icon.png",
			"manifest.webmanifest", "icon-192.png", "icon-512.png", "icon-maskable-512.png",
		} {
			s.mux.Handle("GET /"+name, ui.ServePublicAsset(name))
		}
	}

	// Public push device endpoints (self-authenticated via one-time pair code or
	// device_secret; rate-limited per client IP).
	s.mux.HandleFunc("POST /api/push/device/register", s.handlePushDeviceRegister)
	s.mux.HandleFunc("PUT /api/push/device/{id}", s.handlePushDeviceUpdate)
	s.mux.HandleFunc("DELETE /api/push/device/{id}", s.handlePushDeviceDelete)
	s.mux.HandleFunc("GET /api/push/device/{id}/check", s.handlePushDeviceCheck)
	s.mux.HandleFunc("POST /api/push/device/{id}/tts", s.handlePushDeviceTTS)

	// Public SSH workstation endpoints (self-authenticated via one-time pair code
	// or Bearer client_id.client_secret; rate-limited per client IP).
	s.mux.HandleFunc("POST /api/ssh/client/register", s.handleSSHClientRegister)
	s.mux.HandleFunc("GET /api/ssh/pods", s.handleSSHListPods)
	s.mux.HandleFunc("GET /api/ssh/pods/{podRef}/status", s.handleSSHPodStatus)
	s.mux.HandleFunc("POST /api/ssh/pods/{podRef}/unlock/begin", s.handleSSHUnlockBegin)
	s.mux.HandleFunc("POST /api/ssh/pods/{podRef}/unlock/finish", s.handleSSHUnlockFinish)
	s.mux.HandleFunc("GET /api/ssh/pods/{podRef}/connect", s.handleSSHPodConnect)

	// Matrix application service endpoints (self-authenticated by the
	// homeserver's token). Not registered at all while the bridge is off.
	if s.deps.Cfg.MatrixEnabled {
		var sink matrix.EventSink
		if s.deps.Matrix != nil {
			sink = s.deps.Matrix
		}
		s.mux.Handle("/_matrix/app/", matrix.NewAppserviceHandler(s.deps.Cfg.MatrixHSToken, sink))
	}

	// Authenticated routes (FIDO2 session cookie / dev / proxy middleware + CSRF guard).
	authed := http.NewServeMux()
	authed.HandleFunc("GET /api/me", s.handleMe)
	authed.HandleFunc("GET /api/config", s.handleConfig)

	// Built-in FIDO2 login session management & self-service account profile.
	authed.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	authed.HandleFunc("GET /api/auth/sessions", s.handleAuthSessions)
	authed.HandleFunc("DELETE /api/auth/sessions/{id}", s.handleAuthDeleteSession)
	authed.HandleFunc("POST /api/auth/vault/activate", s.handleAuthVaultActivate)
	if s.deps.Cfg.MatrixEnabled && s.deps.Matrix != nil {
		s.registerMatrixRoutes(authed)
	}
	authed.HandleFunc("GET /api/account/profile", s.handleGetAccountProfile)
	authed.HandleFunc("PUT /api/account/profile", s.handleUpdateAccountProfile)

	// Admin-only user, invite, and quota management.
	authed.HandleFunc("GET /api/admin/users", s.withAdmin(s.handleAdminListUsers))
	authed.HandleFunc("PUT /api/admin/users/{id}", s.withAdmin(s.handleAdminUpdateUser))
	authed.HandleFunc("DELETE /api/admin/users/{id}/sessions", s.withAdmin(s.handleAdminRevokeUserSessions))
	authed.HandleFunc("POST /api/admin/users/{id}/recovery-link", s.withAdmin(s.handleAdminCreateRecoveryLink))
	authed.HandleFunc("GET /api/admin/users/{id}/llm-grants", s.withAdmin(s.handleAdminListUserLLMGrants))
	authed.HandleFunc("DELETE /api/admin/users/{id}/llm-grants/{grantID}", s.withAdmin(s.handleAdminRevokeUserLLMGrant))
	authed.HandleFunc("GET /api/admin/sandbox-images", s.withAdmin(s.handleAdminListSandboxImages))
	authed.HandleFunc("PUT /api/admin/pods/{podID}/sandbox-image", s.withAdmin(s.handleAdminSetPodSandboxImage))
	authed.HandleFunc("POST /api/admin/pods/{podID}/sandbox-image/approve", s.withAdmin(s.handleAdminApprovePodSandboxImage))
	authed.HandleFunc("GET /api/admin/invites", s.withAdmin(s.handleAdminListInvites))
	authed.HandleFunc("POST /api/admin/invites", s.withAdmin(s.handleAdminCreateInvite))
	authed.HandleFunc("DELETE /api/admin/invites/{id}", s.withAdmin(s.handleAdminDeleteInvite))

	s.registerAccountLLMRoutes(authed)
	authed.HandleFunc("GET /api/account/image-settings", s.handleGetAccountImageSettings)
	authed.HandleFunc("PUT /api/account/image-settings", s.handleUpdateAccountImageSettings)
	authed.HandleFunc("POST /api/account/image-settings/models", s.handleListAccountImageModels)
	authed.HandleFunc("GET /api/account/tts-pronunciations", s.handleGetAccountTTSPronunciations)
	authed.HandleFunc("PUT /api/account/tts-pronunciations", s.handleUpdateAccountTTSPronunciations)
	authed.HandleFunc("GET /api/events", s.handleSSE)
	authed.HandleFunc("GET /api/logs", s.withAdmin(s.handleListLogs))
	authed.HandleFunc("DELETE /api/logs", s.withAdmin(s.handleClearLogs))
	authed.HandleFunc("POST /api/transcribe", s.handleTranscribe)
	authed.HandleFunc("GET /api/tts/voices", s.handleListTTSVoices)
	authed.HandleFunc("POST /api/tts/speak", s.handleTTSSpeak)

	// Android push: pairing, device management, notification preferences, presence.
	authed.HandleFunc("POST /api/push/pair-code", s.handlePushPairCode)
	authed.HandleFunc("GET /api/push/devices", s.handleListPushDevices)
	authed.HandleFunc("DELETE /api/push/devices/{id}", s.handleDeletePushDevice)
	authed.HandleFunc("POST /api/push/devices/{id}/test", s.handlePushDeviceTest)
	authed.HandleFunc("GET /api/account/notifications", s.handleGetNotifications)
	authed.HandleFunc("PUT /api/account/notifications", s.handleUpdateNotifications)
	authed.HandleFunc("POST /api/presence", s.handlePresence)

	// SSH access (browser-authenticated management endpoints)
	authed.HandleFunc("POST /api/ssh/pair-code", s.handleSSHPairCode)
	authed.HandleFunc("GET /api/ssh/clients", s.handleListSSHClients)
	authed.HandleFunc("DELETE /api/ssh/clients/{id}", s.handleDeleteSSHClient)
	authed.HandleFunc("GET /api/ssh/keys", s.handleListSSHKeys)
	authed.HandleFunc("POST /api/ssh/keys", s.handleCreateSSHKey)
	authed.HandleFunc("DELETE /api/ssh/keys/{id}", s.handleDeleteSSHKey)

	// Pods (strictly tenant-isolated via pod_members ACL seam)
	authed.HandleFunc("GET /api/pods", s.handleListPods)
	authed.HandleFunc("POST /api/pods", s.handleCreatePod)
	authed.HandleFunc("PUT /api/pods/order", s.handleReorderPods)
	authed.HandleFunc("GET /api/pods/{podID}", s.withPodAccess(model.PodRoleViewer, s.handleGetPod))
	authed.HandleFunc("PUT /api/pods/{podID}", s.withPodAccess(model.PodRoleOwner, s.handleUpdatePod))
	authed.HandleFunc("PUT /api/pods/{podID}/firewall", s.withPodAccess(model.PodRoleOwner, s.handleUpdatePodFirewall))
	authed.HandleFunc("PUT /api/pods/{podID}/bash-approval-policy", s.withPodAccess(model.PodRoleOwner, s.handleUpdatePodBashApprovalPolicy))
	authed.HandleFunc("POST /api/pods/{podID}/bash-approval-policy/test", s.withPodAccess(model.PodRoleViewer, s.handleTestPodBashApprovalPolicy))
	authed.HandleFunc("GET /api/bash-approval/preset", s.handleGetBashApprovalPreset)
	authed.HandleFunc("GET /api/pods/{podID}/boot-approvals", s.withPodAccess(model.PodRoleOwner, s.handleListPodBootApprovals))
	authed.HandleFunc("POST /api/pods/{podID}/boot-approvals/{askID}", s.withPodAccess(model.PodRoleOwner, s.handleDecidePodBootApproval))
	authed.HandleFunc("POST /api/pods/{podID}/sandbox-image/reset", s.withPodAccess(model.PodRoleOwner, s.handleResetPodSandboxImage))
	authed.HandleFunc("DELETE /api/pods/{podID}", s.withPodAccess(model.PodRoleOwner, s.handleDeletePod))
	authed.HandleFunc("POST /api/pods/{podID}/packages/build", s.withPodAccess(model.PodRoleOwner, s.handleBuildPodPackages))
	authed.HandleFunc("GET /api/pods/{podID}/preview", s.handleGetPodPreview)
	authed.HandleFunc("GET /api/pods/{podID}/preview/cdp", s.handlePodPreviewCDPWS)
	authed.HandleFunc("POST /api/pods/{podID}/preview/screenshot", s.handlePodPreviewScreenshot)
	authed.HandleFunc("POST /api/pods/{podID}/preview/sessions", s.handleCreatePodPreviewSession)
	authed.HandleFunc("POST /api/pods/{podID}/preview/keepalive", s.handlePodPreviewKeepalive)
	authed.HandleFunc("GET /api/pods/{podID}/preview/bookmarks", s.handleListPodPreviewBookmarks)
	authed.HandleFunc("POST /api/pods/{podID}/preview/bookmarks", s.handleCreatePodPreviewBookmark)
	authed.HandleFunc("PUT /api/pods/{podID}/preview/bookmarks/{bookmarkID}", s.handleUpdatePodPreviewBookmark)
	authed.HandleFunc("DELETE /api/pods/{podID}/preview/bookmarks/{bookmarkID}", s.handleDeletePodPreviewBookmark)
	authed.HandleFunc("GET /api/pods/{podID}/vm", s.withPodAccess(model.PodRoleViewer, s.handleGetPodVM))
	authed.HandleFunc("POST /api/pods/{podID}/vm/reset", s.withPodAccess(model.PodRoleEditor, s.handleResetPodVM))
	authed.HandleFunc("GET /api/pods/{podID}/container", s.withPodAccess(model.PodRoleViewer, s.handleGetPodVM))
	authed.HandleFunc("POST /api/pods/{podID}/container/reset", s.withPodAccess(model.PodRoleEditor, s.handleResetPodVM))
	authed.HandleFunc("GET /api/pods/{podID}/top", s.withPodAccess(model.PodRoleViewer, s.handleGetPodTop))
	authed.HandleFunc("GET /api/pods/{podID}/volume", s.withPodAccess(model.PodRoleViewer, s.handleGetPodVolumeUsage))
	authed.HandleFunc("GET /api/pods/{podID}/binaries", s.withPodAccess(model.PodRoleViewer, s.handleListPodBinaries))
	authed.HandleFunc("GET /api/pods/{podID}/builtin-system-prompt", s.withPodAccess(model.PodRoleViewer, s.handleGetBuiltinSystemPrompt))
	authed.HandleFunc("POST /api/pods/{podID}/processes/{pid}/kill", s.withPodAccess(model.PodRoleEditor, s.handleKillPodPID))
	authed.HandleFunc("POST /api/pods/{podID}/unlock", s.withPodAccess(model.PodRoleOwner, s.handleUnlockPod))
	authed.HandleFunc("POST /api/pods/{podID}/lock", s.withPodAccess(model.PodRoleOwner, s.handleLockPod))
	authed.HandleFunc("GET /api/pods/{podID}/terminal/status", s.withPodAccess(model.PodRoleViewer, s.handleGetPodTerminalStatus))
	authed.HandleFunc("GET /api/pods/{podID}/terminal/ws", s.withPodAccess(model.PodRoleEditor, s.handlePodTerminalWS))
	authed.HandleFunc("POST /api/pods/{podID}/terminal/stop", s.withPodAccess(model.PodRoleEditor, s.handleStopPodTerminal))
	authed.HandleFunc("DELETE /api/pods/{podID}/terminal/views/{viewID}", s.withPodAccess(model.PodRoleEditor, s.handleDeletePodTerminalView))
	s.registerPodServiceRoutes(authed)
	authed.HandleFunc("POST /api/pods/{podID}/unlock/reup", s.withPodAccess(model.PodRoleOwner, s.handleReupPodUnlock))
	authed.HandleFunc("POST /api/pods/{podID}/unlock/reup/begin", s.withPodAccess(model.PodRoleOwner, s.handleReupPodUnlockBegin))

	// Zero-Knowledge Vault Security (WebAuthn PRF hardware keys & Offline Recovery Key)
	authed.HandleFunc("GET /api/security/status", s.handleSecurityStatus)
	authed.HandleFunc("GET /api/security/archive-keyring", s.handleArchiveKeyring)
	authed.HandleFunc("POST /api/security/webauthn/register/begin", s.handleWebAuthnRegisterBegin)
	authed.HandleFunc("POST /api/security/webauthn/register/finish", s.handleWebAuthnRegisterFinish)
	authed.HandleFunc("POST /api/security/webauthn/register/activate", s.handleWebAuthnRegisterActivate)
	authed.HandleFunc("POST /api/security/webauthn/authenticate/begin", s.handleWebAuthnAuthenticateBegin)
	authed.HandleFunc("POST /api/security/step-up", s.handleSecurityStepUp)
	authed.HandleFunc("POST /api/security/recovery/rotate", s.handleRotateRecoveryKey)
	authed.HandleFunc("DELETE /api/security/webauthn/{credID}", s.handleDeleteWebAuthn)
	authed.HandleFunc("POST /api/security/webauthn/{credID}/enable-vault/begin", s.handleEnableVaultBegin)
	authed.HandleFunc("POST /api/security/webauthn/{credID}/enable-vault/finish", s.handleEnableVaultFinish)

	// Bots (strictly tenant-isolated via pod_members ACL seam)
	authed.HandleFunc("GET /api/pods/{podID}/bots", s.withPodAccess(model.PodRoleViewer, s.handleListPodBots))
	authed.HandleFunc("POST /api/pods/{podID}/bots", s.withPodAccess(model.PodRoleEditor, s.handleCreateBot))
	authed.HandleFunc("PUT /api/pods/{podID}/bots/order", s.withPodAccess(model.PodRoleEditor, s.handleReorderPodBots))
	authed.HandleFunc("GET /api/bots/{botID}", s.withBotAccess(model.PodRoleViewer, s.handleGetBot))
	authed.HandleFunc("PUT /api/bots/{botID}", s.withBotAccess(model.PodRoleEditor, s.handleUpdateBot))
	authed.HandleFunc("POST /api/bots/{botID}/avatar/generate-texture", s.withBotAccess(model.PodRoleEditor, s.handleGenerateBotAvatarTexture))
	authed.HandleFunc("POST /api/bots/{botID}/avatar/align-texture", s.withBotAccess(model.PodRoleEditor, s.handleAlignBotAvatarTexture))
	authed.HandleFunc("POST /api/bots/{botID}/avatar/shader-report", s.withBotAccess(model.PodRoleEditor, s.handleBotAvatarShaderReport))
	authed.HandleFunc("POST /api/bots/{botID}/avatar/generate-torso-texture", s.withBotAccess(model.PodRoleEditor, s.handleGenerateBotAvatarTorsoTexture))
	authed.HandleFunc("POST /api/bots/{botID}/archive", s.withBotAccess(model.PodRoleEditor, s.handleArchiveBot))
	authed.HandleFunc("DELETE /api/bots/{botID}", s.withBotAccess(model.PodRoleEditor, s.handleDeleteBot))
	authed.HandleFunc("POST /api/bots/{botID}/tts", s.withBotAccess(model.PodRoleEditor, s.handleUpdateBotTTS))
	authed.HandleFunc("GET /api/bots/{botID}/messages", s.withBotAccess(model.PodRoleViewer, s.handleGetMessages))
	authed.HandleFunc("POST /api/bots/{botID}/messages", s.withBotAccess(model.PodRoleEditor, s.handleSendMessage))
	authed.HandleFunc("POST /api/bots/{botID}/messages/{seq}/speech", s.withBotAccess(model.PodRoleViewer, s.handleSpeakBotMessage))
	authed.HandleFunc("GET /api/bots/{botID}/speech", s.withBotAccess(model.PodRoleViewer, s.handleListBotSpeech))
	authed.HandleFunc("POST /api/bots/{botID}/interview-reply", s.withBotAccess(model.PodRoleEditor, s.handleSubmitInterviewReply))
	authed.HandleFunc("POST /api/bots/{botID}/secret", s.withBotAccess(model.PodRoleEditor, s.handleSubmitSecret))
	authed.HandleFunc("POST /api/bots/{botID}/approvals/{approvalID}", s.withBotAccess(model.PodRoleOwner, s.handleResolveBashApproval))
	authed.HandleFunc("POST /api/bots/{botID}/alerts/{alertID}/dismiss", s.withBotAccess(model.PodRoleEditor, s.handleDismissBotAlert))
	authed.HandleFunc("POST /api/bots/{botID}/stop", s.withBotAccess(model.PodRoleEditor, s.handleStopBot))
	authed.HandleFunc("POST /api/bots/{botID}/resume-hops", s.withBotAccess(model.PodRoleEditor, s.handleResumeHops))
	authed.HandleFunc("POST /api/bots/{botID}/compact", s.withBotAccess(model.PodRoleEditor, s.handleCompactBot))
	authed.HandleFunc("GET /api/bots/{botID}/schedules", s.withBotAccess(model.PodRoleViewer, s.handleListSchedules))
	authed.HandleFunc("DELETE /api/bots/{botID}/schedules/{scheduleID}", s.withBotAccess(model.PodRoleEditor, s.handleCancelSchedule))

	// Bot tasks (Slice 4): child-task CRUD under a real parent bot.
	authed.HandleFunc("GET /api/bots/{botID}/tasks", s.withBotAccess(model.PodRoleViewer, s.handleListTasks))
	authed.HandleFunc("POST /api/bots/{botID}/tasks", s.withBotAccess(model.PodRoleEditor, s.handleCreateTask))
	authed.HandleFunc("POST /api/bots/{botID}/close", s.withBotAccess(model.PodRoleEditor, s.handleCloseTask))
	authed.HandleFunc("POST /api/bots/{botID}/reopen", s.withBotAccess(model.PodRoleEditor, s.handleReopenTask))

	// Pod files & media
	authed.HandleFunc("GET /api/pods/{podID}/files", s.withPodAccess(model.PodRoleViewer, s.handleGetPodFile))
	authed.HandleFunc("GET /api/pods/{podID}/workspace/list", s.withPodAccess(model.PodRoleViewer, s.handleListWorkspace))
	authed.HandleFunc("GET /api/pods/{podID}/workspace/view", s.withPodAccess(model.PodRoleViewer, s.handleViewWorkspaceFile))
	authed.HandleFunc("GET /api/pods/{podID}/workspace/export", s.withPodAccess(model.PodRoleOwner, s.handleExportWorkspace))
	authed.HandleFunc("POST /api/pods/{podID}/workspace/import", s.importOnce(s.withPodAccess(model.PodRoleOwner, s.handleImportWorkspace)))
	authed.HandleFunc("GET /api/imports/{importID}", s.handleGetImport)
	authed.HandleFunc("POST /api/pods/{podID}/workspace/reset", s.withPodAccess(model.PodRoleOwner, s.handleResetPodWorkspace))
	authed.HandleFunc("POST /api/pods/{podID}/workspace/upload", s.withPodAccess(model.PodRoleEditor, s.handleUploadWorkspaceFile))
	authed.HandleFunc("POST /api/pods/{podID}/workspace/delete", s.withPodAccess(model.PodRoleEditor, s.handleDeleteWorkspacePaths))
	authed.HandleFunc("POST /api/pods/{podID}/workspace/rename", s.withPodAccess(model.PodRoleEditor, s.handleRenameWorkspacePath))
	authed.HandleFunc("POST /api/pods/{podID}/workspace/move", s.withPodAccess(model.PodRoleEditor, s.handleMoveWorkspacePaths))
	authed.HandleFunc("POST /api/pods/{podID}/media", s.withPodAccess(model.PodRoleEditor, s.handleUploadMedia))
	authed.HandleFunc("GET /api/pods/{podID}/media/{filename}", s.withPodAccess(model.PodRoleViewer, s.handleGetMedia))

	// Webhook management (authenticated)
	authed.HandleFunc("GET /api/pods/{podID}/webhooks", s.withPodAccess(model.PodRoleViewer, s.handleListPodWebhooks))
	authed.HandleFunc("POST /api/pods/{podID}/webhooks", s.withPodWebhookAccess(s.handleCreateWebhook))
	authed.HandleFunc("PUT /api/webhooks/{webhookID}", s.withWebhookAccess(model.PodRoleEditor, s.handleUpdateWebhook))
	authed.HandleFunc("DELETE /api/webhooks/{webhookID}", s.withWebhookAccess(model.PodRoleEditor, s.handleDeleteWebhook))

	// Skills management
	authed.HandleFunc("GET /api/skills", s.handleListSkills)
	authed.HandleFunc("POST /api/skills/install", s.handleInstallSkill)
	authed.HandleFunc("POST /api/skills/sources/{sourceID}/update", s.handleUpdateSkillSource)
	authed.HandleFunc("DELETE /api/skills/sources/{sourceID}", s.handleDeleteSkillSource)

	// Embedded SPA UI fallback
	if s.deps.UIHandler != nil {
		authed.Handle("/", s.deps.UIHandler)
	} else {
		authed.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Ratchet Control Plane"))
		})
	}

	protected := s.deps.AuthMiddleware(s.csrfGuard(s.refuseForms(authed, s.admitUsers(authed))))
	s.mux.Handle("/", protected)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// encryptedPodsSandbox is the slice of SandboxManager that says whether
// encrypted Pods may be created or unlocked on its container host (not on
// one with SELinux enabled). *sandbox.SandboxManager implements it;
// s.deps.Sandbox is type-asserted to it.
type encryptedPodsSandbox interface {
	EncryptedPodsAvailable(ctx context.Context) error
	EncryptedPodsStatus(ctx context.Context) error
}

// encryptedPodsAvailable asks the sandbox afresh and returns nil when a new
// encrypted Pod may be created or unlocked, else an error (wrapping
// model.ErrEncryptedPodsUnavailable) whose message is the reason.
func (s *Server) encryptedPodsAvailable(ctx context.Context) error {
	if sb, ok := s.deps.Sandbox.(encryptedPodsSandbox); ok && sb != nil {
		return sb.EncryptedPodsAvailable(ctx)
	}
	return nil
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sttEnabled := s.deps.Transcriber != nil && s.deps.Transcriber.Enabled()
	ttsEnabled := s.deps.TTS != nil && s.deps.TTS.Enabled()
	user := s.deps.UserFromContext(r.Context())
	u := s.resolveUserReadOnly(r.Context(), user)
	autoLockS := s.deps.Cfg.DefaultAutoLockS
	if autoLockS <= 0 {
		autoLockS = model.DefaultAutoLockSeconds
	}
	var vaultInit bool
	var webauthnCount, wrappedCount int
	if s.deps.Store != nil && user != "" {
		if vcfg, creds, err := s.effectiveVaultConfig(r.Context(), user); err == nil {
			vaultInit = vcfg != nil
			webauthnCount = len(creds)
			// Only keys holding a PRF-wrapped Vault slot can unlock the Vault;
			// login-only passkeys count toward webauthn_count but not here.
			wrappedCount = len(vaultWrappedCredentials(creds))
		}
	}
	_, _, imageModel, imageGenEnabled := s.resolveUserImageSettings(r.Context(), user)
	llmSummary := s.accountLLMSummary(r.Context(), u.ID)
	resp := model.MeResponse{
		User:                      user,
		Username:                  u.Username,
		DisplayName:               u.DisplayName,
		Email:                     u.Email,
		Role:                      u.Role,
		MaxPods:                   s.effectiveUserMaxPods(u),
		MaxRunningPods:            firstPosInt(u.MaxRunningPods, s.deps.Cfg.DefaultUserMaxRunningPods),
		MaxTotalCPUs:              firstPosFloat(u.MaxTotalCPUs, s.deps.Cfg.DefaultUserMaxCPUs),
		MaxTotalMemoryMB:          firstPosInt64(u.MaxTotalMemoryMB, s.deps.Cfg.DefaultUserMaxMemoryMB),
		AuthMode:                  s.deps.Cfg.EffectiveAuthMode(),
		SearXNGEnabled:            s.deps.SearXNGEnabled,
		STTEnabled:                sttEnabled,
		TTSEnabled:                ttsEnabled,
		DefaultModel:              llmSummary.DefaultName,
		VisionModel:               llmSummary.DefaultVisionName,
		LLMBaseURL:                "",
		DefaultLLMModelID:         llmSummary.DefaultID,
		DefaultLLMModelName:       llmSummary.DefaultName,
		DefaultVisionLLMModelID:   llmSummary.DefaultVisionID,
		DefaultVisionLLMModelName: llmSummary.DefaultVisionName,
		LLMModelCount:             llmSummary.ModelCount,
		LLMReady:                  llmSummary.Ready,
		AllowPrivateLLMEndpoints:  !u.Disabled && (u.IsAdmin() || u.AllowPrivateLLMEndpoints),
		MaxBotHops:                s.deps.Cfg.MaxBotHops,
		DefaultPodCPUs:            s.deps.Cfg.DefaultPodCPUs,
		DefaultPodMemoryMB:        s.deps.Cfg.DefaultPodMemoryMB,
		MaxPodCPUs:                s.deps.Cfg.MaxPodCPUs,
		MaxPodMemoryMB:            s.deps.Cfg.MaxPodMemoryMB,
		DefaultAutoLockSeconds:    autoLockS,
		VaultInitialized:          vaultInit,
		HasUnlockFactors:          vaultInit && wrappedCount > 0,
		WebAuthnCount:             webauthnCount,
		VaultKeyCount:             wrappedCount,
		ImageGenEnabled:           imageGenEnabled,
		ImageGenModel:             imageModel,
		AvatarShadersEnabled:      s.deps.Cfg.AvatarShaders,
		PreviewEnabled:            s.preview != nil,
		PodPreviewEnabled:         s.preview != nil,
		PodPreviewCDPEnabled:      s.previewCDPEnabled(),
		MatrixEnabled:             s.deps.Cfg.MatrixEnabled && s.deps.Matrix != nil,
	}
	if sb, ok := s.deps.Sandbox.(encryptedPodsSandbox); ok && sb != nil {
		if err := sb.EncryptedPodsStatus(r.Context()); err != nil {
			resp.EncryptedPodsUnavailable = err.Error()
		}
	}
	if sttEnabled {
		resp.STTModel = s.deps.Transcriber.Model()
	}
	if ttsEnabled {
		resp.TTSDefaultVoice = s.deps.TTS.DefaultVoice()
	}
	writeJSON(w, http.StatusOK, resp)
}

// resolveUserImageSettings returns the user's own image settings, completed with the
// server's, and never those of another user. enabled is false when neither has a key or a URL.
func (s *Server) resolveUserImageSettings(ctx context.Context, user string) (baseURL, apiKey, modelName string, enabled bool) {
	var settings *model.UserSettings
	if s.deps.Store != nil && user != "" {
		if us, err := s.deps.Store.GetUserSettings(ctx, user); err == nil && us != nil {
			settings = us
		}
	}
	return s.imageAccount(ctx, user, settings)
}

// imageAccount completes the image settings of user with the server's.
func (s *Server) imageAccount(ctx context.Context, user string, us *model.UserSettings) (baseURL, apiKey, modelName string, enabled bool) {
	admin := us != nil && imagegen.IsSSH(us.ImageBaseURL) && s.resolveUserReadOnly(ctx, user).IsAdmin()
	return imagegen.Account(us, admin, s.deps.Cfg.ImageBaseURL, s.deps.Cfg.ImageAPIKey, s.deps.Cfg.ImageModel)
}

// serverImageURL returns the server's image URL as it is shown to a user: one who is no admin
// sees no more of an ssh:// address than its host.
func (s *Server) serverImageURL(admin bool) string {
	u := s.deps.Cfg.ImageBaseURL
	if admin || !imagegen.IsSSH(u) {
		return u
	}
	return imagegen.SSHHost(u)
}

// publicError returns err, of a request to one of baseURLs, which are the server's if they are
// ssh:// addresses, as user may read it; an empty user is a program or a device.
func (s *Server) publicError(ctx context.Context, user string, err error, baseURLs ...string) error {
	if s.resolveUserReadOnly(ctx, user).IsAdmin() {
		return err
	}
	for _, u := range baseURLs {
		err = sshconn.PublicError(u, err)
	}
	return err
}

// parseImageURL returns the image_base_url of a request, trimmed.
func parseImageURL(raw string) (string, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return "", nil
	}
	raw = sshconn.TrimURL(raw)
	return raw, imagegen.CheckURL(raw)
}

// ownImageURL returns the image_base_url to use or save for user, who asks for baseURL, or an
// error if it is an ssh:// address and user is no admin. The page sends back what it was
// shown as the server's own address, which means the server's for everyone.
func (s *Server) ownImageURL(ctx context.Context, user, baseURL string) (string, error) {
	if !imagegen.IsSSH(baseURL) || s.resolveUserReadOnly(ctx, user).IsAdmin() {
		return baseURL, nil
	}
	if baseURL == sshconn.TrimURL(s.deps.Cfg.ImageBaseURL) || baseURL == s.serverImageURL(false) {
		return "", nil
	}
	return "", errors.New(imagegen.AdminsOnly)
}

// maskAPIKey returns a never-raw hint for a stored API key.
func maskAPIKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) >= 8 {
		return key[:3] + "…" + key[len(key)-4:]
	}
	return "configured"
}

func normalizeImageAPIKey(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	return v
}

func (s *Server) accountImageSettingsResponse(ctx context.Context, user string, us *model.UserSettings) model.AccountImageSettingsResponse {
	resp := model.AccountImageSettingsResponse{
		User:           user,
		DefaultBaseURL: imagegen.DefaultBaseURL,
		DefaultModel:   imagegen.DefaultModel,
	}
	if us != nil {
		resp.User = us.User
		resp.ImageBaseURL = us.ImageBaseURL
		resp.ImageModel = us.ImageModel
		resp.HasAPIKey = us.ImageAPIKey != ""
		resp.APIKeyHint = maskAPIKey(us.ImageAPIKey)
		if us.ImageAPIKeyUnreadable {
			resp.HasAPIKey, resp.APIKeyHint = true, "cannot be read, enter it again"
		}
	}
	if resp.ImageModel == "" {
		resp.ImageModel = s.deps.Cfg.ImageModel
	}
	admin := s.resolveUserReadOnly(ctx, user).IsAdmin()
	usable := admin || !imagegen.IsSSH(resp.ImageBaseURL)
	switch same := imagegen.SameServer(resp.ImageBaseURL, s.deps.Cfg.ImageBaseURL); {
	case resp.ImageBaseURL == "" || same && !usable:
		resp.ImageBaseURL = s.serverImageURL(admin)
	case !usable:
		resp.KeyNotice = imagegen.AdminsOnly + ", so the saved one is not used"
	case !same && !resp.HasAPIKey:
		resp.KeyNotice = imagegen.NoKey
	}
	_, _, _, resp.Enabled = s.imageAccount(ctx, user, us)
	return resp
}

func (s *Server) handleGetAccountImageSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	user := s.deps.UserFromContext(r.Context())
	us, err := s.deps.Store.GetUserSettings(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.accountImageSettingsResponse(r.Context(), user, us))
}

func (s *Server) handleUpdateAccountImageSettings(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req model.AccountImageSettingsUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	clearKey := req.ClearAPIKey || (req.ImageAPIKey != nil && strings.TrimSpace(*req.ImageAPIKey) == "")

	existing, err := s.deps.Store.GetUserSettings(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var found model.UserSettings
	if existing != nil {
		found = *existing
	}
	// Clearing the key leaves the saved address, also one that could not be saved now.
	ownURL := found.ImageBaseURL
	askedURL, askedModel := ownURL, found.ImageModel
	setIfGiven(&askedURL, req.ImageBaseURL)
	if req.ImageModel != nil {
		askedModel = *req.ImageModel
	} else if askedURL != ownURL && s.checkImageServer(found, model.UserSettings{ImageBaseURL: ownURL, ImageAPIKey: "x"}, model.UserSettingsChange{ImageBaseURL: &askedURL}) != nil {
		askedModel = "" // the model was one of the other server: choose anew
	}
	givesURL := req.ImageBaseURL != nil || req.ImageAPIKey != nil // a new key goes to the address
	if givesURL && (!clearKey || sshconn.TrimURL(askedURL) != sshconn.TrimURL(ownURL)) {
		if ownURL, err = parseImageURL(askedURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if ownURL, err = s.ownImageURL(r.Context(), user, ownURL); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	settings := model.UserSettings{
		ImageBaseURL: ownURL,
		ImageAPIKey:  found.ImageAPIKey,
		ImageModel:   strings.TrimSpace(askedModel),

		ImageAPIKeyUnreadable: found.ImageAPIKeyUnreadable && !clearKey && req.ImageAPIKey == nil,
	}
	var change model.UserSettingsChange
	switch {
	case clearKey:
		settings.ImageAPIKey = ""
		change.ImageAPIKey = &settings.ImageAPIKey
	case req.ImageAPIKey != nil:
		settings.ImageAPIKey = normalizeImageAPIKey(*req.ImageAPIKey)
		change.ImageAPIKey = &settings.ImageAPIKey
	}
	// What is as it was found is not named, as in botChange: the page sends it along.
	named(&change.ImageBaseURL, found.ImageBaseURL, settings.ImageBaseURL)
	refuse := func(err error) bool {
		switch {
		case errors.Is(err, errImageServerNeedsKey):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errChangedMeanwhile):
			writeError(w, http.StatusConflict, err.Error())
		default:
			return false
		}
		return true
	}
	// Before the found key is sent anywhere, and again when this is saved.
	if refuse(s.checkImageServer(found, found, change)) {
		return
	}
	if settings.ImageModel == "" && !settings.ImageAPIKeyUnreadable {
		effectiveBase, effectiveKey, _, _ := s.imageAccount(r.Context(), user, &settings)
		if effectiveKey != "" || (effectiveBase != "" && !strings.Contains(strings.ToLower(effectiveBase), "api.openai.com")) {
			if _, rec, lerr := s.listImageModels(r.Context(), effectiveBase, effectiveKey); lerr == nil && rec != "" {
				settings.ImageModel = rec
			}
		}
	}
	named(&change.ImageModel, found.ImageModel, settings.ImageModel)
	_, saved, err := s.deps.Store.EditUserSettings(r.Context(), user, func(cur model.UserSettings) (model.UserSettingsChange, error) {
		return change, s.checkImageServer(found, cur, change)
	})
	if refuse(err) {
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.accountImageSettingsResponse(r.Context(), user, &saved))
}

var errImageServerNeedsKey = errors.New("changing image_base_url to another server requires replacing or clearing the saved image API key in the same request")

// checkImageServer says whether change, of a request that found the settings as found, may
// be made to cur, the settings as they are now: a stored key goes to no other server than
// the one it was stored for (as checkEndpointOrigin for LLM endpoints).
func (s *Server) checkImageServer(found, cur model.UserSettings, change model.UserSettingsChange) error {
	same := func(a, b string) bool { // empty: the server's
		return imagegen.SameServer(cmp.Or(a, s.deps.Cfg.ImageBaseURL), cmp.Or(b, s.deps.Cfg.ImageBaseURL))
	}
	if change.ImageBaseURL != nil {
		if (cur.ImageAPIKey != "" || cur.ImageAPIKeyUnreadable) && change.ImageAPIKey == nil && !same(*change.ImageBaseURL, cur.ImageBaseURL) {
			return errImageServerNeedsKey
		}
		return nil
	}
	if change.ImageAPIKey != nil && *change.ImageAPIKey != "" && !same(found.ImageBaseURL, cur.ImageBaseURL) {
		return errChangedMeanwhile // the key is for the server that was found
	}
	return nil
}

func (s *Server) listImageModels(ctx context.Context, baseURL, apiKey string) ([]string, string, error) {
	if s.deps.ImageGen != nil {
		return s.deps.ImageGen.ListModels(ctx, baseURL, apiKey)
	}
	client := imagegen.NewClient(s.deps.Cfg.ImageBaseURL, s.deps.Cfg.ImageAPIKey, s.deps.Cfg.ImageModel, nil)
	return client.ListModels(ctx, baseURL, apiKey)
}

func (s *Server) handleListAccountImageModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	user := s.deps.UserFromContext(r.Context())
	var req model.AccountImageModelsRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var baseURL string
	if req.ImageBaseURL != nil {
		var err error
		if baseURL, err = parseImageURL(*req.ImageBaseURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	apiKey := normalizeImageAPIKey(req.ImageAPIKey)
	var existing *model.UserSettings
	if req.ImageBaseURL == nil || apiKey == "" {
		var err error
		if existing, err = s.deps.Store.GetUserSettings(r.Context(), user); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	if existing != nil && req.ImageBaseURL == nil {
		baseURL = existing.ImageBaseURL
	}
	baseURL, err := s.ownImageURL(r.Context(), user, baseURL)
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	// The saved key is for the saved URL's server.
	if existing != nil && apiKey == "" && s.checkImageServer(*existing, *existing, model.UserSettingsChange{ImageBaseURL: &baseURL}) == nil {
		if existing.ImageAPIKeyUnreadable {
			writeError(w, http.StatusBadRequest, "the saved image API key cannot be read: enter it again")
			return
		}
		apiKey = existing.ImageAPIKey
	}
	baseURL, apiKey, _, _ = s.imageAccount(r.Context(), user, &model.UserSettings{ImageBaseURL: baseURL, ImageAPIKey: apiKey})
	models, rec, err := s.listImageModels(r.Context(), baseURL, apiKey)
	if err != nil {
		writeError(w, http.StatusBadGateway, s.publicError(r.Context(), user, err, baseURL).Error())
		return
	}
	if models == nil {
		models = []string{}
	}
	writeJSON(w, http.StatusOK, model.AccountImageModelsResponse{
		Models:      models,
		Recommended: rec,
	})
}

func validateAvatarConfig(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 32768 {
		return fmt.Errorf("avatar_config must be at most 32768 bytes")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return fmt.Errorf("avatar_config must be a valid JSON object")
	}
	// A bot's own shader is bounded however it got here.
	if v, ok := m[model.AvatarShaderKey]; ok {
		src, isStr := v.(string)
		if !isStr {
			return fmt.Errorf("avatar_config shader must be a string")
		}
		if err := model.ValidateAvatarShader(src); err != nil {
			return fmt.Errorf("avatar_config shader: %w", err)
		}
	}
	return nil
}

// ensureDefaultRatchetThemeConfig injects a random ratchet color theme into a
// bot's avatar_config whenever the active head is the default "ratchet" shader
// and neither "ratchetTheme" nor "theme" is already set. It returns the original
// config untouched when the head is goldeneye/cyber or a theme is present.
func ensureDefaultRatchetThemeConfig(avatarHead, rawConfig string) string {
	if avatarHead != "" && avatarHead != model.AvatarHeadRatchet {
		return rawConfig
	}
	m := map[string]any{}
	if strings.TrimSpace(rawConfig) != "" {
		if err := json.Unmarshal([]byte(rawConfig), &m); err != nil {
			return rawConfig
		}
	}
	if theme, _ := m["ratchetTheme"].(string); strings.TrimSpace(theme) != "" {
		return rawConfig
	}
	if theme, _ := m["theme"].(string); strings.TrimSpace(theme) != "" {
		return rawConfig
	}
	m["ratchetTheme"] = model.RandomRatchetTheme()
	b, err := json.Marshal(m)
	if err != nil {
		return rawConfig
	}
	return string(b)
}

// handleTranscribe accepts a recorded voice clip (multipart file or base64
// JSON) and returns server-side transcription.
func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if s.deps.Transcriber == nil || !s.deps.Transcriber.Enabled() {
		writeError(w, http.StatusServiceUnavailable, "voice transcription is not configured (set RATCHET_STT_BASE_URL)")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)

	var treq model.TranscribeRequest
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "multipart/form-data"):
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
			return
		}
		file, fh, err := r.FormFile("file")
		if err != nil {
			file, fh, err = r.FormFile("audio")
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "missing audio file field")
			return
		}
		defer file.Close()
		audio, err := io.ReadAll(file)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to read audio")
			return
		}
		treq.Audio = audio
		treq.Filename = fh.Filename
		treq.ContentType = fh.Header.Get("Content-Type")
		treq.Language = r.FormValue("language")
		treq.TranscriptMode = r.FormValue("transcript_mode")

	case strings.HasPrefix(ct, "application/json"):
		var body struct {
			DataURL        string `json:"data_url"`
			AudioBase64    string `json:"audio_base64"`
			Filename       string `json:"filename"`
			Language       string `json:"language"`
			TranscriptMode string `json:"transcript_mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		var audio []byte
		var err error
		if body.DataURL != "" {
			b64 := body.DataURL
			if i := strings.IndexByte(b64, ','); i >= 0 {
				b64 = b64[i+1:]
			}
			audio, err = base64.StdEncoding.DecodeString(b64)
		} else {
			audio, err = base64.StdEncoding.DecodeString(body.AudioBase64)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid audio base64: "+err.Error())
			return
		}
		treq.Audio = audio
		treq.Filename = body.Filename
		treq.Language = body.Language
		treq.TranscriptMode = body.TranscriptMode

	default:
		writeError(w, http.StatusBadRequest, "unsupported content type (use multipart/form-data or application/json)")
		return
	}

	resp, err := s.deps.Transcriber.Transcribe(r.Context(), treq)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{
				Level:   "error",
				Source:  "stt",
				Message: "Voice transcription failed",
				Details: err.Error(),
			})
		}
		writeError(w, http.StatusBadGateway, s.publicError(r.Context(), s.deps.UserFromContext(r.Context()), err, s.deps.Cfg.STTBaseURL).Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListLogs(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Logs == nil {
		writeJSON(w, http.StatusOK, []model.LogEntry{})
		return
	}
	list := s.deps.Logs.List()
	if list == nil {
		list = []model.LogEntry{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleClearLogs(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Logs != nil {
		s.deps.Logs.Clear()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	if s.deps.Hub == nil {
		writeError(w, http.StatusServiceUnavailable, "event hub unavailable")
		return
	}
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	var clientID string
	var ch <-chan model.SSEEvent
	var unsub func()
	if roleSub, ok := s.deps.Presence.(interface {
		SubscribeClientWithRole(userID string, isAdmin bool) (string, <-chan model.SSEEvent, func())
	}); ok {
		clientID, ch, unsub = roleSub.SubscribeClientWithRole(u.ID, u.IsAdmin())
	} else if s.deps.Presence != nil {
		clientID, ch, unsub = s.deps.Presence.SubscribeClient(u.ID)
	} else {
		ch, unsub = s.deps.Hub.Subscribe()
	}
	defer unsub()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	if clientID != "" {
		b, _ := json.Marshal(model.SSEEvent{Type: "connected", Payload: map[string]string{"client_id": clientID}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	}
	flusher.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, "event: ping\ndata: {}\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open || r.Context().Err() != nil { // what is left in ch is no longer for them
				return
			}
			s.completeEvent(&ev)
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

// completeEvent fills in what the API derives of a bot or a Pod, as in its other answers:
// the page takes the whole record from the event, whoever published it.
func (s *Server) completeEvent(ev *model.SSEEvent) {
	switch rec := ev.Payload.(type) {
	case model.Bot:
		rec.BashWritesNote = bashgate.SSHWriteNote(rec.Env)
		ev.Payload = rec
	case model.Pod:
		s.decoratePod(&rec)
		ev.Payload = rec
	}
}

func (s *Server) podVMStatus(ctx context.Context, pod model.Pod) model.PodVMStatus {
	if s.deps.Sandbox == nil {
		return s.podVMStatusFrom(pod, model.PodVMStatus{}, errors.ErrUnsupported)
	}
	st, err := s.deps.Sandbox.PodStatus(ctx, pod)
	return s.podVMStatusFrom(pod, st, err)
}

// saysNoneRuns: err is why no container of the Pod can run, in words for its members.
func saysNoneRuns(err error) bool {
	return errors.Is(err, sandbox.ErrForeignInstance) || errors.Is(err, model.ErrEncryptedPodsUnavailable)
}

// noStatus is why a page that asks again gets no status of a Pod: any other failure than those
// that say that none runs tells as little as no answer, not that the Pod is stopped.
func noStatus(err error) error {
	if err == nil || saysNoneRuns(err) {
		return err
	}
	return context.DeadlineExceeded
}

// podVMStatusUnlocked is podVMStatus for all pages after an unlock of pod. A failure is told as
// PodStateUnknown (noStatus), with which they show the Pod as unlocked and ask again.
func (s *Server) podVMStatusUnlocked(ctx context.Context, pod model.Pod) model.PodVMStatus {
	if s.deps.Sandbox == nil {
		return s.podVMStatus(ctx, pod)
	}
	st, err := s.deps.Sandbox.PodStatus(ctx, pod)
	return s.podVMStatusFrom(pod, st, noStatus(err))
}

// podVMStatusSoon is podVMStatus for a request that has more to do: it does not wait long
// for a sandbox that hangs, or for a Pod that starts. Without an answer in time, or with a
// failure (noStatus), the state is PodStateUnknown.
func (s *Server) podVMStatusSoon(ctx context.Context, pod model.Pod) (st model.PodVMStatus, answered bool) {
	if s.deps.Sandbox == nil {
		return s.podVMStatusFrom(pod, st, errors.ErrUnsupported), true
	}
	st, answered, err := actor.PodStatusSoon(ctx, s.deps.Sandbox, pod)
	if !answered {
		err = context.DeadlineExceeded
	}
	st = s.podVMStatusFrom(pod, st, noStatus(err))
	return st, st.State != model.PodStateUnknown
}

// podTopSoon is the state of pod with its processes, within PodStatusTimeout. Whether the
// sandbox answers is told by its status alone: the processes of a busy Pod take longer, and
// until they are there it is the last ones, marked as such. After a kill only a gathering that
// began since makes them new ones, and err is always nil: the kill was sent, so that why there is
// no list is only told in the state. The caller need not log err.
func (s *Server) podTopSoon(ctx context.Context, pod model.Pod, afterKill bool) (st model.PodVMStatus, err error) {
	defer func() {
		if st.Locked { // its key went meanwhile
			st.Processes = nil
		}
	}()
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), actor.PodStatusTimeout)
	defer cancel()
	top, status := actor.AskPodTop(ctx, s.deps.Sandbox, pod, afterKill), actor.AskPodStatus(ctx, s.deps.Sandbox, pod)
	select {
	case <-top.Done():
		if st, err = top.Result(); err == nil && !top.Current() {
			break
		}
		if err == nil || (!afterKill && !errors.Is(err, context.DeadlineExceeded)) {
			s.logTopFailure(ctx, pod, actor.KeptPodTop(s.deps.Sandbox, pod.ID))
			return st, err
		}
	case <-wait.Done():
	}
	select {
	case <-status.Done():
	case <-wait.Done():
	}
	serr := context.DeadlineExceeded
	select {
	case <-status.Done(): // also if both were
		st, serr = status.Result()
	default:
		st = model.PodVMStatus{}
	}
	st = s.podVMStatusFrom(pod, st, noStatus(serr))
	st.Processes = nil // with the engine's PIDs, not those in the container
	if err != nil && afterKill {
		defer func(err error) { // also if nothing is kept of it, or the state is not known
			if st.ProcessesError == "" {
				st.ProcessesError = topFailureText(err)
			}
		}(err)
		s.logTopFailure(ctx, pod, actor.KeptPodTop(s.deps.Sandbox, pod.ID))
	}
	switch {
	case st.State == "locked" || st.Locked:
		actor.ForgetPodTop(s.deps.Sandbox, pod.ID)
	case st.State == model.PodStateUnknown || st.State == "reaped":
	case err != nil && !afterKill:
		s.logTopFailure(ctx, pod, actor.KeptPodTop(s.deps.Sandbox, pod.ID))
		return st, err
	default:
		s.fillLastTop(ctx, pod, &st)
	}
	return st, nil
}

// fillLastTop puts what is kept of the processes of pod into st, while newer ones are gathered.
func (s *Server) fillLastTop(ctx context.Context, pod model.Pod, st *model.PodVMStatus) {
	st.ProcessesPending = true
	last := actor.KeptPodTop(s.deps.Sandbox, pod.ID)
	if last.Has && last.Status.ContainerID == st.ContainerID {
		st.Processes, st.UserProcs, st.ProcessesAgeSec = last.Status.Processes, last.Status.UserProcs, last.Age.Seconds()
		st.ProcessesFromEngine, st.ProcessesBeforeKill = last.Status.ProcessesFromEngine, last.BeforeKill
	}
	if last.Err == nil {
		return
	}
	st.ProcessesError, st.ProcessesErrorAgeSec = topFailureText(last.Err), last.ErrAge.Seconds()
	s.logTopFailure(ctx, pod, last)
}

func topFailureText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "the processes could not be listed in time"
	}
	return err.Error()
}

// podVMStatusesSoon is podVMStatusSoon of each of pods, which together take no longer.
func (s *Server) podVMStatusesSoon(ctx context.Context, pods []model.Pod) []model.PodVMStatus {
	out := make([]model.PodVMStatus, len(pods))
	var wg sync.WaitGroup
	for i, p := range pods {
		wg.Go(func() { out[i], _ = s.podVMStatusSoon(ctx, p) })
	}
	wg.Wait()
	return out
}

// podVMStatusFrom completes what the sandbox answered about pod.
func (s *Server) podVMStatusFrom(pod model.Pod, st model.PodVMStatus, err error) model.PodVMStatus {
	if err == nil {
		st.ImageQuarantined = st.ImageQuarantined || pod.SandboxImageStatusFor(s.operatorSandboxImage()) == model.SandboxImageStatusQuarantined
		s.overlayVaultLockState(pod, &st)
		return st
	}
	st = model.PodVMStatus{
		PodID:         pod.ID,
		PodSlug:       pod.Slug,
		State:         "reaped",
		ContainerName: sandbox.PodContainerName(pod),
		Image:         pod.SandboxImage,
	}
	// The container under the Pod's name is another instance's: say so,
	// rather than a bare "reaped" (backlog #139). So too if the host can run no encrypted Pod.
	if saysNoneRuns(err) {
		st.Error = err.Error()
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		st.State, st.Error = model.PodStateUnknown, "the sandbox did not answer in time"
	}
	st.ImageQuarantined = pod.SandboxImageStatusFor(s.operatorSandboxImage()) == model.SandboxImageStatusQuarantined
	s.overlayVaultLockState(pod, &st)
	if st.Locked && st.State == model.PodStateUnknown { // nothing runs in it
		st.State, st.Error = "locked", ""
	}
	return st
}

func (s *Server) overlayVaultLockState(pod model.Pod, st *model.PodVMStatus) {
	if !pod.Encrypted {
		return
	}
	st.Encrypted = true
	if s.deps.Vault == nil {
		st.Locked = true
		st.UnlockedUntil = nil
		if pod.AutoLockSeconds > 0 {
			st.AutoLockSeconds = pod.AutoLockSeconds
		} else {
			st.AutoLockSeconds = model.DefaultAutoLockSeconds
		}
		if st.State == "reaped" {
			st.State = "locked"
		}
		return
	}
	locked, until := s.deps.Vault.PodLockState(pod)
	st.Locked = locked
	st.UnlockedUntil = until
	st.AutoLockSeconds = s.deps.Vault.PodAutoLockSeconds(pod)
	if locked && st.State == "reaped" {
		st.State = "locked"
	}
}

func (s *Server) isPodLocked(pod model.Pod) bool {
	if !pod.Encrypted {
		return false
	}
	if s.deps.Vault == nil {
		return true
	}
	locked, _ := s.deps.Vault.PodLockState(pod)
	return locked
}

func (s *Server) publishWorkspaceChanged(pod model.Pod, paths []string, reason string) {
	if s.deps.Hub == nil || s.isPodLocked(pod) {
		return
	}
	var cleaned []string
	for _, p := range paths {
		if c := strings.TrimSpace(p); c != "" {
			cleaned = append(cleaned, c)
		}
	}
	s.deps.Hub.Publish(model.SSEEvent{
		Type:  "workspace_changed",
		PodID: pod.ID,
		Payload: model.WorkspaceChangedPayload{
			PodID:  pod.ID,
			Paths:  cleaned,
			Reason: reason,
		},
	})
}

// requireUnlockedBot resolves a botID's bot+pod, writing a 404/423 response and
// returning ok=false when missing or when the Pod is locked.
func (s *Server) requireUnlockedBot(w http.ResponseWriter, r *http.Request) (model.Bot, model.Pod, bool) {
	bot, err := s.deps.Store.GetBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeStoreError(w, err)
		return model.Bot{}, model.Pod{}, false
	}
	pod, err := s.deps.Store.GetPod(r.Context(), bot.PodID)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Bot{}, model.Pod{}, false
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return model.Bot{}, model.Pod{}, false
	}
	return bot, pod, true
}

// applyBotLiveState overlays the actor's in-memory live turn state onto a
// durable Bot record. When the actor has live state for the bot, the bot's
// state, current activity, and monotonic seq are replaced with the live values
// so a browser reload mid-turn sees the in-flight turn rather than the stale
// durable state. Bot.BashWritesNote is filled in too.
func (s *Server) applyBotLiveState(b *model.Bot) {
	if b != nil {
		b.BashWritesNote = bashgate.SSHWriteNote(b.Env)
	}
	if s.deps.Actor == nil || b == nil {
		return
	}
	ls, ok := s.deps.Actor.LiveState(b.ID)
	if !ok {
		// No state change since this daemon started: the durable state is
		// current, and it must carry a seq that beats the previous process's
		// (a browser drops a lower or missing seq), or a bot healed from
		// thinking/compacting at boot stays frozen in an open page.
		b.StateSeq = s.deps.Actor.BootSeq()
		return
	}
	if ls.State != "" {
		b.State = ls.State
	}
	b.CurrentActivity = ls.CurrentActivity
	b.StateSeq = ls.Seq
}

func (s *Server) handleListPods(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	pods, err := s.deps.Store.ListPodsForUser(r.Context(), u.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	approvalCounts := s.pendingApprovalCountMap(r.Context())
	bootCounts := s.pendingBootApprovalCounts(r.Context())
	out := make([]model.PodWithDetails, 0, len(pods))
	vms := s.podVMStatusesSoon(r.Context(), pods)
	for i, p := range pods {
		vm := vms[i]
		locked := s.isPodLocked(p)
		p.Locked = vm.Locked
		p.QuotaCPUCap, p.QuotaMemoryCapMB = vm.QuotaCPUCap, vm.QuotaMemoryCapMB
		s.decoratePod(&p)
		bots := []model.Bot{}
		if !locked {
			bots, err = s.deps.Store.ListBotsByPod(r.Context(), p.ID)
			if err != nil {
				s.writeStoreError(w, err)
				return
			}
			if bots == nil {
				bots = []model.Bot{}
			}
			for i := range bots {
				s.applyBotLiveState(&bots[i])
			}
		}
		if err := s.attachNestedTasks(r.Context(), p, bots); err != nil {
			s.writeStoreError(w, err)
			return
		}
		out = append(out, model.PodWithDetails{
			Pod:                  p,
			MemberRole:           s.resolvePodMemberRole(r.Context(), p, u),
			VMStatus:             vm,
			Bots:                 bots,
			ServicesSummary:      s.podServicesSummary(p, vm, locked),
			PendingApprovalCount: approvalCounts[p.ID],

			PendingBootApprovalCount: bootCounts[p.ID],
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// podServicesSummaryProvider is the sandbox's cached services state, read
// for the Pod list (s.deps.Sandbox is type-asserted to it).
type podServicesSummaryProvider interface {
	CachedPodServices(pod model.Pod, containerID string) (podsvc.Event, bool)
}

// podServicesSummary is a Pod list entry's services_summary: the live part
// any member may see (what GET /api/pods/{id}/services gives a member who is
// not the owner), from the sandbox's cache for the container the Pod's VM
// status names. nil for a locked or stopped Pod or when nothing is cached:
// it never execs, boots or waits.
func (s *Server) podServicesSummary(pod model.Pod, vm model.PodVMStatus, locked bool) *podsvc.Event {
	if locked || vm.Locked || vm.ContainerID == "" {
		return nil
	}
	prov, ok := s.deps.Sandbox.(podServicesSummaryProvider)
	if !ok {
		return nil
	}
	ev, ok := prov.CachedPodServices(pod, vm.ContainerID)
	if !ok || ev.PodID != pod.ID || !ev.ContainerRunning {
		return nil
	}
	return &ev
}

// handleReorderPods persists a new drag-and-drop ordering for the user's Pods.
func (s *Server) handleReorderPods(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req model.ReorderPodsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.PodIDs) == 0 {
		writeError(w, http.StatusBadRequest, "pod_ids must not be empty")
		return
	}
	if err := s.deps.Store.ReorderPodsForUser(r.Context(), u.ID, req.PodIDs); err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pods_reordered", UserID: u.ID, Payload: map[string]any{"pod_ids": req.PodIDs}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pod_ids": req.PodIDs})
}

// handleReorderPodBots persists a new drag-and-drop ordering for a Pod's Bots.
func (s *Server) handleReorderPodBots(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	var req model.ReorderPodBotsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.BotIDs) == 0 {
		writeError(w, http.StatusBadRequest, "bot_ids must not be empty")
		return
	}
	if err := s.deps.Store.ReorderPodBots(r.Context(), pod.ID, req.BotIDs); err != nil {
		if strings.Contains(err.Error(), "does not belong to pod") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{
			Type:    "bots_reordered",
			PodID:   pod.ID,
			Payload: map[string]any{"pod_id": pod.ID, "bot_ids": req.BotIDs},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pod_id": pod.ID, "bot_ids": req.BotIDs})
}

type podMutationRequest struct {
	model.Pod
	EnvPtr           *map[string]string `json:"env"`
	CPULimitPtr      *float64           `json:"cpu_limit"`
	MemoryLimitMBPtr *int64             `json:"memory_limit_mb"`
	SSHEnabledPtr    *bool              `json:"ssh_enabled,omitempty"`
	SpeechEnabledPtr *bool              `json:"speech_enabled,omitempty"`
	ExtraPackagesPtr *[]string          `json:"extra_packages,omitempty"`

	DisplayNamePtr             *string   `json:"display_name"`
	DisabledSkillsPtr          *[]string `json:"disabled_skills"`
	PrivilegedPtr              *bool     `json:"privileged"`
	AllowPrivilegedMessagesPtr *bool     `json:"allow_privileged_messages"`
	AllowedPrivilegedPodsPtr   *[]string `json:"allowed_privileged_pods"`
}

func (s *Server) validatePodLimits(cpu float64, memMB int64) error {
	if err := model.CheckPodLimits(cpu, memMB); err != nil {
		return err
	}
	if cpu > 0 && cpu < 0.05 {
		return errors.New("cpu_limit must be 0 (unlimited) or at least 0.05 cores")
	}
	if s.deps.Cfg.MaxPodCPUs > 0 && cpu > s.deps.Cfg.MaxPodCPUs {
		return fmt.Errorf("cpu_limit exceeds Control Plane maximum (%g cores)", s.deps.Cfg.MaxPodCPUs)
	}
	if memMB > 0 && memMB < 16 {
		return errors.New("memory_limit_mb must be 0 (unlimited) or at least 16 MB")
	}
	if s.deps.Cfg.MaxPodMemoryMB > 0 && memMB > s.deps.Cfg.MaxPodMemoryMB {
		return fmt.Errorf("memory_limit_mb exceeds Control Plane maximum (%d MB)", s.deps.Cfg.MaxPodMemoryMB)
	}
	return nil
}

func slugifyPodName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func (s *Server) resolveNewPodSlugAndName(ctx context.Context, userID string, req *model.Pod) error {
	req.Slug = strings.TrimSpace(req.Slug)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	if req.Slug != "" {
		if req.DisplayName == "" {
			req.DisplayName = req.Slug
		}
		return nil
	}

	pods, err := s.deps.Store.ListPodsForUser(ctx, userID)
	if err != nil {
		return err
	}
	taken := make(map[string]bool, len(pods))
	for _, p := range pods {
		taken[p.Slug] = true
	}

	if req.DisplayName == "" {
		for n := 1; ; n++ {
			cand := fmt.Sprintf("pod-%d", n)
			if !taken[cand] {
				req.Slug = cand
				req.DisplayName = fmt.Sprintf("Pod %d", n)
				return nil
			}
		}
	}

	base := slugifyPodName(req.DisplayName)
	if base == "" {
		for n := 1; ; n++ {
			cand := fmt.Sprintf("pod-%d", n)
			if !taken[cand] {
				req.Slug = cand
				return nil
			}
		}
	}
	if !taken[base] {
		req.Slug = base
		return nil
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !taken[cand] {
			req.Slug = cand
			return nil
		}
	}
}

// createPod returns the new Pod's id, "" if there is none.
func (s *Server) createPod(w http.ResponseWriter, r *http.Request) (podID string) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var body podMutationRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req := body.Pod
	setIfGiven(&req.DisplayName, body.DisplayNamePtr)
	setIfGiven(&req.DisabledSkills, body.DisabledSkillsPtr)
	setIfGiven(&req.Privileged, body.PrivilegedPtr)
	setIfGiven(&req.AllowPrivilegedMessages, body.AllowPrivilegedMessagesPtr)
	setIfGiven(&req.AllowedPrivilegedPods, body.AllowedPrivilegedPodsPtr)
	req.QuotaCPUCap, req.QuotaMemoryCapMB = 0, 0 // the server's to say
	if req.Privileged && !u.IsAdmin() {
		writeError(w, http.StatusForbidden, "only admins may create privileged Pods")
		return
	}
	if maxPods := s.effectiveUserMaxPods(u); maxPods > 0 {
		if count, cerr := s.deps.Store.CountPodsByOwner(r.Context(), u.ID); cerr == nil && count >= maxPods {
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("pod quota reached (%d/%d)", count, maxPods))
			return
		}
	}
	if body.EnvPtr != nil {
		if err := model.ValidatePodEnv(*body.EnvPtr); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Env = *body.EnvPtr
	}
	if body.CPULimitPtr != nil {
		req.CPULimit = *body.CPULimitPtr
	} else if s.deps.Cfg.DefaultPodCPUs > 0 {
		req.CPULimit = s.deps.Cfg.DefaultPodCPUs
	}
	if body.MemoryLimitMBPtr != nil {
		req.MemoryLimitMB = *body.MemoryLimitMBPtr
	} else if s.deps.Cfg.DefaultPodMemoryMB > 0 {
		req.MemoryLimitMB = s.deps.Cfg.DefaultPodMemoryMB
	}
	if body.SSHEnabledPtr != nil {
		req.SSHEnabled = *body.SSHEnabledPtr
	}
	if body.SpeechEnabledPtr != nil {
		req.SpeechEnabled = *body.SpeechEnabledPtr
	}
	if body.ExtraPackagesPtr != nil {
		cleanPkgs, err := model.ValidateAptPackages(*body.ExtraPackagesPtr)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.ExtraPackages = cleanPkgs
	}
	if req.EgressPolicy != nil {
		cleanPol, err := model.NormalizeAndValidateEgressPolicy(req.EgressPolicy)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.EgressPolicy = &cleanPol
	}
	if err := s.validatePodLimits(req.CPULimit, req.MemoryLimitMB); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.resolveNewPodSlugAndName(r.Context(), u.ID, &req); err != nil {
		s.writeStoreError(w, err)
		return
	}
	// Explicit and generated slugs alike must use the documented charset.
	if err := model.ValidatePodSlug(req.Slug); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.ID = uuid.NewString()
	req.OwnerUserID = u.ID
	req.CreatedBy = u.ID
	// "" stores "use the server default", so the Pod follows later changes
	// to RATCHET_SANDBOX_IMAGE; only admins may name another image.
	req.SandboxImage, req.SandboxImageSetBy = "", ""
	img, setBy, status, msg := s.resolveSandboxImageRequest(u, body.Pod.SandboxImage, "", "")
	if status != 0 {
		writeError(w, status, msg)
		return
	}
	req.SandboxImage, req.SandboxImageSetBy = img, setBy
	if req.IdleReapSeconds <= 0 {
		req.IdleReapSeconds = s.deps.Cfg.DefaultIdleReapS
	}

	var initialDEK []byte
	if req.Encrypted {
		if err := s.encryptedPodsAvailable(r.Context()); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if s.deps.Vault == nil {
			writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
			return
		}
		vcfg, err := s.deps.Store.GetVaultConfig(r.Context(), req.CreatedBy)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if vcfg == nil || strings.TrimSpace(vcfg.PublicKeyB64) == "" {
			writeError(w, http.StatusBadRequest, "Initialize Vault Security (register a hardware security key) before creating an encrypted Pod.")
			return
		}
		if req.AutoLockSeconds <= 0 {
			req.AutoLockSeconds = s.deps.Cfg.DefaultAutoLockS
			if req.AutoLockSeconds <= 0 {
				req.AutoLockSeconds = model.DefaultAutoLockSeconds
			}
		}
		if req.AutoLockSeconds < 60 {
			req.AutoLockSeconds = 60
		}
		dek, err := vault.GenerateDEK()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "generate pod volume key: "+err.Error())
			return
		}
		sealed, err := vault.SealPodDEKToPublicKey(vcfg.PublicKeyB64, req.ID, dek)
		if err != nil {
			vault.ZeroBytes(dek)
			writeError(w, http.StatusInternalServerError, "seal pod volume key: "+err.Error())
			return
		}
		req.EncryptedDEK = sealed
		initialDEK = dek
		defer vault.ZeroBytes(initialDEK)
	} else {
		req.EncryptedDEK = ""
		req.AutoLockSeconds = 0
	}

	// Unlock the fresh DEK in RAM BEFORE CreatePod so the store can seal
	// env_json with the real key while writing the new Pod row.
	if req.Encrypted && len(initialDEK) == 32 && s.deps.Vault != nil {
		s.deps.Vault.UnlockPodWithDEK(req, initialDEK)
	}

	created, err := s.deps.Store.CreatePod(r.Context(), req)
	if err != nil {
		if req.Encrypted && s.deps.Vault != nil {
			s.deps.Vault.LockPod(req.ID)
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Auto-create a default bot named after the Pod so every Pod starts with at
	// least one agent ready to receive messages. Roll the Pod back if this fails.
	defaultBotDisplayName := created.DisplayName
	if strings.TrimSpace(defaultBotDisplayName) == "" {
		defaultBotDisplayName = created.Slug
	}
	if _, err := s.deps.Store.CreateBot(r.Context(), model.Bot{
		PodID:         created.ID,
		Name:          created.Slug,
		DisplayName:   defaultBotDisplayName,
		Model:         "",
		ContextWindow: 0, // inherit from resolved model / server default
		DefaultCwd:    "/workspace",
		State:         model.BotStateSleeping,
		AvatarConfig:  ensureDefaultRatchetThemeConfig("", ""),
	}); err != nil {
		if created.Encrypted && s.deps.Vault != nil {
			s.deps.Vault.LockPod(created.ID)
		}
		if derr := s.deps.Store.DeletePod(r.Context(), created.ID); derr == nil && s.deps.Vault != nil {
			s.deps.Vault.ForgetPod(created.ID)
		}
		writeError(w, http.StatusInternalServerError, "create default bot: "+err.Error())
		return
	}

	created.Locked = s.isPodLocked(created) // its owner can have locked it since CreatePod
	s.decoratePod(&created)
	writeJSON(w, http.StatusCreated, created)
	return created.ID
}

func (s *Server) handleGetPod(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	bots := []model.Bot{}
	if !s.isPodLocked(pod) {
		bots, err = s.deps.Store.ListBotsByPod(r.Context(), pod.ID)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if bots == nil {
			bots = []model.Bot{}
		}
		for i := range bots {
			s.applyBotLiveState(&bots[i])
		}
	}
	if err := s.attachNestedTasks(r.Context(), pod, bots); err != nil {
		s.writeStoreError(w, err)
		return
	}
	u := s.resolveUserReadOnly(r.Context(), s.deps.UserFromContext(r.Context()))
	vm, _ := s.podVMStatusSoon(r.Context(), pod)
	pod.Locked = vm.Locked
	pod.QuotaCPUCap, pod.QuotaMemoryCapMB = vm.QuotaCPUCap, vm.QuotaMemoryCapMB
	s.decoratePod(&pod)
	writeJSON(w, http.StatusOK, model.PodWithDetails{
		Pod:                  pod,
		MemberRole:           s.resolvePodMemberRole(r.Context(), pod, u),
		VMStatus:             vm,
		Bots:                 bots,
		PendingApprovalCount: s.pendingApprovalCountForPod(r.Context(), pod.ID),

		PendingBootApprovalCount: s.pendingBootApprovalCounts(r.Context())[pod.ID],
	})
}

func (s *Server) handleUpdatePod(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	existing, firewalls, err := s.podAndFirewalls(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var body podMutationRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if slug := strings.TrimSpace(body.Pod.Slug); slug != "" && slug != strings.TrimSpace(existing.Slug) {
		s.writeStoreError(w, model.ErrPodSlugFixed)
		return
	}
	change, status, err := s.podChange(u, existing, body)
	if err != nil {
		if status == 0 {
			s.writeStoreError(w, err)
		} else {
			writeError(w, status, err.Error())
		}
		return
	}
	// A policy that is stored already can be one that was never applied: the user sends it
	// again after a failure, or a request that stored it still waits and can fail.
	// So it counts from now on, and that one does not take it back.
	arrived := existing
	var firewall *firewallWrite
	saved := false
	// notSaved ends a resent policy whose request is refused with err.
	notSaved := func(err error) error {
		if firewall == nil {
			return err
		}
		if back := s.takeBackFirewall(r.Context(), arrived, firewall); back.err != nil {
			err = fmt.Errorf("%w; a firewall policy that was not applied could not be taken back either", err)
		} else if back.again != nil {
			err = fmt.Errorf("%w; the stored firewall policy could not be applied again: %v", err, back.again)
		}
		firewall = nil
		return err
	}
	defer func() {
		if saved && firewall != nil { // what is stored and not taken back below stays
			s.firewallWrites.applied(arrived.ID, firewall)
		} else {
			_ = notSaved(nil)
		}
	}()
	if body.EgressPolicy != nil && change.EgressPolicy == nil {
		known := false
		_, _, err := s.deps.Store.EditPod(r.Context(), arrived.ID, func(cur model.Pod) (model.PodChange, error) {
			firewall, known = s.firewallWrites.resend(arrived.ID, arrived.EgressPolicy, cur.EgressPolicy, firewalls)
			return model.PodChange{}, nil
		})
		if err != nil {
			s.writeStoreError(w, notSaved(err))
			return
		}
		if !known {
			writeError(w, http.StatusConflict, "nothing was saved: the firewall policy that was sent was the stored one, but was taken back since, because it could not be applied; try again")
			return
		}
	}
	setsLimits := change.CPULimit != nil || change.MemoryLimitMB != nil
	unlockLimits, unlockPolicy := func() {}, func() {}
	if setsLimits {
		unlockLimits = s.lockPodLimits(existing.ID)
		defer unlockLimits()
	}
	if body.BashApprovalPolicy != nil {
		unlockPolicy = s.lockPodPolicy(existing.ID)
		defer unlockPolicy()
		// The wait can have been long, and the client may be gone.
		r = r.WithContext(context.WithoutCancel(r.Context()))
	}
	if setsLimits || body.BashApprovalPolicy != nil {
		// The wait can have been long: the user may not own the Pod any more.
		if _, _, ok := s.requirePodAccess(w, r, existing.ID, model.PodRoleOwner); !ok {
			return
		}
		// Other settings can be saved since.
		if existing, err = s.deps.Store.GetPod(r.Context(), existing.ID); err != nil {
			s.writeStoreError(w, notSaved(err))
			return
		}
	}
	policy := existing.BashApprovalPolicy
	setIfGiven(&policy, change.BashApprovalPolicy)

	var before model.Pod // as it was when this was saved
	applies := false     // its firewall policy
	// Any other save leaves the Vault's time alone, which can be longer than the stored one
	// after a "+24h".
	namesAutoLock := existing.Encrypted && s.deps.Vault != nil && (body.Pod.AutoLockSeconds > 0 || change.AutoLockSeconds != nil)
	save := func(ctx context.Context) (updated model.Pod, err error) {
		if namesAutoLock {
			defer s.lockPodAutoLock(existing.ID)()
		}
		// The sandbox can have waited long for the Pod: the user may not own it any more.
		if err := s.stillOwner(ctx, u.ID, existing.ID); err != nil {
			return model.Pod{}, err
		}
		before, updated, err = s.deps.Store.EditPod(ctx, existing.ID, func(cur model.Pod) (model.PodChange, error) {
			if body.namesSealed() && s.isPodLocked(cur) {
				return model.PodChange{}, model.ErrPodLocked
			}
			if change.EgressPolicy != nil {
				firewall = s.firewallWrites.add(cur.ID, cur.EgressPolicy)
			}
			// A resent one that was changed since is the newer request's to apply.
			applies = firewall != nil && (change.EgressPolicy != nil || sameJSON(arrived.EgressPolicy, cur.EgressPolicy))
			return change, nil
		})
		if saved = err == nil; !saved && change.EgressPolicy != nil && firewall != nil {
			s.firewallWrites.failed(existing.ID, firewall)
			firewall = nil
		}
		if saved && namesAutoLock {
			s.deps.Vault.UpdatePodAutoLock(updated.ID, updated.AutoLockSeconds)
		}
		return updated, err
	}
	limitsFailed := false // at the engine, not in the store
	var limitsErr error   // of the engine, for limits that are stored
	next := existing
	setIfGiven(&next.CPULimit, change.CPULimit)
	setIfGiven(&next.MemoryLimitMB, change.MemoryLimitMB)
	newLimits := s.deps.Sandbox != nil && (next.CPULimit != existing.CPULimit || next.MemoryLimitMB != existing.MemoryLimitMB)
	if newLimits {
		// Those of a running Pod must fit into its owner's quota, or nothing is saved.
		store := save
		save = func(ctx context.Context) (model.Pod, error) {
			var notStored error
			pod, err := s.deps.Sandbox.ChangePodLimits(ctx, next, func(ctx context.Context) (pod model.Pod, err error) {
				pod, err = store(ctx)
				notStored = err
				return pod, err
			})
			if err != nil && saved {
				// The stored limits are not those asked for, as something else changed one
				// meanwhile, and the engine did not take them. The rest is still to be applied.
				limitsErr = err
				return pod, nil // as stored
			}
			limitsFailed = err != nil && notStored == nil
			return pod, err
		}
	}
	var updated model.Pod
	if body.BashApprovalPolicy != nil {
		updated, err = s.changePodPolicyLocked(r.Context(), existing.ID, policy, save)
	} else {
		updated, err = save(r.Context())
	}
	unlockPolicy()
	unlockLimits()
	if err != nil && !saved {
		err = notSaved(err)
	}
	var lost *accessLostError
	if errors.As(err, &lost) {
		writeError(w, lost.status, lost.text)
		return
	}
	if limitsFailed || errors.Is(err, model.ErrUserQuotaExceeded) || errors.Is(err, model.ErrLimitsNotApplied) {
		s.writeLimitsError(w, r, u.ID, existing, "", err)
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	updated.Locked = s.isPodLocked(updated)
	s.decoratePod(&updated)
	s.applyPodSandboxImageChange(r.Context(), before, updated)
	if updated.SpeechEnabled != before.SpeechEnabled {
		pod := updated // which is completed for the answer below
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s.syncPodSpeech(ctx, pod, "")
		}()
	}
	if updated.Locked && s.deps.Vault != nil {
		s.deps.Vault.FinishDue(updated.ID) // its time may have run out just now
	}
	if s.deps.Matrix != nil && updated.DisplayName != before.DisplayName {
		s.deps.Matrix.Kick()
	}
	if s.deps.Sandbox != nil {
		if !newLimits {
			if aerr := s.deps.Sandbox.ApplyPodLimits(r.Context(), updated); aerr != nil {
				log.Printf("ratchet [WARN] pod %s: apply its CPU and memory limits: %v", updated.Slug, aerr)
			}
		}
		if !updated.Locked && applies {
			_, ferr := s.applyFirewallWrite(r.Context(), updated, firewall)
			if limitsErr != nil {
				s.writeStoredLimitsError(w, r, u.ID, updated, limitsErr, ferr)
				return
			}
			if ferr != nil {
				s.publishSavedPod(r.Context(), updated)
				failure := "failed to apply pod firewall"
				if change.EgressPolicy = nil; change != (model.PodChange{}) {
					failure = "the other settings were saved, but the firewall policy was not applied"
				}
				if s.stillOwnerOrAnswer(w, r, u.ID, updated.ID) {
					writeError(w, firewallErrorStatus(ferr), fmt.Sprintf("%s: %v", failure, ferr))
				}
				return
			}
		}
	}
	if limitsErr != nil {
		s.writeStoredLimitsError(w, r, u.ID, updated, limitsErr, nil)
		return
	}
	vm, answered := s.podVMStatusSoon(r.Context(), updated)
	if s.deps.Hub != nil && answered {
		s.deps.Hub.Publish(model.SSEEvent{
			Type:    "pod_vm_status",
			PodID:   updated.ID,
			Payload: vm,
		})
	}
	updated.QuotaCPUCap, updated.QuotaMemoryCapMB = vm.QuotaCPUCap, vm.QuotaMemoryCapMB
	s.publishPod(r.Context(), updated)
	writeJSON(w, http.StatusOK, updated)
}

// writeLimitsError answers a change of a Pod's limits that failed at the engine or the quota.
// before is what the answer says first; the log has only err.
func (s *Server) writeLimitsError(w http.ResponseWriter, r *http.Request, userID string, pod model.Pod, before string, err error) {
	if errors.Is(err, model.ErrUserQuotaExceeded) {
		writeError(w, http.StatusTooManyRequests, before+model.QuotaErrorText(err, userID))
		return
	}
	if errors.Is(err, model.ErrLimitsNotApplied) { // the store is fine
		if s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{Level: "warn", Source: "sandbox", PodID: pod.ID, PodSlug: pod.Slug,
				Message: "New limits of a Pod were not applied", Details: err.Error()})
		} else {
			log.Printf("ratchet [WARN] sandbox: pod %s: %v", pod.Slug, err)
		}
		writeError(w, http.StatusInternalServerError, err.Error()) // which says that they were not saved
		return
	}
	s.writeOperationFailure(w, r, before, "sandbox", err)
}

// publishSavedPod is publishPod for a save of which a part was not applied.
func (s *Server) publishSavedPod(ctx context.Context, pod model.Pod) {
	if s.deps.Hub != nil {
		actor.SetQuotaCaps(ctx, s.deps.Sandbox, &pod)
		s.publishPod(ctx, pod)
	}
}

// stillOwnerOrAnswer is stillOwner before an answer with the engine's words: it can have
// taken long, and they are for the Pod's owner only. Another is answered here.
func (s *Server) stillOwnerOrAnswer(w http.ResponseWriter, r *http.Request, userID, podID string) bool {
	err := s.stillOwner(context.WithoutCancel(r.Context()), userID, podID)
	var lost *accessLostError
	switch {
	case err == nil:
		return true
	case errors.As(err, &lost):
		writeError(w, lost.status, lost.text)
	default:
		s.writeStoreError(w, err)
	}
	return false
}

// writeStoredLimitsError is writeLimitsError for limits that are stored. firewallErr is the
// error of the firewall policy of the same request, if that was not applied either.
// The other windows are shown what is stored.
func (s *Server) writeStoredLimitsError(w http.ResponseWriter, r *http.Request, userID string, pod model.Pod, err, firewallErr error) {
	s.publishSavedPod(r.Context(), pod)
	if !s.stillOwnerOrAnswer(w, r, userID, pod.ID) {
		return
	}
	before := "everything was saved, but the limits were not applied: "
	if firewallErr != nil {
		before = ""
		err = fmt.Errorf("all but the firewall policy was saved, but the limits were not applied: %w; the firewall policy was not applied either: %v", err, firewallErr)
	}
	s.writeLimitsError(w, r, userID, pod, before, err)
}

func (s *Server) handleDeletePod(w http.ResponseWriter, r *http.Request) {
	podID := r.PathValue("podID")
	pod, err := s.deps.Store.GetPod(r.Context(), podID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted {
		if s.verifyEncryptedPodStepUp(w, r, pod, "Hardware security key re-authentication (or offline recovery key) is required to delete an encrypted Pod.") {
			return
		}
	}
	if err := s.deletePodAndResources(r.Context(), pod, nil); err != nil {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// verifyEncryptedPodStepUp performs the destructive-action step-up for an
// encrypted Pod: a fresh WebAuthn PRF hardware-key touch or the Offline
// Recovery Key, proven against the Pod's wrapped DEK. It writes the response
// itself and returns done=true when the caller must stop (a forbidden or
// failed proof, or a PIN-migration handoff), and done=false when the caller
// may proceed with the destructive action.
func (s *Server) verifyEncryptedPodStepUp(w http.ResponseWriter, r *http.Request, pod model.Pod, missingMethodMsg string) (done bool) {
	var req model.DeletePodRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if strings.TrimSpace(req.Method) == "" {
		writeError(w, http.StatusForbidden, missingMethodMsg)
		return true
	}
	user := s.deps.UserFromContext(r.Context())
	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, pod.CreatedBy, req.Method, req.ChallengeID, req.MigrationID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return true
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, model.DeletePodResponse{PINMigration: pinMig})
		return true
	}
	defer vault.ZeroBytes(vaultPriv)

	dek, err := vault.UnsealPodDEKWithPrivateKey(vaultPriv, pod.ID, pod.EncryptedDEK)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Security key could not verify encrypted Pod ownership: "+err.Error())
		return true
	}
	vault.ZeroBytes(dek)
	return false
}

// podWorkspaceResetter is the slice of SandboxManager the workspace reset
// endpoint needs. *sandbox.SandboxManager implements it; s.deps.Sandbox is
// type-asserted to it (same pattern as volumeUsageSandbox).
type podWorkspaceResetter interface {
	RecreatePodWorkspace(ctx context.Context, pod model.Pod) error
}

// podHistoryResetter is the slice of the store the workspace reset endpoint
// uses to wipe a Pod's chat/history rows in one transaction.
// *store.SQLiteStore implements it.
type podHistoryResetter interface {
	ResetPodHistory(ctx context.Context, podID string) error
}

// podTasksLister is the optional store seam for listing a Pod's child tasks
// (kind == "task") so the reset stops and wipes them too.
type podTasksLister interface {
	ListTasksByPod(ctx context.Context, podID string) ([]model.Bot, error)
}

// actorHistoryResetter is the optional actor seam that stops bots and clears
// their in-memory live stream and prompt-usage state in one call.
type actorHistoryResetter interface {
	ResetBotHistoryState(botIDs []string)
}

// handleResetPodWorkspace deletes a Pod's /workspace volume and recreates it
// fresh and empty, and wipes the Pod's chat transcripts, child tasks,
// checkpoints, mailbox/speech events, spilled blobs, and uploaded chat media —
// while keeping the Pod, its config, access members, webhooks, bookmarks,
// encryption key, and surviving parent bots (with their settings) intact.
func (s *Server) handleResetPodWorkspace(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted {
		if s.verifyEncryptedPodStepUp(w, r, pod, "Hardware security key re-authentication (or offline recovery key) is required to reset an encrypted Pod's workspace.") {
			return
		}
	}
	resetter, ok := s.deps.Sandbox.(podWorkspaceResetter)
	if s.deps.Sandbox == nil || !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox workspace reset unavailable")
		return
	}

	// Collect parent bots and (when the store supports it) child tasks so both
	// are stopped and cleared before the workspace and DB are wiped.
	var parents []model.Bot
	if bots, err := s.deps.Store.ListBotsByPod(r.Context(), pod.ID); err == nil {
		parents = bots
	}
	var tasks []model.Bot
	if lister, ok := s.deps.Store.(podTasksLister); ok {
		if ts, err := lister.ListTasksByPod(r.Context(), pod.ID); err == nil {
			tasks = ts
		}
	}
	allBotIDs := make([]string, 0, len(parents)+len(tasks))
	for _, b := range parents {
		allBotIDs = append(allBotIDs, b.ID)
	}
	for _, t := range tasks {
		allBotIDs = append(allBotIDs, t.ID)
	}

	stopAllBots := func() {
		if ar, ok := s.deps.Actor.(actorHistoryResetter); ok {
			ar.ResetBotHistoryState(allBotIDs)
			return
		}
		if s.deps.Actor != nil {
			for _, id := range allBotIDs {
				s.deps.Actor.StopBot(id)
			}
		}
	}
	// Held until the reset is over: an event queued meanwhile wakes no bot into
	// a transcript and a workspace that are about to be wiped.
	held := map[string]func(){}
	defer releaseBots(held)
	s.endPodBots(r.Context(), pod.ID, held)
	stopAllBots()

	// Best-effort: read surviving parent bots' custom avatar texture files
	// (referenced from AvatarConfig) before the volume is recreated. Only done
	// while the Pod is unlocked (a locked encrypted Pod cannot read the volume).
	var savedAvatarFiles map[string][]byte
	if !s.isPodLocked(pod) && s.deps.Sandbox != nil {
		savedAvatarFiles = s.saveBotAvatarTextureFiles(r.Context(), pod, parents)
	}

	if s.podSSH != nil {
		s.podSSH.ClosePod(pod.ID)
	}
	s.ClosePodPreviewTunnels(pod.ID)
	s.ClosePodCDPSessions(pod.ID)
	s.closePodSpeech(pod.ID)

	// Recreate the volume FIRST: if it fails (e.g. 409 ErrForeignInstance) the
	// chat history and child tasks are left untouched.
	if err := resetter.RecreatePodWorkspace(r.Context(), pod); err != nil {
		writeError(w, conflictStatus(err, http.StatusInternalServerError), err.Error())
		return
	}

	if hreset, ok := s.deps.Store.(podHistoryResetter); ok {
		if err := hreset.ResetPodHistory(r.Context(), pod.ID); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}

	s.purgePodTTSSummaries(r.Context(), pod.ID)
	s.ttsSummaryMu.Lock()
	for _, id := range allBotIDs {
		delete(s.ttsSummaries, id)
	}
	s.ttsSummaryMu.Unlock()
	s.podPronMu.Lock()
	delete(s.podPronSynced, pod.ID)
	s.podPronMu.Unlock()
	s.removePodDiskDirs(pod.ID)
	s.closePodSpeech(pod.ID)

	// Re-run the in-memory reset now that the DB rows are gone so any turn
	// goroutine that exited during RecreatePodWorkspace cannot leave a stale
	// live/usage entry behind.
	stopAllBots()

	if len(savedAvatarFiles) > 0 && !s.isPodLocked(pod) {
		for path, data := range savedAvatarFiles {
			_, _ = s.deps.Sandbox.WriteWorkspaceFile(r.Context(), pod, path, bytes.NewReader(data))
		}
	}
	if pod.Encrypted && !s.isPodLocked(pod) && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}

	s.publishPodVMStatus(r.Context(), pod)
	s.publishWorkspaceChanged(pod, []string{"/workspace"}, "reset")
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_history_reset", PodID: pod.ID, Payload: map[string]any{"pod_id": pod.ID}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"pod_id": pod.ID, "vm_status": s.podVMStatus(r.Context(), pod)})
}

// avatarTextureWorkspacePath resolves an avatar_config texture field to a clean
// /workspace/bots/... path. It returns "" when the field is not a files URL
// (whose `path` query parameter names a /workspace/bots/ file) or a bare
// /workspace/bots/ path.
func avatarTextureWorkspacePath(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if i := strings.Index(v, "?"); i >= 0 {
		if q, err := url.ParseQuery(v[i+1:]); err == nil {
			if p := q.Get("path"); p != "" {
				v = p
			}
		}
	}
	if !strings.HasPrefix(v, "/workspace/bots/") {
		return ""
	}
	clean := filepath.Clean(v)
	if !strings.HasPrefix(clean, "/workspace/bots/") {
		return ""
	}
	return clean
}

// saveBotAvatarTextureFiles reads (best-effort, capped at 8 MiB) the avatar
// texture files referenced by surviving bots' AvatarConfig so they can be
// restored after RecreatePodWorkspace deletes the volume.
func (s *Server) saveBotAvatarTextureFiles(ctx context.Context, pod model.Pod, bots []model.Bot) map[string][]byte {
	saved := map[string][]byte{}
	for _, b := range bots {
		if strings.TrimSpace(b.AvatarConfig) == "" {
			continue
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(b.AvatarConfig), &cfg); err != nil {
			continue
		}
		for _, key := range []string{"texture", "torsoTexture"} {
			raw, _ := cfg[key].(string)
			clean := avatarTextureWorkspacePath(raw)
			if clean == "" {
				continue
			}
			if _, ok := saved[clean]; ok {
				continue
			}
			preview, err := s.deps.Sandbox.ReadWorkspaceFile(ctx, pod, clean, 8<<20)
			if err != nil {
				continue
			}
			saved[clean] = preview.Data
		}
	}
	return saved
}

// endPodBots ends the work of every bot of a Pod, and of its tasks (see
// Engine.EndBot), and records in held the function that releases each. Bots
// already in held are left alone.
func (s *Server) endPodBots(ctx context.Context, podID string, held map[string]func()) {
	if s.deps.Actor == nil {
		return
	}
	bots, err := s.deps.Store.ListBotsByPod(ctx, podID)
	if err != nil {
		return
	}
	for _, b := range bots {
		if held[b.ID] == nil {
			held[b.ID] = s.deps.Actor.EndBot(b.ID)
		}
	}
}

func releaseBots(held map[string]func()) {
	for _, release := range held {
		release()
	}
}

// podRemovalUndoer is the slice of SandboxManager that lets a Pod run again
// whose resources were removed but whose row could not be deleted.
type podRemovalUndoer interface {
	UndoPodRemoval(pod model.Pod)
}

// podDeleter is the slice of SandboxManager that asks, once nobody uses the Pod any more,
// whether its resources may still be removed.
type podDeleter interface {
	DeletePodResources(ctx context.Context, pod model.Pod, may func(context.Context) error) error
}

var _ podDeleter = (*sandbox.SandboxManager)(nil)

// deletePodAndResources ends a Pod's bots, locks its Vault slot, closes active
// tunnels and speech relays, removes sandbox resources, deletes the Pod row,
// and clears cached per-Pod state and disk directories. If may is not nil, it is asked
// after the waits, before anything is removed; its error keeps the Pod.
func (s *Server) deletePodAndResources(ctx context.Context, pod model.Pod, may func(context.Context) error) error {
	// The bots and their tasks are held until the Pod is gone, so none works on
	// in a Pod without resources; if the delete fails, their queue wakes them.
	held := map[string]func(){}
	defer releaseBots(held)
	s.endPodBots(ctx, pod.ID, held)
	if s.deps.Vault != nil {
		s.deps.Vault.LockPod(pod.ID)
	}
	if s.podSSH != nil {
		s.podSSH.ClosePod(pod.ID)
	}
	s.ClosePodPreviewTunnels(pod.ID)
	s.ClosePodCDPSessions(pod.ID)
	s.closePodSpeech(pod.ID)
	gone := false
	if s.deps.Sandbox != nil {
		// This makes the sandbox refuse the Pod. Unless the Pod is known to be
		// gone in the end (also after a panic), that is undone: one still there
		// would be refused until the next restart.
		defer func() {
			if undoer, ok := s.deps.Sandbox.(podRemovalUndoer); ok && !gone {
				undoer.UndoPodRemoval(pod)
			}
		}()
		remove := func() error { return s.deps.Sandbox.RemovePodResources(ctx, pod, true) }
		if d, ok := s.deps.Sandbox.(podDeleter); ok && may != nil {
			remove = func() error { return d.DeletePodResources(ctx, pod, may) }
		} else if may != nil {
			if err := may(ctx); err != nil {
				return err
			}
		}
		if err := remove(); err != nil {
			return err // without the Pod, nothing would remove them
		}
	}
	s.purgePodTTSSummaries(ctx, pod.ID)
	s.endPodBots(ctx, pod.ID, held) // one created meanwhile
	err := s.deps.Store.DeletePod(ctx, pod.ID)
	gone = err == nil || s.podGone(pod.ID)
	if gone && s.deps.Vault != nil {
		s.deps.Vault.ForgetPod(pod.ID) // if it is not gone, the auto-locker finishes the lock
	}
	if s.deps.Sandbox != nil {
		actor.ForgetPodTop(s.deps.Sandbox, pod.ID)
	}
	s.topFailures.forget(pod.ID)
	s.podPronMu.Lock()
	delete(s.podPronSynced, pod.ID)
	s.podPronMu.Unlock()
	s.closePodSpeech(pod.ID)
	if err != nil {
		return err
	}
	s.firewallWrites.forget(pod.ID)
	if s.deps.Matrix != nil {
		s.deps.Matrix.OnPodDeleted(pod.ID)
	}
	s.removePodDiskDirs(pod.ID)
	return nil
}

func (s *Server) handleGetPodVM(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.podVMStatus(r.Context(), pod))
}

// handleGetBuiltinSystemPrompt returns the read-only built-in system prompt
// (without the bot's editable SystemPrompt) for display in Bot Settings. It is
// intentionally read-only: locked Pods are NOT rejected and the Vault is NOT
// touched (BuiltinSystemPrompt redacts MEMORY.md while locked).
func (s *Server) handleGetBuiltinSystemPrompt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var bot model.Bot
	if botID := strings.TrimSpace(r.URL.Query().Get("bot_id")); botID != "" {
		if s.isPodLocked(pod) {
			// Never reveal whether a specific bot_id exists inside a locked Pod.
			bot = model.Bot{PodID: pod.ID}
		} else {
			b, gerr := s.deps.Store.GetBot(r.Context(), botID)
			if gerr != nil || b.PodID != pod.ID {
				s.writeStoreError(w, fmt.Errorf("bot %q %w", botID, model.ErrNotFound))
				return
			}
			bot = b
		}
	} else {
		disableAuto := r.URL.Query().Get("disable_auto_tasks")
		bot = model.Bot{
			PodID:            pod.ID,
			DisableAutoTasks: disableAuto == "1" || strings.EqualFold(disableAuto, "true"),
		}
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	prompt, err := s.deps.Actor.BuiltinSystemPrompt(r.Context(), pod, bot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"builtin_prompt": prompt})
}

// tryResetPodVM is ResetPodVM for a request that goes on without it: the container goes, or
// is replaced, at its next use or when it is idle. An error is only logged. when says after what.
func (s *Server) tryResetPodVM(ctx context.Context, pod model.Pod, when string) {
	if err := s.deps.Sandbox.ResetPodVM(ctx, pod); err != nil {
		log.Printf("ratchet [WARN] Pod %q: its container could not be stopped %s: %s", pod.Slug, when, strings.ReplaceAll(err.Error(), "\n", "; "))
	}
}

func (s *Server) handleResetPodVM(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.podSSH.ClosePod(pod.ID)
	s.ClosePodPreviewTunnels(pod.ID)
	s.ClosePodCDPSessions(pod.ID)
	if s.deps.Sandbox != nil {
		if err := s.deps.Sandbox.ResetPodVM(r.Context(), pod); err != nil {
			writeError(w, conflictStatus(err, http.StatusInternalServerError), err.Error())
			return
		}
	}
	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{
			Type:    "pod_vm_status",
			PodID:   pod.ID,
			Payload: st,
		})
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleGetPodTop(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	st, err := s.podTopSoon(r.Context(), pod, false)
	if err != nil {
		s.writeFailure(w, err, "", "sandbox", "Operation failed", true) // podTopSoon logged it
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// volumeUsageSandbox is the slice of SandboxManager the volume usage endpoint
// needs. *sandbox.SandboxManager implements it; s.deps.Sandbox is
// type-asserted to it (same pattern as previewSandbox).
type volumeUsageSandbox interface {
	PodVolumeUsage(ctx context.Context, pod model.Pod, user string, refresh bool) (model.PodVolumeUsage, error)
}

// handleGetPodVolumeUsage reports the disk used by the Pod's persistent
// /workspace volume. It never boots, touches or unlocks the Pod: a locked
// encrypted Pod is measured on its ciphertext. ?refresh=1 asks for a new
// measurement instead of the short server-side cache.
func (s *Server) handleGetPodVolumeUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	sb, ok := s.deps.Sandbox.(volumeUsageSandbox)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "volume usage unavailable")
		return
	}
	q := r.URL.Query().Get("refresh")
	refresh := q == "1" || strings.EqualFold(q, "true")
	usage, err := sb.PodVolumeUsage(r.Context(), pod, s.deps.UserFromContext(r.Context()), refresh)
	if err != nil {
		if errors.Is(err, sandbox.ErrVolumeUsageBusy) {
			w.Header().Set("Retry-After", "10")
			writeError(w, http.StatusServiceUnavailable, "volume usage busy")
			return
		}
		if r.Context().Err() == nil {
			log.Printf("ratchet [WARN] pod %s volume usage: %v", pod.ID, err)
		}
		writeError(w, http.StatusServiceUnavailable, "volume usage unavailable")
		return
	}
	usage.PodID = pod.ID
	writeJSON(w, http.StatusOK, usage)
}

func (s *Server) handleListPodBinaries(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	wake := r.URL.Query().Get("wake") == "1" || strings.EqualFold(r.URL.Query().Get("wake"), "true")
	if wake && isNavigation(r) {
		writeError(w, http.StatusForbidden, "a link cannot start a Pod")
		return
	}
	if s.isPodLocked(pod) {
		if wake {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		writeJSON(w, http.StatusOK, model.PodBinariesResponse{
			PodID:     pod.ID,
			Active:    false,
			State:     "locked",
			Encrypted: pod.Encrypted,
			Locked:    true,
			PathDirs:  []model.PodPathDir{},
			MiseTools: []model.PodMiseTool{},
			Binaries:  []model.PodBinary{},
		})
		return
	}
	res, err := s.deps.Sandbox.ListPodBinaries(r.Context(), pod, wake)
	if err != nil {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	res.PodID = pod.ID
	res.Encrypted = pod.Encrypted
	res.Locked = s.isPodLocked(pod)
	if res.PathDirs == nil {
		res.PathDirs = []model.PodPathDir{}
	}
	if res.MiseTools == nil {
		res.MiseTools = []model.PodMiseTool{}
	}
	if res.Binaries == nil {
		res.Binaries = []model.PodBinary{}
	}
	if wake && res.Active {
		s.publishPodVMStatus(r.Context(), pod)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleKillPodPID(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	var req model.KillProcessRequest
	if derr := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); derr != nil && derr != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	if err := s.deps.Sandbox.KillPodPID(r.Context(), pod, pid, req.Signal); err != nil {
		writeError(w, conflictStatus(err, http.StatusBadRequest), err.Error())
		return
	}
	st, _ := s.podTopSoon(r.Context(), pod, true)
	if s.deps.Hub != nil && st.State != model.PodStateUnknown {
		told := st
		if st.ProcessesPending { // what is only of this answer, and a list from before the kill
			told.Processes, told.ProcessesPending, told.ProcessesAgeSec = nil, false, 0
			told.ProcessesBeforeKill, told.ProcessesFromEngine = false, false
		}
		told.ProcessesError, told.ProcessesErrorAgeSec = "", 0
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: told})
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleListPodBots(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		writeJSON(w, http.StatusOK, []model.Bot{})
		return
	}
	bots, err := s.deps.Store.ListBotsByPod(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if bots == nil {
		bots = []model.Bot{}
	}
	for i := range bots {
		s.applyBotLiveState(&bots[i])
	}
	if err := s.attachNestedTasks(r.Context(), pod, bots); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, bots)
}

// normalizeBotAvatarHead validates and canonicalizes an avatar_head value. The
// empty string means "default" (rendered as ratchet by the UI).
func normalizeBotAvatarHead(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", "default":
		return "", nil
	case model.AvatarHeadRatchet:
		return model.AvatarHeadRatchet, nil
	case model.AvatarHeadCyber, "wirehead-facet", "wirehead-smooth":
		return model.AvatarHeadCyber, nil
	case model.AvatarHeadGoldeneye:
		return model.AvatarHeadGoldeneye, nil
	case model.AvatarHeadPaddle:
		return model.AvatarHeadPaddle, nil
	case model.AvatarHeadOscilloscope:
		return model.AvatarHeadOscilloscope, nil
	case model.AvatarHeadCRT, "crt-head":
		return model.AvatarHeadCRT, nil
	case model.AvatarHeadEcho:
		return model.AvatarHeadEcho, nil
	case model.AvatarHeadNixie:
		return model.AvatarHeadNixie, nil
	case model.AvatarHeadTrace:
		return model.AvatarHeadTrace, nil
	case model.AvatarHeadAxiom:
		return model.AvatarHeadAxiom, nil
	case model.AvatarHeadCrease:
		return model.AvatarHeadCrease, nil
	case model.AvatarHeadShader:
		return model.AvatarHeadShader, nil
	default:
		return "", fmt.Errorf("invalid avatar_head %q (must be %q, %q, %q, %q, %q, %q, %q, %q, %q, %q, %q, or %q)", raw, model.AvatarHeadRatchet, model.AvatarHeadCyber, model.AvatarHeadGoldeneye, model.AvatarHeadPaddle, model.AvatarHeadOscilloscope, model.AvatarHeadCRT, model.AvatarHeadEcho, model.AvatarHeadNixie, model.AvatarHeadTrace, model.AvatarHeadAxiom, model.AvatarHeadCrease, model.AvatarHeadShader)
	}
}

// checkTemperature allows what the OpenAI API does, which the servers of models follow. 0 is
// not sent to them: the model's default counts.
func checkTemperature(t float64) error {
	if t < 0 || t > 2 {
		return errors.New("temperature must be from 0 to 2, and 0 means the model's default")
	}
	return nil
}

func (s *Server) handleCreateBot(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	var body struct {
		model.Bot
		ConfirmCrossEndpoint bool `json:"confirm_cross_endpoint"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req := body.Bot
	req.ID = ""
	req.PodID = pod.ID
	if strings.TrimSpace(req.DisplayName) == "" {
		req.DisplayName = req.Name
	}
	req.LLMModelID = strings.TrimSpace(req.LLMModelID)
	req.VisionLLMModelID = strings.TrimSpace(req.VisionLLMModelID)
	req.TaskLLMModelID = strings.TrimSpace(req.TaskLLMModelID)
	botOwnerID := s.botOwnerUserIDForLLM(r.Context(), pod)
	actorUserID := s.actingUserID(r.Context())
	if req.LLMModelID != "" && s.deps.Store != nil {
		if _, merr := s.deps.Store.GetAccessibleLLMModel(r.Context(), botOwnerID, req.LLMModelID); merr != nil {
			writeError(w, http.StatusBadRequest, "selected llm_model_id is not accessible to this account")
			return
		}
	}
	if req.VisionLLMModelID != "" && s.deps.Store != nil {
		if _, merr := s.deps.Store.GetAccessibleLLMModel(r.Context(), botOwnerID, req.VisionLLMModelID); merr != nil {
			writeError(w, http.StatusBadRequest, "selected vision_llm_model_id is not accessible to this account")
			return
		}
	}
	if req.TaskLLMModelID != "" {
		if _, msg := s.validateSelectableTaskModel(r.Context(), botOwnerID, actorUserID, req.TaskLLMModelID, "task_llm_model_id"); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	if dec := evaluateCrossEndpointPolicy(r.Context(), s.deps.Store, crossEndpointPolicyInput{
		OwnerUserID:          botOwnerID,
		PodEncrypted:         pod.Encrypted,
		ActorIsOwner:         s.isStrictPodOwner(r.Context(), pod, actorUserID),
		ConfirmCrossEndpoint: body.ConfirmCrossEndpoint,
		After: crossEndpointState{
			ParentChatModelID: req.LLMModelID,
			BotTaskModelID:    req.TaskLLMModelID,
			Share:             req.TaskShareParentContext,
		},
	}); !dec.Allowed {
		writeCrossEndpointPolicyError(w, dec)
		return
	}
	if req.ContextWindow < 0 {
		writeError(w, http.StatusBadRequest, "context_window must be >= 0")
		return
	}
	if err := checkTemperature(req.Temperature); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.DefaultCwd) == "" {
		req.DefaultCwd = "/workspace"
	}
	req.State = model.BotStateSleeping
	if err := applyBotVoiceStyle(&req, &req.TTSStyle, &req.TTSStylePrompt); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	normalizedAvatarHead, err := normalizeBotAvatarHead(req.AvatarHead)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.AvatarHead = normalizedAvatarHead
	if err := validateAvatarConfig(req.AvatarConfig); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.AvatarConfig = ensureDefaultRatchetThemeConfig(req.AvatarHead, req.AvatarConfig)

	created, err := s.deps.Store.CreateBot(r.Context(), req)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishBot(r.Context(), "bot_created", created)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleGetBot(w http.ResponseWriter, r *http.Request) {
	bot, err := s.deps.Store.GetBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod, perr := s.deps.Store.GetPod(r.Context(), bot.PodID); perr == nil && s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	s.applyBotLiveState(&bot)
	writeJSON(w, http.StatusOK, bot)
}

// botMutationRequest decodes a partial PUT /api/bots/{botID} body. The pointer
// fields shadow the embedded model.Bot fields of the same JSON key so a missing
// field can be distinguished from an explicit zero value.
type botMutationRequest struct {
	model.Bot
	EnvPtr                    *map[string]string `json:"env"`
	LLMModelIDPtr             *string            `json:"llm_model_id"`
	VisionLLMModelIDPtr       *string            `json:"vision_llm_model_id"`
	TaskLLMModelIDPtr         *string            `json:"task_llm_model_id"`
	TaskShareParentContextPtr *bool              `json:"task_share_parent_context"`
	ConfirmCrossEndpoint      bool               `json:"confirm_cross_endpoint"`
	ContextWindowPtr          *int               `json:"context_window"`
	TTSEnabledPtr             *bool              `json:"tts_enabled"`
	TTSVoicePtr               *string            `json:"tts_voice"`
	TTSStylePtr               *string            `json:"tts_style"`
	TTSStylePromptPtr         *string            `json:"tts_style_prompt"`
	AvatarHeadPtr             *string            `json:"avatar_head"`
	AvatarConfigPtr           *string            `json:"avatar_config"`
	TemperaturePtr            *float64           `json:"temperature"`
	DefaultCwdPtr             *string            `json:"default_cwd"`
	ArchivedPtr               *bool              `json:"archived"`
	DisableAutoTasksPtr       *bool              `json:"disable_auto_tasks"`
}

func (s *Server) handleUpdateBot(w http.ResponseWriter, r *http.Request) {
	existing, err := s.deps.Store.GetBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if existing.IsTask() {
		s.handleUpdateTask(w, r, existing)
		return
	}
	var botOwnerID string
	var pod model.Pod
	var hasPod bool
	if p, perr := s.deps.Store.GetPod(r.Context(), existing.PodID); perr == nil {
		pod = p
		hasPod = true
		if s.isPodLocked(pod) {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		botOwnerID = s.botOwnerUserIDForLLM(r.Context(), pod)
	}
	// What the request leaves out stays as it is: it is decoded over the bot as found.
	body := botMutationRequest{Bot: existing}
	body.DisabledSkills = slices.Clone(existing.DisabledSkills)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req := body.Bot
	req.ID = existing.ID
	req.PodID = existing.PodID
	if strings.TrimSpace(req.Name) == "" {
		req.Name = existing.Name
	}
	if strings.TrimSpace(req.DisplayName) == "" {
		req.DisplayName = req.Name
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = existing.Model
	}
	req.VisionModel = strings.TrimSpace(req.VisionModel)
	req.LLMModelID = existing.LLMModelID
	req.VisionLLMModelID = existing.VisionLLMModelID
	req.TaskLLMModelID = existing.TaskLLMModelID
	req.TaskShareParentContext = existing.TaskShareParentContext
	actorUserID := s.actingUserID(r.Context())
	if body.LLMModelIDPtr != nil {
		nextID := strings.TrimSpace(*body.LLMModelIDPtr)
		if nextID != "" && nextID != existing.LLMModelID {
			if _, merr := s.deps.Store.GetAccessibleLLMModel(r.Context(), botOwnerID, nextID); merr != nil {
				writeError(w, http.StatusBadRequest, "selected llm_model_id is not accessible to this account")
				return
			}
		}
		req.LLMModelID = nextID
	}
	if body.VisionLLMModelIDPtr != nil {
		nextID := strings.TrimSpace(*body.VisionLLMModelIDPtr)
		if nextID != "" && nextID != existing.VisionLLMModelID {
			if _, merr := s.deps.Store.GetAccessibleLLMModel(r.Context(), botOwnerID, nextID); merr != nil {
				writeError(w, http.StatusBadRequest, "selected vision_llm_model_id is not accessible to this account")
				return
			}
		}
		req.VisionLLMModelID = nextID
	}
	if body.TaskLLMModelIDPtr != nil {
		nextID := strings.TrimSpace(*body.TaskLLMModelIDPtr)
		if nextID != "" && nextID != existing.TaskLLMModelID {
			if _, msg := s.validateSelectableTaskModel(r.Context(), botOwnerID, actorUserID, nextID, "task_llm_model_id"); msg != "" {
				writeError(w, http.StatusBadRequest, msg)
				return
			}
		}
		req.TaskLLMModelID = nextID
	}
	if body.TaskShareParentContextPtr != nil {
		req.TaskShareParentContext = *body.TaskShareParentContextPtr
	}
	modelsAllowed := func(before, after botModels) bool {
		openPinned := s.openPinnedTasksForBot(r.Context(), existing.ID)
		state := func(m botModels) crossEndpointState {
			return crossEndpointState{ParentChatModelID: m.llm, BotTaskModelID: m.task, Share: m.share, OpenPinnedTasks: openPinned}
		}
		dec := evaluateCrossEndpointPolicy(r.Context(), s.deps.Store, crossEndpointPolicyInput{
			OwnerUserID:          botOwnerID,
			PodEncrypted:         hasPod && pod.Encrypted,
			ActorIsOwner:         hasPod && s.isStrictPodOwner(r.Context(), pod, actorUserID),
			ConfirmCrossEndpoint: body.ConfirmCrossEndpoint,
			Before:               state(before),
			After:                state(after),
		})
		if !dec.Allowed {
			writeCrossEndpointPolicyError(w, dec)
		}
		return dec.Allowed
	}
	judged := modelsOf(existing)
	if !modelsAllowed(judged, modelsOf(req)) {
		return
	}
	if body.ContextWindowPtr != nil {
		if *body.ContextWindowPtr < 0 {
			writeError(w, http.StatusBadRequest, "context_window must be >= 0")
			return
		}
		req.ContextWindow = *body.ContextWindowPtr
	} else if req.ContextWindow <= 0 {
		req.ContextWindow = existing.ContextWindow
	}
	if body.DefaultCwdPtr != nil {
		if req.DefaultCwd = *body.DefaultCwdPtr; strings.TrimSpace(req.DefaultCwd) == "" {
			req.DefaultCwd = "/workspace" // cleared: as for a new bot
		}
	}
	req.ActiveCheckpointID = existing.ActiveCheckpointID
	req.State = existing.State
	req.CreatedAt = existing.CreatedAt

	// Preserve TTS, avatar head/config, and temperature whenever the request omitted the pointer.
	req.TTSEnabled = existing.TTSEnabled
	req.TTSVoice = existing.TTSVoice
	req.TTSStyle = existing.TTSStyle
	req.TTSStylePrompt = existing.TTSStylePrompt
	req.AvatarHead = existing.AvatarHead
	req.AvatarConfig = existing.AvatarConfig
	req.Temperature = existing.Temperature
	if body.TTSEnabledPtr != nil {
		req.TTSEnabled = *body.TTSEnabledPtr
	}
	if body.TTSVoicePtr != nil {
		req.TTSVoice = strings.TrimSpace(*body.TTSVoicePtr)
		if strings.EqualFold(req.TTSVoice, "default") {
			req.TTSVoice = ""
		}
	}
	if err := applyBotVoiceStyle(&req, body.TTSStylePtr, body.TTSStylePromptPtr); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.TTSStyle != existing.TTSStyle || req.TTSStylePrompt != existing.TTSStylePrompt {
		s.purgeBotTTSSummaries(existing.ID)
	}
	if body.AvatarHeadPtr != nil {
		normalizedAvatarHead, err := normalizeBotAvatarHead(*body.AvatarHeadPtr)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.AvatarHead = normalizedAvatarHead
	}
	if body.AvatarConfigPtr != nil {
		req.AvatarConfig = strings.TrimSpace(*body.AvatarConfigPtr)
	}
	if err := validateAvatarConfig(req.AvatarConfig); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if t := body.TemperaturePtr; t != nil {
		if err := checkTemperature(*t); err != nil && *t != existing.Temperature { // an older version stored any
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Temperature = *t
	}

	// Preserve archived and disable_auto_tasks unless the request explicitly
	// sets them, so partial Bot Settings saves never clobber either flag.
	req.Archived = existing.Archived
	if body.ArchivedPtr != nil {
		req.Archived = *body.ArchivedPtr
	}
	req.DisableAutoTasks = existing.DisableAutoTasks
	if body.DisableAutoTasksPtr != nil {
		req.DisableAutoTasks = *body.DisableAutoTasksPtr
	}

	if body.EnvPtr != nil {
		req.Env = *body.EnvPtr
	} else {
		req.Env = existing.Env
	}

	archiving := req.Archived && !existing.Archived
	if archiving && s.deps.Actor != nil {
		defer s.endBotForArchive(r, existing.ID)()
		req.State = model.BotStateSleeping
	}
	change := botChange(existing, req)
	if archiving {
		change.State = &req.State // whatever it is by now
	}
	before, updated, err := s.saveBot(r.Context(), existing.ID, judged, change)
	for errors.Is(err, errBotModelsChanged) {
		judged = modelsOf(before)
		after := judged
		setIfGiven(&after.llm, change.LLMModelID)
		setIfGiven(&after.task, change.TaskLLMModelID)
		setIfGiven(&after.share, change.TaskShareParentContext)
		if !modelsAllowed(judged, after) {
			return
		}
		before, updated, err = s.saveBot(r.Context(), existing.ID, judged, change)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishArchiveNotes(r.Context(), updated)
	if !before.Archived && updated.Archived && s.deps.Matrix != nil {
		s.deps.Matrix.OnBotArchived(r.Context(), updated.ID)
	}
	s.applyBotLiveState(&updated)
	if pod, perr := s.deps.Store.GetPod(r.Context(), updated.PodID); perr == nil && s.isPodLocked(pod) {
		updated.LatestReplySeq = 0
	}

	// A rename migrates the bot's workspace directory (/workspace/bots/<name>).
	if before.Name != updated.Name && s.deps.Sandbox != nil {
		if pod, perr := s.deps.Store.GetPod(r.Context(), updated.PodID); perr == nil {
			if rerr := s.deps.Sandbox.RenameBotWorkspace(r.Context(), pod, before.Name, updated.Name); rerr == nil {
				s.publishWorkspaceChanged(pod, []string{"/workspace/bots/" + before.Name, "/workspace/bots/" + updated.Name}, "rename_bot")
			}
		}
	}

	if updated.LLMModelID != before.LLMModelID || updated.VisionLLMModelID != before.VisionLLMModelID || updated.TaskLLMModelID != before.TaskLLMModelID || (before.Archived && !updated.Archived) {
		s.resumeBudgetPausedForBot(r.Context(), updated.ID)
	}

	s.publishBot(r.Context(), "bot_updated", updated)

	writeJSON(w, http.StatusOK, updated)
}

// handleUpdateTask handles PUT /api/bots/{botID} for a task record. Tasks inherit
// their live config from the parent, so only task_title and task_description are
// mutable; any other field is rejected with 400 and EditBot is never called on
// a task (the store also refuses it defensively). A change to a non-empty title is logged as a
// "titled" task_event on the task's own thread and broadcast as bot_updated.
func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request, existing model.Bot) {
	if pod, perr := s.deps.Store.GetPod(r.Context(), existing.PodID); perr == nil && s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		writeError(w, http.StatusBadRequest, "empty request body")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for k := range fields {
		if k != "task_title" && k != "task_description" {
			writeError(w, http.StatusBadRequest, "task mutation is not allowed for field "+k+" (only task_title and task_description may change)")
			return
		}
	}
	var body struct {
		TaskTitle       *string `json:"task_title"`
		TaskDescription *string `json:"task_description"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Field-selective, atomic patch: omitted fields keep their value and
	// manual flag, so a partial save can never clobber a value written
	// concurrently by first-prompt inference. An edited field is pinned unless
	// it stays blank on both sides (so a description-only save on a blank task
	// leaves title inference open).
	updated, titleChanged, err := s.deps.Store.PatchTaskMetadata(r.Context(), existing.ID, body.TaskTitle, body.TaskDescription)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if titleChanged {
		payload := model.TaskEventPayload{Action: model.TaskActionTitled, TaskID: existing.ID, TaskTitle: updated.TaskTitle}
		if rawPayload, merr := json.Marshal(payload); merr == nil {
			if saved, aerr := s.deps.Store.AppendMessage(r.Context(), model.Message{
				BotID:     existing.ID,
				PodID:     existing.PodID,
				Role:      "user",
				EventType: model.EventTaskEvent,
				Sender:    "task:" + existing.ID,
				Content:   string(rawPayload),
				CreatedAt: time.Now().UTC(),
			}); aerr == nil && s.deps.Hub != nil {
				s.deps.Hub.Publish(model.SSEEvent{Type: "message_created", PodID: existing.PodID, BotID: existing.ID, Payload: saved})
			}
		}
	}
	s.applyBotLiveState(&updated)
	s.publishBot(r.Context(), "bot_updated", updated)
	writeJSON(w, http.StatusOK, updated)
}

// mergeAvatarConfigJSON merges key/value pairs into a bot's avatar_config JSON
// object, returning the compact JSON string.
func mergeAvatarConfigJSON(raw string, updates map[string]any) (string, error) {
	m := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return "", fmt.Errorf("avatar_config is not a valid JSON object")
		}
	}
	for k, v := range updates {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// effectiveBotForRequest overlays a parent bot's live model and voice
// settings onto a task row using the shared model.ResolveEffectiveBot helper.
func (s *Server) effectiveBotForRequest(ctx context.Context, bot model.Bot) model.Bot {
	return model.ResolveEffectiveBot(ctx, s.deps.Store, bot)
}

// resolveBotModel delegates to LLMRouter (or any LLMResolver implemented by
// deps.LLM) to resolve the runtime endpoint+model target for a bot.
func (s *Server) resolveBotModel(ctx context.Context, pod model.Pod, bot model.Bot, purpose string) (*model.LLMTarget, error) {
	if s.deps.LLMRouter != nil {
		return s.deps.LLMRouter.ResolveBotModel(ctx, pod, bot, purpose)
	}
	if resolver, ok := s.deps.LLM.(model.LLMResolver); ok && resolver != nil {
		return resolver.ResolveBotModel(ctx, pod, bot, purpose)
	}
	modelName := strings.TrimSpace(bot.Model)
	hasVision := strings.TrimSpace(bot.VisionModel) != ""
	if purpose == "vision" {
		if v := strings.TrimSpace(bot.VisionModel); v != "" {
			modelName = v
		}
	}
	return &model.LLMTarget{
		EndpointID:     "_test_client",
		BaseURL:        "",
		ModelID:        modelName,
		DisplayName:    modelName,
		ContextWindow:  s.deps.Cfg.DefaultContextTokens,
		MaxTokens:      config.DefaultLLMMaxTokens,
		SupportsTools:  true,
		SupportsVision: hasVision,
		IsEnvFallback:  true,
	}, nil
}

// buildGoldeneyeAlignOptions builds the Goldeneye texture-alignment options,
// wiring the account's image base URL/API key for the OpenAI vision pass and —
// when a vision-capable LLM model is configured — a FallbackVision that routes
// through the control-plane LLM router with the numbered ruler inspection PNG.
func (s *Server) buildGoldeneyeAlignOptions(ctx context.Context, pod model.Pod, bot model.Bot, baseURL, apiKey string) imagegen.GoldeneyeAlignOptions {
	opts := imagegen.GoldeneyeAlignOptions{
		OpenAIBaseURL: baseURL,
		OpenAIAPIKey:  apiKey,
		OutSize:       1024,
	}
	if s.deps.LLM != nil {
		effBot := s.effectiveBotForRequest(ctx, bot)
		target, rerr := s.resolveBotModel(ctx, pod, effBot, "vision")
		if rerr == nil && target != nil && target.SupportsVision {
			ownerID := strings.TrimSpace(pod.OwnerUserID)
			if ownerID == "" {
				ownerID = strings.TrimSpace(pod.CreatedBy)
			}
			usageBotID, usageTaskID := model.BotUsageIDs(effBot)
			opts.FallbackVision = func(vctx context.Context, rulerPNG []byte, prompt string) (string, error) {
				zero := 0.0
				resp, err := s.deps.LLM.CompleteStream(vctx, model.ChatRequest{
					Priority:    model.PriorityUI,
					UserID:      ownerID,
					BotID:       usageBotID,
					TaskID:      usageTaskID,
					Purpose:     model.UsagePurposeVision,
					Model:       target.ModelID,
					Target:      target,
					Temperature: &zero,
					Messages: []model.ChatMessage{{
						Role:      "user",
						Content:   prompt,
						ImageURLs: []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(rulerPNG)},
					}},
				}, func(model.StreamDelta) {})
				if err != nil {
					return "", err
				}
				return resp.Content, nil
			}
		}
	}
	return opts
}

// resolveGoldeneyeTexturePath resolves the source texture path for the
// align-texture endpoint from an optional JSON `path` field, an
// /api/pods/.../files URL, the bot's existing avatar_config `texture` URL, or
// the default bot texture path — always strictly inside /workspace.
func resolveGoldeneyeTexturePath(bot model.Bot, reqPath string) (string, error) {
	p := strings.TrimSpace(reqPath)
	if p == "" {
		var cfg map[string]any
		if strings.TrimSpace(bot.AvatarConfig) != "" {
			_ = json.Unmarshal([]byte(bot.AvatarConfig), &cfg)
		}
		if tex, _ := cfg["texture"].(string); strings.TrimSpace(tex) != "" {
			p = tex
		}
	}
	if i := strings.Index(p, "?"); i >= 0 {
		if q, err := url.ParseQuery(p[i+1:]); err == nil {
			if qp := q.Get("path"); qp != "" {
				p = qp
			}
		}
	}
	if p == "" {
		p = "/workspace/bots/" + bot.Name + "/goldeneye-texture.png"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/workspace/" + p
	}
	clean := filepath.Clean(p)
	if clean == "/workspace" || !strings.HasPrefix(clean, "/workspace/") {
		return "", fmt.Errorf("texture path must be inside /workspace")
	}
	if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return "", fmt.Errorf("texture path must stay inside /workspace")
	}
	return clean, nil
}

// handleGenerateBotAvatarTexture generates a 1024x1024 Goldeneye UV head
// texture for a bot using the account's image-generation settings, optionally
// repainting over the browser-supplied mesh UV template.
func (s *Server) handleGenerateBotAvatarTexture(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if s.deps.ImageGen == nil {
		writeError(w, http.StatusServiceUnavailable, "image generation is not configured")
		return
	}
	baseURL, apiKey, imgModel, enabled := s.resolveUserImageSettings(r.Context(), s.deps.UserFromContext(r.Context()))
	if !enabled {
		writeError(w, http.StatusBadRequest, "account image generation is not configured — ask the user to add their OpenAI-compatible API key in the top-right account menu → Image Generation")
		return
	}

	var req struct {
		Prompt          string `json:"prompt"`
		Shape           string `json:"shape"`
		EyeColor        string `json:"eye_color"`
		TemplateDataURL string `json:"template_data_url"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}

	var refImage []byte
	refMIME := "image/png"
	if tpl := strings.TrimSpace(req.TemplateDataURL); tpl != "" {
		b64 := tpl
		if i := strings.IndexByte(b64, ','); i >= 0 {
			b64 = b64[i+1:]
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid template_data_url: "+err.Error())
			return
		}
		refImage = raw
		if mt := http.DetectContentType(raw); mt != "" {
			refMIME = mt
		}
	}
	if len(refImage) == 0 {
		refImage, _ = imagegen.RenderGoldeneyeUVTemplatePNG(1024)
		refMIME = "image/png"
	}

	res, err := s.deps.ImageGen.Generate(r.Context(), model.ImageGenRequest{
		BaseURL:        baseURL,
		APIKey:         apiKey,
		Model:          imgModel,
		Prompt:         model.GoldeneyeUVPrompt(prompt),
		Size:           "1024x1024",
		ReferenceImage: refImage,
		ReferenceName:  "template.png",
		ReferenceMIME:  refMIME,
		InputFidelity:  "high",
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, s.publicError(r.Context(), s.deps.UserFromContext(r.Context()), err, baseURL).Error())
		return
	}

	// Automatically align the generated texture onto GOLDENEYE_UV_V1; fall back
	// to the raw generated bytes when the result is not a decodable image (e.g.
	// synthetic test fakes returning non-PNG dummy bytes).
	aligned, aerr := imagegen.AlignGoldeneyeUVTexture(r.Context(), res.Data, s.buildGoldeneyeAlignOptions(r.Context(), pod, bot, baseURL, apiKey))
	writeData := res.Data
	if aerr == nil && len(aligned.PNG) > 0 {
		writeData = aligned.PNG
	}

	destPath := "/workspace/bots/" + bot.Name + "/goldeneye-texture.png"
	if _, err := s.deps.Sandbox.WriteWorkspaceFile(r.Context(), pod, destPath, bytes.NewReader(writeData)); err != nil {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	s.publishWorkspaceChanged(pod, []string{destPath}, "avatar_texture")

	shape := strings.TrimSpace(req.Shape)
	if shape == "" {
		shape = "oval"
	}
	eyeColor := strings.TrimSpace(req.EyeColor)
	if eyeColor == "" && aligned.DetectedEyeColor != "" {
		eyeColor = aligned.DetectedEyeColor
	}
	if eyeColor == "" {
		eyeColor = "#617d89"
	}
	texURL := fmt.Sprintf("/api/pods/%s/files?path=%s&t=%d", url.PathEscape(pod.ID), url.QueryEscape(destPath), time.Now().UnixMilli())
	updated, ok := s.saveAvatarConfig(w, r, bot.ID, true, func(config string) (string, error) {
		return mergeAvatarConfigJSON(config, map[string]any{
			"texture":  texURL,
			"shape":    shape,
			"eyeColor": eyeColor,
		})
	})
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bot":                updated,
		"path":               destPath,
		"texture_url":        texURL,
		"detected_eye_color": aligned.DetectedEyeColor,
		"align_method":       aligned.Method,
	})
}

// handleGenerateBotAvatarTorsoTexture generates a 1024x1024 GOLDENEYE_TORSO_UV_V1
// upper-torso/cloth texture for a bot using the account's image-generation
// settings, optionally repainting over the browser-supplied torso UV template.
func (s *Server) handleGenerateBotAvatarTorsoTexture(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if s.deps.ImageGen == nil {
		writeError(w, http.StatusServiceUnavailable, "image generation is not configured")
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	baseURL, apiKey, imgModel, enabled := s.resolveUserImageSettings(r.Context(), s.deps.UserFromContext(r.Context()))
	if !enabled {
		writeError(w, http.StatusBadRequest, "account image generation is not configured — ask the user to add their OpenAI-compatible API key in the top-right account menu → Image Generation")
		return
	}

	var req struct {
		Prompt          string `json:"prompt"`
		TorsoStyle      string `json:"torso_style"`
		TemplateDataURL string `json:"template_data_url"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}

	var refImage []byte
	refMIME := "image/png"
	if tpl := strings.TrimSpace(req.TemplateDataURL); tpl != "" {
		b64 := tpl
		if i := strings.IndexByte(b64, ','); i >= 0 {
			b64 = b64[i+1:]
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid template_data_url: "+err.Error())
			return
		}
		refImage = raw
		if mt := http.DetectContentType(raw); mt != "" {
			refMIME = mt
		}
	}
	if len(refImage) == 0 {
		refImage, _ = imagegen.RenderGoldeneyeTorsoUVTemplatePNG(1024)
		refMIME = "image/png"
	}

	res, err := s.deps.ImageGen.Generate(r.Context(), model.ImageGenRequest{
		BaseURL:        baseURL,
		APIKey:         apiKey,
		Model:          imgModel,
		Prompt:         model.GoldeneyeTorsoUVPrompt(prompt),
		Size:           "1024x1024",
		ReferenceImage: refImage,
		ReferenceName:  "template.png",
		ReferenceMIME:  refMIME,
		InputFidelity:  "high",
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, s.publicError(r.Context(), s.deps.UserFromContext(r.Context()), err, baseURL).Error())
		return
	}

	destPath := "/workspace/bots/" + bot.Name + "/goldeneye-torso.png"
	if _, err := s.deps.Sandbox.WriteWorkspaceFile(r.Context(), pod, destPath, bytes.NewReader(res.Data)); err != nil {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	s.publishWorkspaceChanged(pod, []string{destPath}, "avatar_torso_texture")

	texURL := fmt.Sprintf("/api/pods/%s/files?path=%s&t=%d", url.PathEscape(pod.ID), url.QueryEscape(destPath), time.Now().UnixMilli())

	style := strings.ToLower(strings.TrimSpace(req.TorsoStyle))
	updates := map[string]any{"torsoTexture": texURL}
	switch style {
	case "trenchcoat", "suit", "armor", "coat":
		updates["torsoStyle"] = style
	}
	if _, ok := s.saveAvatarConfig(w, r, bot.ID, true, func(config string) (string, error) {
		cfg, err := mergeAvatarConfigJSON(config, updates)
		if err != nil || style != "auto" {
			return cfg, err
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(cfg), &m); err != nil {
			return "", err
		}
		delete(m, "torsoStyle")
		b, err := json.Marshal(m)
		return string(b), err
	}); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"path":           destPath,
		"texture_url":    texURL,
		"revised_prompt": res.RevisedPrompt,
		"model":          res.Model,
	})
}

// handleBotAvatarShaderReport records how a bot's own avatar shader fared in
// the caller's browser, which is the only place it is ever compiled: whether it
// runs, and if not, the compile error or how it was too slow. The report is
// kept in avatar_config beside the shader, where configure_avatar shows it to
// the bot. A report of some other version of the shader is ignored.
func (s *Server) handleBotAvatarShaderReport(w http.ResponseWriter, r *http.Request) {
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	var req struct {
		ShaderID   string  `json:"shader_id"`
		OK         bool    `json:"ok"`
		Stage      string  `json:"stage"`
		Message    string  `json:"message"`
		Resolution int     `json:"resolution"`
		FrameMS    float64 `json:"frame_ms"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg := map[string]any{}
	if strings.TrimSpace(bot.AvatarConfig) != "" {
		_ = json.Unmarshal([]byte(bot.AvatarConfig), &cfg)
	}
	src, _ := cfg[model.AvatarShaderKey].(string)
	id, _ := cfg[model.AvatarShaderIDKey].(string)
	if src == "" || id == "" || req.ShaderID != id {
		writeJSON(w, http.StatusOK, map[string]any{"recorded": false})
		return
	}
	status := model.AvatarShaderStatus{ID: id, OK: req.OK, At: time.Now().UTC().Format(time.RFC3339)}
	if req.OK {
		if req.Resolution > 0 && req.Resolution <= 4096 {
			status.Resolution = req.Resolution
		}
		if req.FrameMS > 0 && req.FrameMS < 100000 {
			status.FrameMS = req.FrameMS
		}
	} else {
		status.Stage = "runtime"
		for _, stage := range model.AvatarShaderStages {
			if req.Stage == stage {
				status.Stage = stage
			}
		}
		status.Message = model.CleanAvatarShaderMessage(req.Message)
	}
	if _, ok := s.saveAvatarConfig(w, r, bot.ID, false, func(config string) (string, error) {
		merged, err := mergeAvatarConfigJSON(config, map[string]any{model.AvatarShaderStatusKey: status})
		if err == nil && len(merged) > 32768 {
			err = errors.New("avatar_config would exceed 32768 bytes")
		}
		return merged, err
	}); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": true})
}

// handleAlignBotAvatarTexture re-aligns an existing source texture onto the
// canonical GOLDENEYE_UV_V1 atlas (detecting landmarks, stripping any
// clothing/collar, and warping) and applies it as the bot's Goldeneye texture.
func (s *Server) handleAlignBotAvatarTexture(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	srcPath, err := resolveGoldeneyeTexturePath(bot, req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := s.deps.Sandbox.ReadFileBytes(r.Context(), pod, srcPath, 16<<20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read texture: "+err.Error())
		return
	}
	if len(raw) == 0 {
		writeError(w, http.StatusBadRequest, "texture file is empty")
		return
	}
	// Do NOT require enabled == true here: AlignGoldeneyeUVTexture works even
	// without an OpenAI key via the LLM vision fallback or pure-Go heuristic.
	baseURL, apiKey, _, _ := s.resolveUserImageSettings(r.Context(), s.deps.UserFromContext(r.Context()))
	aligned, err := imagegen.AlignGoldeneyeUVTexture(r.Context(), raw, s.buildGoldeneyeAlignOptions(r.Context(), pod, bot, baseURL, apiKey))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to align texture: "+err.Error())
		return
	}

	destPath := "/workspace/bots/" + bot.Name + "/goldeneye-texture.png"
	if _, err := s.deps.Sandbox.WriteWorkspaceFile(r.Context(), pod, destPath, bytes.NewReader(aligned.PNG)); err != nil {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	s.publishWorkspaceChanged(pod, []string{destPath}, "avatar_align_texture")
	texURL := fmt.Sprintf("/api/pods/%s/files?path=%s&t=%d", url.PathEscape(pod.ID), url.QueryEscape(destPath), time.Now().UnixMilli())
	updated, ok := s.saveAvatarConfig(w, r, bot.ID, true, func(config string) (string, error) {
		return mergeAvatarConfigJSON(config, map[string]any{"texture": texURL})
	})
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bot":                updated,
		"path":               destPath,
		"texture_url":        texURL,
		"align_method":       aligned.Method,
		"detected_eye_color": aligned.DetectedEyeColor,
	})
}

// archivedBotSuffixRe matches the random suffix archivedBotName appends.
var archivedBotSuffixRe = regexp.MustCompile(`-archived-[0-9a-f]{6}$`)

// maxBotNameLen keeps archived names within the restorable bot slug length.
const maxBotNameLen = 63

// archivedBotName returns name with a random "-archived-xxxxxx" suffix so the
// original name is freed for a new bot. Any previous archive suffix is
// replaced, and the base is truncated to keep the result within maxBotNameLen.
func archivedBotName(name string) string {
	base := archivedBotSuffixRe.ReplaceAllString(name, "")
	suffix := "-archived-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
	if len(base)+len(suffix) > maxBotNameLen {
		base = strings.TrimRight(base[:maxBotNameLen-len(suffix)], "-_")
	}
	return base + suffix
}

// unarchivedBotName strips an archive suffix added by archivedBotName.
func unarchivedBotName(name string) (string, bool) {
	if !archivedBotSuffixRe.MatchString(name) {
		return name, false
	}
	base := archivedBotSuffixRe.ReplaceAllString(name, "")
	return base, base != ""
}

func (s *Server) handleArchiveBot(w http.ResponseWriter, r *http.Request) {
	botID := r.PathValue("botID")
	bot, err := s.deps.Store.GetBot(r.Context(), botID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if bot.IsTask() {
		writeError(w, http.StatusBadRequest, "tasks archive/unarchive only via their parent bot")
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), bot.PodID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	var req struct {
		Archived bool `json:"archived"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Archived && s.deps.Actor != nil {
		defer s.endBotForArchive(r, bot.ID)()
	}
	// Archiving renames the bot with a random suffix so its name is freed for
	// a new bot; restoring strips the suffix again when the original name is
	// still free.
	siblings, siblingsErr := s.deps.Store.ListBotsByPod(r.Context(), bot.PodID)
	before, stored, err := s.deps.Store.EditBot(r.Context(), bot.ID, func(cur model.Bot) (model.BotChange, error) {
		change := model.BotChange{Archived: &req.Archived}
		if req.Archived && s.deps.Actor != nil {
			sleeping := model.BotStateSleeping
			change.State = &sleeping
		}
		if req.Archived && !cur.Archived {
			name := archivedBotName(cur.Name)
			change.Name = &name
		} else if base, ok := unarchivedBotName(cur.Name); ok && !req.Archived && cur.Archived && siblingsErr == nil &&
			!slices.ContainsFunc(siblings, func(sb model.Bot) bool { return sb.ID != cur.ID && sb.Name == base }) {
			change.Name = &base
		}
		return change, nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishArchiveNotes(r.Context(), stored)
	if !before.Archived && stored.Archived && s.deps.Matrix != nil {
		s.deps.Matrix.OnBotArchived(r.Context(), bot.ID)
	}
	updated, err := s.deps.Store.GetBot(r.Context(), bot.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if before.Name != stored.Name && s.deps.Sandbox != nil {
		if rerr := s.deps.Sandbox.RenameBotWorkspace(r.Context(), pod, before.Name, stored.Name); rerr == nil {
			s.publishWorkspaceChanged(pod, []string{"/workspace/bots/" + before.Name, "/workspace/bots/" + stored.Name}, "archive_bot")
		}
	}
	s.applyBotLiveState(&updated)
	s.publishBot(r.Context(), "bot_updated", updated)
	writeJSON(w, http.StatusOK, updated)
}

// endBotForArchive ends the work of a bot about to be archived. The bot is held
// until release is called, once it is stored as archived, which keeps it from waking
// from then on. Its monitors end here; unarchiving does not restart them.
func (s *Server) endBotForArchive(r *http.Request, botID string) (release func()) {
	release = s.deps.Actor.EndBot(botID)
	if aprActor, ok := s.deps.Actor.(bashApprovalActor); ok {
		aprActor.CancelBotBashApprovals(r.Context(), botID, s.deps.UserFromContext(r.Context()))
	}
	return release
}

// publishArchiveNotes shows the notes that EditBot put in the logs of a bot and
// its tasks, and of bots that wait for them, and wakes these.
func (s *Server) publishArchiveNotes(ctx context.Context, bot model.Bot) {
	woken := map[string]bool{}
	for _, m := range bot.ArchiveNotes {
		if s.deps.Hub != nil {
			s.deps.Hub.Publish(model.SSEEvent{Type: "message_created", PodID: m.PodID, BotID: m.BotID, Payload: m})
		}
		if !woken[m.PodID] {
			woken[m.PodID] = true
			s.wakePendingForPod(context.WithoutCancel(ctx), m.PodID)
		}
	}
}

func (s *Server) wakePendingForPod(ctx context.Context, podID string) {
	if waker, ok := s.deps.Actor.(interface {
		WakePendingForPod(context.Context, string)
	}); ok {
		waker.WakePendingForPod(ctx, podID)
	}
}

func (s *Server) handleDeleteBot(w http.ResponseWriter, r *http.Request) {
	botID := r.PathValue("botID")
	bot, err := s.deps.Store.GetBot(r.Context(), botID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod, perr := s.deps.Store.GetPod(r.Context(), bot.PodID); perr == nil && s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	// Two-step permanent delete: a bot must be archived, and a task must be
	// closed, before either can be removed.
	if bot.IsTask() {
		if bot.TaskStatus != model.TaskStatusClosed {
			writeError(w, http.StatusConflict, "task must be closed before it can be permanently deleted")
			return
		}
	} else if !bot.Archived {
		writeError(w, http.StatusConflict, "bot must be archived before it can be permanently deleted")
		return
	}
	if s.deps.Actor != nil {
		defer s.deps.Actor.EndBot(botID)()
		if aprActor, ok := s.deps.Actor.(bashApprovalActor); ok {
			aprActor.CancelBotBashApprovals(r.Context(), bot.ID, s.deps.UserFromContext(r.Context()))
		}
	}
	if err := s.deps.Store.DeleteBot(r.Context(), botID); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.purgeBotTTSSummaries(botID)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{
			Type:  "bot_deleted",
			PodID: bot.PodID,
			BotID: bot.ID,
			Payload: map[string]any{
				"id":            bot.ID,
				"pod_id":        bot.PodID,
				"parent_bot_id": bot.ParentBotID,
			},
		})
	}
	// If no bots remain in the pod, put its stateless VM container to sleep
	// immediately (preserving the workspace volume).
	if s.deps.Sandbox != nil {
		if remaining, err := s.deps.Store.ListBotsByPod(r.Context(), bot.PodID); err == nil && len(remaining) == 0 {
			if pod, perr := s.deps.Store.GetPod(r.Context(), bot.PodID); perr == nil {
				s.podSSH.ClosePod(pod.ID)
				s.ClosePodPreviewTunnels(pod.ID)
				s.ClosePodCDPSessions(pod.ID)
				s.tryResetPodVM(r.Context(), pod, "after its last bot was deleted")
				if s.deps.Hub != nil {
					s.deps.Hub.Publish(model.SSEEvent{
						Type:    "pod_vm_status",
						PodID:   pod.ID,
						Payload: s.podVMStatus(r.Context(), pod),
					})
				}
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetMessages(w http.ResponseWriter, r *http.Request) {
	botID := r.PathValue("botID")
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	var beforeSeq int64
	if v := r.URL.Query().Get("before_seq"); v != "" {
		beforeSeq, _ = strconv.ParseInt(v, 10, 64)
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	msgs, err := s.deps.Store.ListMessages(r.Context(), botID, beforeSeq, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if msgs == nil {
		msgs = []model.Message{}
	}
	cps, err := s.deps.Store.ListCheckpoints(r.Context(), botID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if cps == nil {
		cps = []model.Checkpoint{}
	}
	paused, err := s.deps.Store.ListPausedMailbox(r.Context(), botID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if paused == nil {
		paused = []model.MailboxEvent{}
	}

	// Reload mid-turn must restore the exact live state. Only the initial load
	// (before_seq == 0) carries the live block; incremental fetches replay the
	// committed transcript instead.
	var live *model.BotLiveState
	if beforeSeq == 0 && s.deps.Actor != nil {
		if ls, ok := s.deps.Actor.LiveState(botID); ok {
			live = &ls
		} else {
			// Fallback so a reload always gets a canonical live state block even
			// before the actor has run its first turn since daemon boot.
			live = &model.BotLiveState{BotID: bot.ID, PodID: bot.PodID, State: bot.State, CurrentActivity: bot.CurrentActivity, Seq: s.deps.Actor.BootSeq()}
		}
	}

	var budgetPause *model.BotBudgetPause
	if bp, berr := s.deps.Store.GetBotBudgetPause(r.Context(), botID); berr == nil && bp != nil {
		budgetPause = s.resolveBudgetPauseForViewer(r.Context(), s.deps.UserFromContext(r.Context()), bp)
	}

	writeJSON(w, http.StatusOK, model.ThreadResponse{
		Messages:         msgs,
		Checkpoints:      cps,
		PausedEvents:     paused,
		PendingApprovals: s.pendingApprovalPromptsForBot(r.Context(), botID),
		BudgetPause:      budgetPause,
		Live:             live,
	})
}

func (s *Server) resolveBudgetPauseForViewer(ctx context.Context, viewerUserID string, bp *model.BotBudgetPause) *model.BotBudgetPause {
	if bp == nil {
		return nil
	}
	out := *bp
	out.ModelLabel = "shared model"
	viewer := strings.TrimSpace(viewerUserID)
	if viewer != "" && strings.TrimSpace(out.LLMModelID) != "" {
		if acc, err := s.deps.Store.GetAccessibleLLMModel(ctx, viewer, out.LLMModelID); err == nil && acc != nil {
			if !acc.Granted || (acc.Model.Enabled && acc.Endpoint.Enabled) {
				if lbl := strings.TrimSpace(acc.Model.DisplayName); lbl != "" {
					out.ModelLabel = lbl
				} else if acc.Model.ModelID != "" {
					out.ModelLabel = acc.Model.ModelID
				}
			} else if viewer == out.SpenderID {
				out.ModelLabel = "unavailable model"
			}
		} else if viewer == out.SpenderID {
			if _, merr := s.deps.Store.GetLLMModel(ctx, out.LLMModelID); merr == nil {
				out.ModelLabel = "unavailable model"
			} else {
				out.ModelLabel = "deleted model"
			}
		}
	}
	return &out
}

func (s *Server) writeGrantBudgetExceededError(w http.ResponseWriter, r *http.Request, botID string, err error) {
	viewer := s.deps.UserFromContext(r.Context())
	var resolved *model.BotBudgetPause
	if bp, berr := s.deps.Store.GetBotBudgetPause(r.Context(), botID); berr == nil && bp != nil {
		resolved = s.resolveBudgetPauseForViewer(r.Context(), viewer, bp)
	}
	msg := "This bot is paused because its shared model token budget is exhausted."
	if resolved != nil && resolved.PauseReason == model.BudgetPauseReasonInFlight {
		if resolved.TokenLimit > 0 && resolved.BudgetPeriod != "" {
			msg = fmt.Sprintf("This bot is paused because other running calls are holding the remaining %s token budget for %s (%d / %d tokens settled).",
				resolved.BudgetPeriod, resolved.ModelLabel, resolved.TokensUsed, resolved.TokenLimit)
		} else {
			msg = fmt.Sprintf("This bot is paused because other running calls are holding the remaining token budget for %s.", resolved.ModelLabel)
		}
	} else if resolved != nil && !resolved.ResetAt.IsZero() {
		msg = fmt.Sprintf("This bot is paused because %s reached its %s token budget (resets %s UTC).",
			resolved.ModelLabel, resolved.BudgetPeriod, resolved.ResetAt.UTC().Format("2006-01-02 15:04"))
	} else {
		var gbe *model.GrantBudgetExceededError
		if errors.As(err, &gbe) && !gbe.ResetAt.IsZero() {
			if gbe.PauseReason == model.BudgetPauseReasonInFlight {
				msg = "Other running calls are holding the remaining shared model token budget headroom."
			} else {
				msg = fmt.Sprintf("Shared model token budget exhausted (resets %s UTC).", gbe.ResetAt.UTC().Format("2006-01-02 15:04"))
			}
		}
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error":        msg,
		"code":         "grant_budget_exceeded",
		"budget_pause": resolved,
	})
}

// msgBotArchived answers (409) a request that would give an archived bot work.
const msgBotArchived = "bot is archived — restore it in Pod Settings -> Bots first"

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	botID := r.PathValue("botID")
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.Archived {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	var req model.SendMessageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		writeError(w, http.StatusBadRequest, "content cannot be empty")
		return
	}
	if !s.enforceReopenTaskCrossEndpointPolicy(w, r, pod, bot, req.ConfirmCrossEndpoint) {
		return
	}
	if !s.requireBotLLMReady(w, r, pod, bot, false) {
		return
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	msg, err := s.deps.Actor.SendUserMessage(r.Context(), botID, s.deps.UserFromContext(r.Context()), req.Content)
	if err != nil {
		if errors.Is(err, model.ErrGrantBudgetExceeded) {
			s.writeGrantBudgetExceededError(w, r, botID, err)
			return
		}
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) handleSubmitInterviewReply(w http.ResponseWriter, r *http.Request) {
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.Archived {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	var req model.InterviewReplyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.enforceReopenTaskCrossEndpointPolicy(w, r, pod, bot, req.ConfirmCrossEndpoint) {
		return
	}
	if !s.requireBotLLMReady(w, r, pod, bot, true) {
		return
	}
	msg, err := s.deps.Actor.SubmitInterviewReply(r.Context(), r.PathValue("botID"), s.deps.UserFromContext(r.Context()), req)
	if err != nil {
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

// handleSubmitSecret accepts the user's zero-exposure secret value (or
// cancellation) for a pending secret_prompt. It never logs req.Value.
func (s *Server) handleSubmitSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.Archived {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	if !s.requireBotLLMReady(w, r, pod, bot, false) {
		return
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	var req model.SecretSubmitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	msg, err := s.deps.Actor.SubmitSecret(r.Context(), bot.ID, s.deps.UserFromContext(r.Context()), req)
	if err != nil {
		low := strings.ToLower(err.Error())
		switch {
		case errors.Is(err, model.ErrGrantBudgetExceeded):
			s.writeGrantBudgetExceededError(w, r, r.PathValue("botID"), err)
		case errors.Is(err, model.ErrPodLocked):
			writeError(w, http.StatusLocked, "Pod workspace is locked — unlock it with your hardware security key or offline recovery key.")
		case errors.Is(err, model.ErrBotArchived):
			writeError(w, http.StatusConflict, msgBotArchived)
		case store.IsForeignKeyViolation(err):
			writeGoneMeanwhile(w, err)
		case isNotFoundError(err):
			writeError(w, http.StatusNotFound, err.Error())
		case strings.Contains(low, "already been completed"):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if s.deps.Sandbox != nil {
		s.publishPodVMStatus(r.Context(), pod)
	}
	writeJSON(w, http.StatusOK, msg)
}

// handleDismissBotAlert appends an explicit alert_dismissed message (role
// "system", so the compactor skips it and no LLM turn is triggered).
func (s *Server) handleDismissBotAlert(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	alertID := strings.TrimSpace(r.PathValue("alertID"))
	if alertID == "" {
		writeError(w, http.StatusBadRequest, "alertID is required")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	msg := model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "system",
		EventType: model.EventAlertDismissed,
		Sender:    user,
		Content:   fmt.Sprintf("<event type=\"alert_dismissed\" alert_id=%q from=%q/>", alertID, user),
		CreatedAt: time.Now().UTC(),
	}
	saved, err := s.deps.Store.AppendMessage(r.Context(), msg)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleGetPodFile(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	path := filepath.Clean(r.URL.Query().Get("path"))
	if !strings.HasPrefix(path, "/workspace/") {
		writeError(w, http.StatusBadRequest, "path must start with /workspace/")
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	st, err := s.deps.Sandbox.StatWorkspaceFile(r.Context(), pod, path)
	if err != nil {
		s.writePodFileError(w, r, err)
		return
	}
	if st.IsDir {
		writeError(w, http.StatusNotFound, "sandbox: file not found: "+path+" is a directory")
		return
	}
	size := st.Size
	if size < 0 {
		size = 0
	}

	status := http.StatusOK
	start, length := int64(0), size
	if rh := r.Header.Get("Range"); rh != "" && r.Header.Get("If-Range") == "" {
		rs, rl, res := parseByteRange(rh, size)
		switch res {
		case byteRangeOK:
			status, start, length = http.StatusPartialContent, rs, rl
		case byteRangeUnsatisfiable:
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "requested range not satisfiable")
			return
		}
	}

	var body io.ReadCloser
	if r.Method != http.MethodHead && length > 0 {
		body, err = s.deps.Sandbox.OpenWorkspaceFileRange(r.Context(), pod, path, start, length)
		if err != nil {
			s.writePodFileError(w, r, err)
			return
		}
		defer body.Close()
	}

	ct, inline := servedFileMIME(path)
	forceDownload := r.URL.Query().Get("download") == "1" || strings.EqualFold(r.URL.Query().Get("download"), "true")
	baseName := filepath.Base(path)
	h := w.Header()
	setPodBytesHeaders(h, ct)
	if forceDownload || !inline {
		h.Set("Content-Disposition", formatContentDisposition("attachment", baseName))
	} else {
		h.Set("Content-Disposition", formatContentDisposition("inline", baseName))
	}
	if pod.Encrypted {
		// Decrypted workspace bytes must not persist in the browser disk cache
		// across Pod locks.
		h.Set("Cache-Control", "private, no-store")
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	if status == http.StatusPartialContent {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
	}
	w.WriteHeader(status)
	if body == nil {
		return
	}
	buf := make([]byte, 64<<10)
	_, _ = io.CopyBuffer(w, io.LimitReader(body, length), buf)
}

// writePodFileError maps sandbox stat/stream errors for /files to HTTP status
// codes: 423 locked, 404 missing or non-regular (matching the historical
// `test -f` semantics), 400 for paths escaping /workspace.
func (s *Server) writePodFileError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, model.ErrPodLocked):
		s.writeStoreError(w, model.ErrPodLocked)
	case errors.Is(err, model.ErrWorkspaceNotFound), errors.Is(err, os.ErrNotExist),
		errors.Is(err, model.ErrWorkspaceNotRegularFile):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, model.ErrWorkspaceInvalidPath):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.writeOperationError(w, r, "sandbox", err)
	}
}

type byteRangeResult int

const (
	byteRangeIgnore byteRangeResult = iota // absent, malformed, or multi-range: serve the full body
	byteRangeOK
	byteRangeUnsatisfiable
)

// parseByteRange parses a single RFC 9110 byte range ("bytes=a-b", "bytes=a-",
// "bytes=-n") against a representation of the given size, returning the start
// offset and length to serve. Malformed and multi-range headers are ignored
// (the caller serves 200 with the full body).
func parseByteRange(header string, size int64) (int64, int64, byteRangeResult) {
	const unit = "bytes="
	header = strings.TrimSpace(header)
	if len(header) < len(unit) || !strings.EqualFold(header[:len(unit)], unit) {
		return 0, 0, byteRangeIgnore
	}
	spec := strings.TrimSpace(header[len(unit):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, byteRangeIgnore
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, byteRangeIgnore
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])
	parse := func(v string) (int64, bool) {
		if v == "" {
			return 0, false
		}
		for i := 0; i < len(v); i++ {
			if v[i] < '0' || v[i] > '9' {
				return 0, false
			}
		}
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil
	}
	if startStr == "" {
		suffix, ok := parse(endStr)
		if !ok {
			return 0, 0, byteRangeIgnore
		}
		if suffix == 0 || size <= 0 {
			return 0, 0, byteRangeUnsatisfiable
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, suffix, byteRangeOK
	}
	start, ok := parse(startStr)
	if !ok {
		return 0, 0, byteRangeIgnore
	}
	end := size - 1
	if endStr != "" {
		e, ok := parse(endStr)
		if !ok {
			return 0, 0, byteRangeIgnore
		}
		if start > e {
			return 0, 0, byteRangeUnsatisfiable
		}
		if e < end {
			end = e
		}
	}
	if start >= size {
		return 0, 0, byteRangeUnsatisfiable
	}
	return start, end - start + 1, byteRangeOK
}

func (s *Server) handleListWorkspace(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		path = "/workspace"
	}
	cleanPath := filepath.Clean(path)
	if cleanPath != "/workspace" && !strings.HasPrefix(cleanPath, "/workspace/") {
		writeError(w, http.StatusBadRequest, "path must be inside /workspace")
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	entries, err := s.deps.Sandbox.ListWorkspaceDir(r.Context(), pod, cleanPath)
	if err != nil {
		if errors.Is(err, model.ErrPodLocked) {
			writeError(w, http.StatusLocked, "Pod workspace is locked — unlock it with your hardware security key or offline recovery key.")
			return
		}
		// 404 only for a typed not-found (os.ErrNotExist from the sandbox's
		// listing, or model.ErrNotFound), never for a message saying "not found".
		if errors.Is(err, os.ErrNotExist) || isNotFoundError(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "not a directory") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	if entries == nil {
		entries = []model.WorkspaceEntry{}
	}
	writeJSON(w, http.StatusOK, model.WorkspaceListResponse{Path: cleanPath, Entries: entries})
}

func (s *Server) handleViewWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	cleanPath := filepath.Clean(r.URL.Query().Get("path"))
	if !strings.HasPrefix(cleanPath, "/workspace/") {
		writeError(w, http.StatusBadRequest, "path must be inside /workspace (not the root)")
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	rawURL := fmt.Sprintf("/api/pods/%s/files?path=%s", url.PathEscape(pod.ID), url.QueryEscape(cleanPath))
	if ct, isVideo := videoMIME(cleanPath); isVideo {
		// Videos are previewed by streaming /files with Range requests; only
		// stat metadata is needed here, so large videos open instantly.
		st, err := s.deps.Sandbox.StatWorkspaceFile(r.Context(), pod, cleanPath)
		if err != nil {
			s.writeWorkspaceViewError(w, r, err)
			return
		}
		if st.IsDir {
			writeError(w, http.StatusBadRequest, "path is a directory")
			return
		}
		mtime := st.ModTime
		sum := sha256.Sum256([]byte(fmt.Sprintf("video:%d:%d", st.Size, mtime.UnixNano())))
		resp := model.WorkspaceFileViewResponse{
			Path:        cleanPath,
			Name:        filepath.Base(cleanPath),
			Kind:        "video",
			MIME:        ct,
			ContentHash: hex.EncodeToString(sum[:16]),
			TotalSize:   st.Size,
			RawURL:      rawURL,
		}
		if !mtime.IsZero() {
			resp.Mtime = &mtime
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	preview, err := s.deps.Sandbox.ReadWorkspaceFile(r.Context(), pod, cleanPath, 1<<20)
	if err != nil {
		s.writeWorkspaceViewError(w, r, err)
		return
	}
	if preview.IsDir {
		writeError(w, http.StatusBadRequest, "path is a directory")
		return
	}

	sum := sha256.Sum256(preview.Data)
	resp := model.WorkspaceFileViewResponse{
		Path:        cleanPath,
		Name:        filepath.Base(cleanPath),
		Kind:        "binary",
		MIME:        "application/octet-stream",
		ContentHash: hex.EncodeToString(sum[:16]),
		TotalSize:   preview.TotalSize,
		RawURL:      rawURL,
	}

	if ct, isImg := mediaMIME(cleanPath); isImg {
		resp.Kind = "image"
		resp.MIME = ct
		if strings.EqualFold(filepath.Ext(cleanPath), ".svg") && !preview.Truncated && utf8.Valid(preview.Data) {
			resp.Content = string(preview.Data)
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if isMarkdownExt(cleanPath) {
		data := sandbox.TrimIncompleteUTF8(preview.Data, preview.Truncated)
		if utf8.Valid(data) {
			resp.Kind = "markdown"
			resp.MIME = "text/markdown; charset=utf-8"
			resp.Content = string(data)
			resp.Truncated = preview.Truncated
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}

	data := sandbox.TrimIncompleteUTF8(preview.Data, preview.Truncated)
	if bytes.IndexByte(preview.Data, 0) < 0 && utf8.Valid(data) {
		resp.Kind = "text"
		resp.MIME = "text/plain; charset=utf-8"
		resp.Content = string(data)
		resp.Truncated = preview.Truncated
	} else {
		resp.Kind = "binary"
		resp.MIME = "application/octet-stream"
		resp.Content = ""
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeWorkspaceViewError maps sandbox errors for /workspace/view to HTTP
// status codes (423 locked, 404 missing, 400 escaping or non-regular paths).
func (s *Server) writeWorkspaceViewError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, model.ErrPodLocked) {
		writeError(w, http.StatusLocked, "Pod workspace is locked — unlock it with your hardware security key or offline recovery key.")
		return
	}
	// 404 only for a path that does not exist, told by the error's type: a
	// message is not enough ("image not found" while the Pod boots is a passing
	// server error, and the web UI forgets a Files tile's file on a 404).
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, model.ErrWorkspaceNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	low := strings.ToLower(err.Error())
	if errors.Is(err, model.ErrWorkspaceInvalidPath) || errors.Is(err, model.ErrWorkspaceNotRegularFile) ||
		strings.Contains(low, "outside") || strings.Contains(low, "escape") {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeOperationError(w, r, "sandbox", err)
}

// lazyArchiveResponseWriter defers committing the HTTP status + download
// headers until the first non-empty Write, so a sandbox error that writes zero
// bytes can still be answered with a clean JSON error status (rather than a
// committed 200 OK). It is used for the streaming .7z workspace export.
type lazyArchiveResponseWriter struct {
	http.ResponseWriter
	filename    string
	wroteHeader bool
}

func (lw *lazyArchiveResponseWriter) setHeaders() {
	h := lw.ResponseWriter.Header()
	setPodBytesHeaders(h, "application/x-7z-compressed")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, lw.filename))
	h.Set("Cache-Control", "no-store")
}

func (lw *lazyArchiveResponseWriter) WriteHeader(status int) {
	if lw.wroteHeader {
		return
	}
	lw.wroteHeader = true
	lw.setHeaders()
	lw.ResponseWriter.WriteHeader(status)
}

func (lw *lazyArchiveResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
	return lw.ResponseWriter.Write(p)
}

func sanitizeArchiveDomain(host string) string {
	host = strings.TrimSpace(host)
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	host = strings.Trim(host, "[]")
	host = strings.ToLower(strings.TrimSpace(host))
	var b strings.Builder
	for i := 0; i < len(host); i++ {
		c := host[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-.")
}

func (s *Server) exportArchiveFilename(r *http.Request, podSlug string, now time.Time) string {
	domain := sanitizeArchiveDomain(r.Header.Get("X-Forwarded-Host"))
	if domain == "" {
		reqHost := sanitizeArchiveDomain(r.Host)
		cfgRP := sanitizeArchiveDomain(s.deps.Cfg.WebAuthnRPID)
		if reqHost != "" && !(reqHost == "example.com" && cfgRP != "") {
			domain = reqHost
		} else if cfgRP != "" {
			domain = cfgRP
		}
	}
	if domain == "" {
		domain = "localhost"
	}
	slug := strings.TrimSpace(podSlug)
	if slug == "" {
		slug = "pod"
	}
	return fmt.Sprintf("%s-%s-%s.7z", domain, slug, now.Format("2006-01-02"))
}

// handleExportWorkspace streams a `.7z` archive of a Pod's /workspace. For
// encrypted Pods the browser wraps the stream into a `.7z.fido` archive using
// the WebAuthn PRF `rpId` from /api/security/status.
func (s *Server) handleExportWorkspace(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if pod.Encrypted && s.deps.Vault != nil {
		locked, _ := s.deps.Vault.PodLockState(pod)
		if locked {
			writeError(w, http.StatusLocked, model.ErrPodLocked.Error())
			return
		}
		s.deps.Vault.TouchPod(pod.ID)
	}

	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}

	// The versioned Pod metadata & chat-history manifest goes into the archive so
	// both .7z and WebAuthn-wrapped .7z.fido backups carry it. Best-effort: a
	// manifest build failure still exports a workspace-only archive.
	manifest, merr := s.buildPodArchiveManifest(r.Context(), pod)
	if merr != nil {
		log.Printf("ratchet [WARN] export: the archive has no Pod settings: %s", merr)
		manifest = nil
	}

	filename := s.exportArchiveFilename(r, pod.Slug, time.Now())
	lw := &lazyArchiveResponseWriter{ResponseWriter: w, filename: filename}

	err = s.deps.Sandbox.ExportWorkspace7z(r.Context(), pod, manifest, lw)
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	if err != nil {
		if !lw.wroteHeader {
			s.writeOperationError(w, r, "sandbox", err)
			return
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{
				Level:   "error",
				Source:  "export",
				Message: "Workspace export failed mid-stream",
				Details: err.Error(),
			})
		} else {
			log.Printf("ratchet [ERROR] export: %s", err)
		}
		return
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
}

// maxWorkspaceImportBytes bounds a restored `.7z` archive upload to 2 GiB.
const maxWorkspaceImportBytes = 2 << 30

// restoredBotSlugRe matches a valid restored /workspace/bots/<name> directory
// slug: lowercase alphanumeric with an optional trailing run of hyphens or
// underscores, 1..63 characters total.
var restoredBotSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func isValidRestoredBotSlug(s string) bool {
	return restoredBotSlugRe.MatchString(s)
}

// handleImportWorkspace restores a `.7z` archive (streamed as the raw request
// body) into a Pod's /workspace, then re-discovers any /workspace/bots/<name>
// directories the archive restored and creates matching bot records.
func (s *Server) handleImportWorkspace(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}

	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}

	rollbackOnErr := r.URL.Query().Get("rollback_on_error") == "1" ||
		strings.EqualFold(r.URL.Query().Get("rollback_on_error"), "true")

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}

	// One at a time: two would extract over each other, and settle one approval
	// mode for both. The Pod stays, also with rollback_on_error: it is the other's.
	turn := new(byte)
	if _, busy := s.podImports.LoadOrStore(pod.ID, turn); busy {
		writeError(w, http.StatusConflict, "another backup is being restored into this Pod: try again when that has finished")
		return
	}
	release := func() bool { return s.podImports.CompareAndDelete(pod.ID, turn) }
	defer release()
	// What follows the upload has a deadline, but can wait for a lock that has
	// none: once the client is gone, the Pod is free again after importTurnLimit.
	defer context.AfterFunc(r.Context(), func() { time.AfterFunc(importTurnLimit, func() { release() }) })()

	user := strings.TrimSpace(s.deps.UserFromContext(r.Context()))
	archive := &podArchiveImport{s: s, podID: pod.ID, user: user}
	archive.run, _ = r.Context().Value(importRunKey{}).(*userRun)
	up, stop := newImportUpload(r.Context(), http.MaxBytesReader(w, r.Body, maxWorkspaceImportBytes), func() {
		if archive.run != nil {
			s.importRuns.set(archive.run.importRun, importRestoring)
		}
	})
	defer stop()
	resp, err := s.importPodArchive(up.ctx, pod, up, archive)
	// Before the Pod can go: access can have been lost since the import began.
	readers := s.importReaders(pod.ID, pod.OwnerUserID, user)
	if s.podGone(pod.ID) {
		// Whatever the import ran into because of that. Files it wrote since outside
		// the workspace go too.
		err = model.ErrPodDeleted
		s.removePodDiskDirs(pod.ID)
	}
	if err == nil {
		archive.ended(r.Context(), pod, http.StatusOK, model.PodImportPayload{Restored: true, Warnings: resp.Warnings}, readers)
		if !readers[user].may {
			resp = podImportResponse{PodID: pod.ID, Restored: true, RestoredBots: []string{}, DiscoveredBots: []string{}}
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// One who has lost the Pod does not delete it, whatever the import failed of. Nor is it
	// deleted when that cannot be checked.
	var lost *accessLostError
	var leave error // why it stays
	if errors.As(err, &lost) {
		leave = lost
	}
	may := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		leave = archive.stillOwner(ctx)
		return leave
	}
	if s.podGone(pod.ID) {
		may = nil // it is nobody's any more
	} // else ErrPodDeleted says only that a delete was begun: it can fail, and the Pod stays
	removed := false
	var stays error // why the removal failed
	if held, _ := s.podImports.Load(pod.ID); rollbackOnErr && leave == nil && held == turn {
		dctx, cancel := context.WithTimeout(context.Background(), importRollbackLimit)
		// Asked before the bots end, and again after the wait for the Pod.
		if may == nil || may(dctx) == nil {
			stays = s.deletePodAndResources(dctx, pod, may)
			removed = stays == nil
		}
		cancel()
		// What is told from here on can be younger than the check above: access can have been
		// lost since, also during a removal that failed, whose error is the Pod's too. A Pod
		// that is gone has nobody to ask about, and nothing of the removal is told then.
		if leave != nil || stays != nil && !s.podGone(pod.ID) {
			readers = s.importReaders(pod.ID, pod.OwnerUserID, user)
		}
		if removed {
			archive.stored, archive.bots = nil, nil
			// Who else may read the texts cannot be told any more, but whose Pod it
			// was never changes.
			if a := readers[pod.OwnerUserID]; a.unknown {
				readers[pod.OwnerUserID] = textAccess{may: true}
			}
		}
	}
	kept := archive.kept()
	if rollbackOnErr && leave != nil {
		why := "who began the restore may not do that any more"
		if !errors.As(leave, new(*accessLostError)) {
			why = "whether who began the restore may still do that could not be checked: " + leave.Error()
		}
		kept = " (The Pod was not removed: " + why + ".)" + kept
	} else if stays != nil {
		kept = " (The Pod could not be removed: " + stays.Error() + ".)" + kept
	}
	if (stays != nil || errors.Is(err, model.ErrPodDeleted)) && s.podGone(pod.ID) {
		kept = ""
	}
	status, msg := http.StatusInternalServerError, err.Error()+kept
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, model.ErrPodDeleted):
		status = http.StatusConflict
	case errors.As(err, &lost): // for the owner: who began it is not told this
		status, msg = lost.status, "Who began the restore does not own the Pod any more, or their account was disabled, so it was stopped."+kept
	case errors.Is(err, model.ErrPodLocked):
		status, msg = http.StatusLocked, "The Pod was locked while the backup was being restored."+kept
	case errors.Is(err, model.ErrUserQuotaExceeded):
		status, msg = http.StatusTooManyRequests, "The quota of the Pod's owner does not let this Pod run now, so the backup was not restored: "+msg
	case errors.As(err, &mbe):
		status, msg = http.StatusRequestEntityTooLarge, "workspace archive exceeds 2 GiB limit"+kept
	case !up.complete() && r.Context().Err() != nil:
		msg = "The connection was lost before all of the backup was uploaded." + kept
	case errors.Is(err, model.ErrInvalidArchive) || archive.invalid != nil:
		status = http.StatusBadRequest
	}
	switch {
	case status != http.StatusConflict && status != http.StatusLocked && status != http.StatusTooManyRequests && archive.deadline.IsZero() && errors.Is(context.Cause(up.ctx), errImportStage):
		status, msg = http.StatusInternalServerError, "The restore took too long and was stopped: "+errImportStage.Error()+"."+kept
	case status != http.StatusInternalServerError && archive.invalid == nil, !up.complete():
	case errors.Is(err, context.Canceled): // not the client
		msg = "The Pod was reset, or its settings were changed, while the backup was being restored." + kept
	case err == context.DeadlineExceeded:
		msg = "The restore took too long and was stopped." + kept
	case errors.Is(err, context.DeadlineExceeded):
		msg = "The restore took too long and was stopped: " + msg
	}
	archive.ended(r.Context(), pod, status, model.PodImportPayload{Removed: removed, Error: msg}, readers)
	if a := readers[user]; !a.may {
		msg = a.hidden()
	}
	writeError(w, status, msg)
}

// importRollbackLimit bounds the removal of the Pod of an import that failed.
const importRollbackLimit = 5 * time.Minute

// importTurnLimit is how long an import whose client is gone keeps others out of
// its Pod at most: longer than its own deadline and the rollback take.
var importTurnLimit = 80 * time.Minute

func (s *Server) podGone(podID string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.deps.Store.GetPod(ctx, podID)
	return isNotFoundError(err)
}

// podImportResponse is the answer to an import that worked.
type podImportResponse struct {
	PodID          string   `json:"pod_id"`
	Restored       bool     `json:"restored"`
	RestoredBots   []string `json:"restored_bots"`
	DiscoveredBots []string `json:"discovered_bots"`
	Warnings       []string `json:"warnings,omitempty"`
}

// importPodArchive is the import itself. What follows the reading of the archive's
// manifest has one deadline, archive.deadline, and does not end with uctx.
func (s *Server) importPodArchive(uctx context.Context, pod model.Pod, body io.Reader, archive *podArchiveImport) (resp podImportResponse, err error) {
	err = s.deps.Sandbox.ImportWorkspace7z(uctx, pod, body, archive.beforeExtract)
	var noPackages *model.ImportPackagesError
	if err != nil && !errors.As(err, &noPackages) {
		return resp, err
	}
	// The files are there: a client that gave up waiting must not cost the rest.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(uctx), archive.deadline)
	defer cancel()
	// From here on with the archive's firewall, env and packages: an older copy of
	// the Pod would bring the container back to what it was.
	if pod, err = s.deps.Store.GetPod(ctx, pod.ID); err != nil {
		return resp, err
	}
	importWarnings, err := archive.afterExtract(ctx, pod)
	if err != nil {
		return resp, err
	}
	if noPackages != nil {
		importWarnings = append(importWarnings, fmt.Sprintf("The image with the Pod's extra packages (%s) could not be built, so the restored startup files did not run. The files are restored; the next start of the Pod tries again, and the Pod cannot be used until that works. The error was: %v", strings.Join(pod.ExtraPackages, ", "), noPackages.Cause))
	}

	// Restore the rest of the embedded Pod archive manifest (bots, config, chat
	// history, blobs, media). beforeExtract refused a malformed one.
	preRestorePod := pod
	manifestRestored := false
	restoredBots := []string{}
	if archive.manifest != nil {
		restored, warns, rerr := s.restorePodArchive(ctx, pod, *archive.manifest, archive.stillOwner)
		if rerr != nil {
			archive.invalid, archive.bots = rerr, restored
			return resp, rerr
		}
		manifestRestored = true
		restoredBots = restored
		importWarnings = append(importWarnings, warns...)
		if refreshed, gerr := s.deps.Store.GetPod(ctx, pod.ID); gerr == nil {
			pod = refreshed
		}
	}

	restoredSet := map[string]bool{}
	for _, n := range restoredBots {
		restoredSet[n] = true
	}

	// Re-discover restored /workspace/bots/<name> directories as bot records
	// using the already-running extraction container before resetting it below.
	// Without the packages there is none, and listing them would start the Pod.
	discoveredBots := []string{}
	var entries []model.WorkspaceEntry
	if noPackages == nil {
		entries, err = s.deps.Sandbox.ListWorkspaceDir(ctx, preRestorePod, "/workspace/bots")
	}
	if err == nil && len(entries) > 0 {
		existingBots, berr := s.deps.Store.ListBotsByPod(ctx, pod.ID)
		existingNames := map[string]bool{}
		if berr == nil {
			for _, b := range existingBots {
				existingNames[b.Name] = true
			}
		}
		for _, ent := range entries {
			if !ent.IsDir || !isValidRestoredBotSlug(ent.Name) || existingNames[ent.Name] || restoredSet[ent.Name] {
				continue
			}
			if _, cerr := s.deps.Store.CreateBot(ctx, model.Bot{
				ID:            uuid.NewString(),
				PodID:         pod.ID,
				Name:          ent.Name,
				DisplayName:   ent.Name,
				Model:         "",
				ContextWindow: 0, // inherit from resolved model / server default
				DefaultCwd:    "/workspace",
				State:         model.BotStateSleeping,
			}); cerr != nil {
				continue // ignore non-fatal duplicate errors
			}
			discoveredBots = append(discoveredBots, ent.Name)
		}
	}

	// The container has the archive's firewall, env and packages (beforeExtract).
	// If the manifest set resource limits, the next boot makes one that has them.
	if manifestRestored && podContainerRuntimeChanged(preRestorePod, pod) {
		s.tryResetPodVM(ctx, pod, "after an archive was restored")
	}
	if ctx.Err() != nil {
		importWarnings = append(importWarnings, "The restore took too long and was stopped before its end: the files are restored, but some bots or chats of the backup may be missing.")
	}

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	if !s.podGone(pod.ID) {
		s.publishPodVMStatus(ctx, pod)
		s.publishWorkspaceChanged(pod, nil, "import")
	}
	return podImportResponse{PodID: pod.ID, Restored: true, RestoredBots: restoredBots, DiscoveredBots: discoveredBots, Warnings: importWarnings}, nil
}

// maxWorkspaceFileUploadBytes bounds a single streamed /workspace file upload
// to 512 MiB.
const maxWorkspaceFileUploadBytes = 512 << 20

// handleUploadWorkspaceFile streams a single raw request body into a Pod's
// /workspace at the path given by the ?path= query parameter.
func (s *Server) handleUploadWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}

	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if rawPath == "" || !strings.HasPrefix(rawPath, "/workspace/") || strings.Contains(rawPath, "\x00") {
		writeError(w, http.StatusBadRequest, "path must start with /workspace/ and contain no NUL bytes")
		return
	}
	cleanPath := filepath.Clean(rawPath)
	if !strings.HasPrefix(cleanPath, "/workspace/") ||
		cleanPath == "/workspace/.ratchet" ||
		strings.HasPrefix(cleanPath, "/workspace/.ratchet/") {
		writeError(w, http.StatusBadRequest, "path must stay inside /workspace")
		return
	}

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}

	body := http.MaxBytesReader(w, r.Body, maxWorkspaceFileUploadBytes)
	written, err := s.deps.Sandbox.WriteWorkspaceFile(r.Context(), pod, cleanPath, body)
	if err != nil {
		if errors.Is(err, model.ErrPodLocked) {
			s.writeOperationError(w, r, "sandbox", err)
			return
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "file exceeds maximum 512 MiB upload size")
			return
		}
		low := strings.ToLower(err.Error())
		if errors.Is(err, model.ErrPathIsDirectory) || strings.Contains(low, "escapes /workspace") || strings.Contains(low, "invalid destination") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeOperationError(w, r, "sandbox", err)
		return
	}

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	s.publishPodVMStatus(r.Context(), pod)
	s.publishWorkspaceChanged(pod, []string{cleanPath}, "upload")

	writeJSON(w, http.StatusOK, map[string]any{
		"path": cleanPath,
		"name": filepath.Base(cleanPath),
		"size": written,
	})
}

func (s *Server) handleUploadMedia(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	var req model.UploadMediaRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid upload media request")
		return
	}
	ext, raw, err := decodeDataURL(req.DataURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(raw) > 10<<20 {
		writeError(w, http.StatusBadRequest, "image exceeds 10 MiB")
		return
	}
	savedName := uuid.NewString()[:8] + "-" + sanitizeStem(req.Filename) + "." + ext
	dataDir := s.deps.Cfg.DataDir
	if dataDir == "" {
		dataDir = os.TempDir()
	}
	dir := filepath.Join(dataDir, "media", pod.ID)

	var dataToWrite []byte = raw
	dirMode := os.FileMode(0o755)
	fileMode := os.FileMode(0o644)
	if pod.Encrypted {
		if s.deps.Vault == nil {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		dek, ok := s.deps.Vault.PeekPodDEK(pod.ID)
		if !ok || len(dek) != 32 {
			vault.ZeroBytes(dek)
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		sealed, err := vault.SealPodBytes(dek, pod.ID, "media:"+savedName, raw)
		vault.ZeroBytes(dek)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		dataToWrite = sealed
		dirMode = 0o700
		fileMode = 0o600
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.WriteFile(filepath.Join(dir, savedName), dataToWrite, fileMode); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.deps.Sandbox != nil {
		dest := "/workspace/uploads/" + savedName
		if active, werr := s.deps.Sandbox.WriteFileBytesIfActive(r.Context(), pod, dest, raw); active && werr == nil {
			s.publishWorkspaceChanged(pod, []string{dest}, "upload_media")
		}
	}
	url := "/api/pods/" + pod.ID + "/media/" + savedName
	writeJSON(w, http.StatusCreated, model.UploadMediaResponse{
		Filename:      savedName,
		URL:           url,
		WorkspacePath: "/workspace/uploads/" + savedName,
		Markdown:      "![sketch](" + url + ")",
	})
}

func (s *Server) handleGetMedia(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	filename := r.PathValue("filename")
	if filename == "" || strings.ContainsAny(filename, `/\`) || strings.Contains(filename, "..") {
		writeError(w, http.StatusBadRequest, "invalid filename")
		return
	}
	dataDir := s.deps.Cfg.DataDir
	if dataDir == "" {
		dataDir = os.TempDir()
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "media", pod.ID, filename))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "media not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ct, isImage := mediaMIME(filename)
	if pod.Encrypted {
		if s.isPodLocked(pod) {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		if s.deps.Vault == nil {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		dek, ok := s.deps.Vault.PeekPodDEK(pod.ID)
		if !ok || len(dek) != 32 {
			vault.ZeroBytes(dek)
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		dec, err := vault.OpenPodBytes(dek, pod.ID, "media:"+filename, data)
		vault.ZeroBytes(dek)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		data = dec
		w.Header().Set("Cache-Control", "private, no-store")
	} else {
		w.Header().Set("Cache-Control", "private, max-age=86400")
	}
	setPodBytesHeaders(w.Header(), ct)
	if !isImage {
		w.Header().Set("Content-Disposition", formatContentDisposition("attachment", filename))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// mediaMIME maps a filename extension to a safe MIME type and reports whether
// it is an image (rather than a generic downloadable binary).
// formatContentDisposition builds a safe Content-Disposition header value for
// the given disposition and filename. It falls back to a manually quoted ASCII
// filename when mime.FormatMediaType rejects it (e.g. control characters).
func formatContentDisposition(disposition, filename string) string {
	filename = filepath.Base(filename)
	if filename == "" || filename == "." || filename == "/" {
		filename = "download"
	}
	if cd := mime.FormatMediaType(disposition, map[string]string{"filename": filename}); cd != "" {
		return cd
	}
	var b strings.Builder
	for _, r := range filename {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	safeASCII := b.String()
	if safeASCII == "" {
		safeASCII = "download"
	}
	return fmt.Sprintf("%s; filename=%q", disposition, safeASCII)
}

func mediaMIME(name string) (string, bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	case ".svg":
		return "image/svg+xml", true
	case ".bmp":
		return "image/bmp", true
	case ".ico":
		return "image/x-icon", true
	case ".avif":
		return "image/avif", true
	default:
		return "application/octet-stream", false
	}
}

// videoMIME maps recognized video extensions (case-insensitive) to their MIME
// type for <video> previews.
func videoMIME(name string) (string, bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".m4v":
		return "video/mp4", true
	case ".webm":
		return "video/webm", true
	case ".mov":
		return "video/quicktime", true
	case ".ogv":
		return "video/ogg", true
	case ".mkv":
		return "video/x-matroska", true
	default:
		return "", false
	}
}

// servedFileMIME returns the Content-Type for a /workspace file served by
// /files and whether it may be rendered inline (images and videos). Everything
// else (HTML, JS, text, unknown) is application/octet-stream + attachment so
// workspace files can never execute same-origin scripts.
func servedFileMIME(name string) (string, bool) {
	if ct, ok := mediaMIME(name); ok {
		return ct, true
	}
	if ct, ok := videoMIME(name); ok {
		return ct, true
	}
	return "application/octet-stream", false
}

// isMarkdownExt reports whether name has a Markdown file extension.
func isMarkdownExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".markdown", ".mdx":
		return true
	default:
		return false
	}
}

// decodeDataURL parses data:image/<ext>;base64,<payload> into its normalized
// extension and raw decoded bytes.
func decodeDataURL(dataURL string) (string, []byte, error) {
	const prefix = "data:image/"
	if !strings.HasPrefix(dataURL, prefix) {
		return "", nil, fmt.Errorf("data_url must be a data:image/... base64 URL")
	}
	rest := strings.TrimPrefix(dataURL, prefix)
	semi := strings.IndexByte(rest, ';')
	if semi < 0 {
		return "", nil, fmt.Errorf("data_url missing ;base64")
	}
	extPart := rest[:semi]
	meta := rest[semi+1:]
	if !strings.HasPrefix(meta, "base64,") {
		return "", nil, fmt.Errorf("data_url must be base64-encoded")
	}
	b64 := strings.TrimPrefix(meta, "base64,")

	var ext string
	switch extPart {
	case "png":
		ext = "png"
	case "jpeg":
		ext = "jpeg"
	case "jpg":
		ext = "jpg"
	case "gif":
		ext = "gif"
	case "webp":
		ext = "webp"
	case "svg+xml":
		ext = "svg"
	default:
		return "", nil, fmt.Errorf("unsupported image type %q", extPart)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", nil, fmt.Errorf("invalid base64 payload: %w", err)
	}
	return ext, raw, nil
}

// sanitizeStem reduces a user-supplied filename to a safe alphanumeric stem.
func sanitizeStem(name string) string {
	base := filepath.Base(name)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	stem := strings.Trim(b.String(), "-_")
	if stem == "" {
		stem = "image"
	}
	return stem
}

func (s *Server) handleStopBot(w http.ResponseWriter, r *http.Request) {
	// Tasks are intentionally NOT special-cased here: StopBot cancels the
	// in-flight turn (LLM stream / tool call) keyed by botID and restores the
	// sleeping state without touching task_status, so stopping an active turn on
	// a task is safe and never corrupts task state. A task with no active turn
	// simply reports stopped=false.
	stopped := false
	if s.deps.Actor != nil {
		stopped = s.deps.Actor.StopBot(r.PathValue("botID"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped})
}

func (s *Server) handleResumeHops(w http.ResponseWriter, r *http.Request) {
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if !s.requireBotLLMReady(w, r, pod, bot, true) {
		return
	}
	n, err := s.deps.Actor.ResumeBotHops(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resumed": n})
}

func (s *Server) handleCompactBot(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if !s.requireBotLLMReady(w, r, pod, bot, true) {
		return
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	cp, err := s.deps.Actor.CompactBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		log.Printf("ratchet [ERROR] compact (%s/%s): %v", pod.Slug, bot.Name, err)
		switch {
		case errors.Is(err, model.ErrGrantBudgetExceeded):
			s.writeGrantBudgetExceededError(w, r, r.PathValue("botID"), err)
		case errors.Is(err, model.ErrPodLocked):
			s.writeStoreError(w, err)
		case errors.Is(err, model.ErrNoLLMConfigured):
			writeError(w, http.StatusConflict, "no working LLM model configured — set one up in Account → Models")
		case errors.Is(err, model.ErrBotModelUnavailable):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, secrets.ErrKeyUnavailable) || errors.Is(err, secrets.ErrDecryptFailed):
			writeError(w, http.StatusInternalServerError, "server secrets key unavailable — contact administrator")
		case errors.Is(err, llm.ErrSSRFBlocked):
			writeError(w, http.StatusBadRequest, "LLM endpoint blocked by server policy")
		case strings.Contains(err.Error(), "compaction: LLM summary:") || strings.Contains(err.Error(), "compaction: resolve LLM model:") || strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), "https://"):
			writeError(w, http.StatusBadGateway, "compaction failed: LLM provider request failed (check server logs for details)")
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	list, err := s.deps.Store.ListSchedulesByBot(r.Context(), r.PathValue("botID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]model.ScheduleListItem, 0, len(list))
	for _, sc := range list {
		item := model.ScheduleListItem{Schedule: sc, BotKind: bot.Kind}
		if bot.IsTask() {
			item.ParentBotID = bot.ParentBotID
			item.TaskTitle = bot.TaskTitle
			item.TaskSeq = bot.TaskSeq
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCancelSchedule(w http.ResponseWriter, r *http.Request) {
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if err := s.deps.Store.CancelSchedule(r.Context(), r.PathValue("scheduleID"), r.PathValue("botID")); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishBot(r.Context(), "bot_updated", bot)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListPodWebhooks(w http.ResponseWriter, r *http.Request) {
	hooks, err := s.deps.Store.ListWebhooksByPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	for i := range hooks {
		hooks[i].SecretValue = ""
	}
	if hooks == nil {
		hooks = []model.Webhook{}
	}
	writeJSON(w, http.StatusOK, hooks)
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted {
		writeError(w, http.StatusForbidden, "encrypted pods do not allow incoming webhooks")
		return
	}
	var req model.Webhook
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bot, err := s.deps.Store.GetBot(r.Context(), req.TargetBotID)
	if err != nil || bot.PodID != pod.ID {
		writeError(w, http.StatusBadRequest, "target_bot_id must belong to this pod")
		return
	}
	if bot.IsTask() {
		writeError(w, http.StatusBadRequest, "webhook target cannot be a task")
		return
	}
	req.ID = ""
	req.PodID = pod.ID
	if req.SecretMode == "" {
		req.SecretMode = "bearer"
	}
	created, err := s.deps.Store.CreateWebhook(r.Context(), req)
	if errors.Is(err, secrets.ErrKeyUnavailable) {
		s.writeStoreError(w, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.publishWebhooksChanged(pod.ID)
	created.SecretValue = ""
	writeJSON(w, http.StatusCreated, created)
}

// publishWebhooksChanged tells the windows that show the Pod's webhooks to read them again.
func (s *Server) publishWebhooksChanged(podID string) {
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "webhooks_changed", PodID: podID, Payload: map[string]string{"pod_id": podID}})
	}
}

func (s *Server) handleUpdateWebhook(w http.ResponseWriter, r *http.Request) {
	existing, err := s.deps.Store.GetWebhook(r.Context(), r.PathValue("webhookID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), existing.PodID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted {
		writeError(w, http.StatusForbidden, "encrypted pods do not allow incoming webhooks")
		return
	}
	var req struct {
		Slug           string  `json:"slug"`
		TargetBotID    string  `json:"target_bot_id"`
		SecretMode     string  `json:"secret_mode"`
		SecretValue    string  `json:"secret_value"`
		PromptTemplate *string `json:"prompt_template"`
		Enabled        *bool   `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// What is as it was found is not named, as in botChange.
	var change model.WebhookChange
	if strings.TrimSpace(req.Slug) != "" {
		named(&change.Slug, existing.Slug, req.Slug)
	}
	if strings.TrimSpace(req.TargetBotID) != "" {
		bot, err := s.deps.Store.GetBot(r.Context(), req.TargetBotID)
		if err != nil || bot.PodID != existing.PodID {
			writeError(w, http.StatusBadRequest, "target_bot_id must belong to this pod")
			return
		}
		if bot.IsTask() {
			writeError(w, http.StatusBadRequest, "webhook target cannot be a task")
			return
		}
		named(&change.TargetBotID, existing.TargetBotID, req.TargetBotID)
	}
	if strings.TrimSpace(req.SecretMode) != "" {
		named(&change.SecretMode, existing.SecretMode, req.SecretMode)
	}
	if strings.TrimSpace(req.SecretValue) != "" {
		change.SecretValue = &req.SecretValue
	}
	if req.PromptTemplate != nil {
		named(&change.PromptTemplate, existing.PromptTemplate, *req.PromptTemplate)
	}
	if req.Enabled != nil {
		named(&change.Enabled, existing.Enabled, *req.Enabled)
	}

	_, updated, err := s.deps.Store.EditWebhook(r.Context(), existing.ID, func(cur model.Webhook) (model.WebhookChange, error) {
		// Who knows a secret may reach the target that it was given for, and no other.
		type access struct{ target, mode, secret string }
		return change, checkTogether(access{existing.TargetBotID, existing.SecretMode, existing.SecretValue}, access{cur.TargetBotID, cur.SecretMode, cur.SecretValue}, func(a *access) bool {
			setIfGiven(&a.target, change.TargetBotID)
			setIfGiven(&a.mode, change.SecretMode)
			setIfGiven(&a.secret, change.SecretValue)
			return true
		})
	})
	switch {
	case errors.Is(err, errChangedMeanwhile):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, model.ErrNotFound), errors.Is(err, secrets.ErrKeyUnavailable):
		s.writeStoreError(w, err)
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.publishWebhooksChanged(updated.PodID)
	updated.SecretValue = ""
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	wh, err := s.deps.Store.GetWebhook(r.Context(), r.PathValue("webhookID"))
	if err == nil {
		err = s.deps.Store.DeleteWebhook(r.Context(), wh.ID)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishWebhooksChanged(wh.PodID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWebhookIngress(w http.ResponseWriter, r *http.Request) {
	if ip := s.clientIP(r); !s.webhookRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many webhook deliveries; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	wh, err := s.deps.Store.GetWebhookBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), wh.PodID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted {
		writeError(w, http.StatusForbidden, "encrypted pods do not allow incoming webhooks")
		return
	}
	target, err := s.deps.Store.GetBot(r.Context(), wh.TargetBotID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if target.Archived {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read webhook body")
		return
	}
	if s.deps.VerifyWebhook != nil {
		if err := s.deps.VerifyWebhook(wh, r.Header, body); err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
	}
	// Gate strictly AFTER VerifyWebhook so unauthenticated callers cannot probe
	// whether the pod owner has configured an LLM model.
	if !s.requireBotLLMReady(w, r, pod, target, false) {
		return
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	headers := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "x-ratchet-token" || lk == "x-hub-signature-256" || lk == "cookie" {
			continue
		}
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	requestID := model.FormatWebhookRequestID(wh, extractWebhookDeliveryID(r.Header))
	mb, err := s.deps.Actor.DeliverWebhook(r.Context(), wh, headers, string(body), requestID)
	if errors.Is(err, model.ErrBotArchived) {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted":     true,
		"event_id":     mb.ID,
		"deduplicated": mb.Deduplicated,
	})
}

// extractWebhookDeliveryID extracts a bounded delivery / idempotency identifier
// from inbound HTTP headers following model.WebhookDeliveryHeaders priority.
func extractWebhookDeliveryID(h http.Header) string {
	if len(h) == 0 {
		return ""
	}
	for _, candidate := range model.WebhookDeliveryHeaders {
		for _, raw := range h.Values(candidate) {
			if id := model.BoundWebhookDeliveryID(raw); id != "" {
				return id
			}
		}
		bestKey := ""
		bestVal := ""
		for k, vals := range h {
			if !strings.EqualFold(k, candidate) {
				continue
			}
			for _, raw := range vals {
				if id := model.BoundWebhookDeliveryID(raw); id != "" {
					if bestKey == "" || k < bestKey {
						bestKey = k
						bestVal = id
					}
					break
				}
			}
		}
		if bestVal != "" {
			return bestVal
		}
	}
	return ""
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	if s.deps.Skills == nil {
		writeJSON(w, http.StatusOK, model.SkillsListResponse{
			Skills:  []model.SkillMeta{},
			Sources: []model.SkillSource{},
		})
		return
	}
	podID := strings.TrimSpace(r.URL.Query().Get("pod_id"))
	botID := strings.TrimSpace(r.URL.Query().Get("bot_id"))

	var podPtr *model.Pod
	var botPtr *model.Bot
	if botID != "" {
		b, p, _, ok := s.requireBotAccess(w, r, botID, model.PodRoleViewer)
		if !ok {
			return
		}
		botPtr = &b
		podPtr = &p
		podID = p.ID
	} else if podID != "" {
		p, _, ok := s.requirePodAccess(w, r, podID, model.PodRoleViewer)
		if !ok {
			return
		}
		podPtr = &p
	}

	skills, err := s.deps.Skills.ListAll(r.Context(), podPtr, botPtr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if skills == nil {
		skills = []model.SkillMeta{}
	}
	scope := ""
	if podID == "" {
		scope = "global"
	}
	sources, err := s.deps.Store.ListSkillSources(r.Context(), scope, podID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if sources == nil {
		sources = []model.SkillSource{}
	}
	writeJSON(w, http.StatusOK, model.SkillsListResponse{
		Skills:  skills,
		Sources: sources,
	})
}

func (s *Server) handleInstallSkill(w http.ResponseWriter, r *http.Request) {
	var req model.InstallSkillRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Scope == "" {
		req.Scope = "global"
	}
	var podPtr *model.Pod
	if req.Scope == "pod" {
		p, _, ok := s.requirePodAccess(w, r, req.PodID, model.PodRoleEditor)
		if !ok {
			return
		}
		podPtr = &p
	} else {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
	}
	if s.deps.Skills == nil {
		writeError(w, http.StatusServiceUnavailable, "skills manager unavailable")
		return
	}
	src, err := s.deps.Skills.InstallFromGit(r.Context(), req, podPtr)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if podPtr != nil {
		paths := []string(nil)
		if strings.HasPrefix(src.LocalPath, "/workspace/") {
			paths = []string{src.LocalPath}
		}
		s.publishWorkspaceChanged(*podPtr, paths, "skill_install")
	}
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleUpdateSkillSource(w http.ResponseWriter, r *http.Request) {
	if s.deps.Skills == nil {
		writeError(w, http.StatusServiceUnavailable, "skills manager unavailable")
		return
	}
	sourceID := r.PathValue("sourceID")
	existing, err := s.deps.Store.GetSkillSource(r.Context(), sourceID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var podPtr *model.Pod
	if existing.Scope == "pod" {
		p, _, ok := s.requirePodAccess(w, r, existing.PodID, model.PodRoleEditor)
		if !ok {
			return
		}
		podPtr = &p
	} else if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	src, err := s.deps.Skills.UpdateSource(r.Context(), sourceID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if podPtr != nil {
		paths := []string(nil)
		if strings.HasPrefix(src.LocalPath, "/workspace/") {
			paths = []string{src.LocalPath}
		}
		s.publishWorkspaceChanged(*podPtr, paths, "skill_update")
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleDeleteSkillSource(w http.ResponseWriter, r *http.Request) {
	if s.deps.Skills == nil {
		writeError(w, http.StatusServiceUnavailable, "skills manager unavailable")
		return
	}
	sourceID := r.PathValue("sourceID")
	existing, err := s.deps.Store.GetSkillSource(r.Context(), sourceID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var podPtr *model.Pod
	if existing.Scope == "pod" {
		p, _, ok := s.requirePodAccess(w, r, existing.PodID, model.PodRoleEditor)
		if !ok {
			return
		}
		podPtr = &p
	} else if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if err := s.deps.Skills.RemoveSource(r.Context(), sourceID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if podPtr != nil {
		paths := []string(nil)
		if strings.HasPrefix(existing.LocalPath, "/workspace/") {
			paths = []string{existing.LocalPath}
		}
		s.publishWorkspaceChanged(*podPtr, paths, "skill_delete")
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// isNotFoundError reports whether err says, by its type, that the thing asked
// for does not exist: sql.ErrNoRows or model.ErrNotFound (which store.ErrNotFound
// and model.ErrWorkspaceNotFound wrap). A message that merely says "not found"
// (an image missing while a Pod boots, "command not found") is not one.
func isNotFoundError(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, model.ErrNotFound)
}

// conflictStatus is http.StatusConflict for an error that refuses a Pod
// resource labelled for another Ratchet instance (sandbox.ErrForeignInstance,
// backlog #139) or a Pod that is being deleted, else def: the user is told what
// is in the way, and it is not logged as a server fault.
func conflictStatus(err error, def int) int {
	if errors.Is(err, sandbox.ErrForeignInstance) || errors.Is(err, model.ErrPodDeleted) {
		return http.StatusConflict
	}
	return def
}

// writeGoneMeanwhile answers a write that lost the race against a delete or a Pod
// reset (store.IsForeignKeyViolation).
func writeGoneMeanwhile(w http.ResponseWriter, err error) {
	log.Printf("ratchet [WARN] store: a write refers to something that is gone: %v", err)
	writeError(w, http.StatusConflict, "what this belongs to was deleted, or its Pod was reset, in the meantime")
}

// writeStoreError answers a failed call of the store. A read or write that ended because
// its request did is no fault, and is not logged.
func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	s.writeFailure(w, err, "", "store", "Database error", errors.Is(err, context.Canceled))
}

// writeOperationError is writeStoreError, with the same answer, for a call that does more
// than use the store. The log names source ("sandbox", "actor", ...) as what failed, unless
// the error is known to be the store's. Not every one is: the store passes some on as they
// come, so a call of it that was cancelled, or ran out of time, inside such an operation is
// logged under source, if at all.
func (s *Server) writeOperationError(w http.ResponseWriter, r *http.Request, source string, err error) {
	s.writeOperationFailure(w, r, "", source, err)
}

// writeOperationFailure is writeOperationError, with before in front of the answer's text.
func (s *Server) writeOperationFailure(w http.ResponseWriter, r *http.Request, before, source string, err error) {
	message := "Operation failed"
	if store.IsStoreError(err) {
		source, message = "store", "Database error"
	}
	// The engine's errors often have the reason only as text.
	left := errors.Is(r.Context().Err(), context.Canceled) &&
		(errors.Is(err, context.Canceled) || strings.Contains(err.Error(), context.Canceled.Error()))
	s.writeFailure(w, err, before, source, message, left)
}

// writeFailure answers err by what it is. One that is nothing known, and so a server fault,
// is logged under source and message unless quiet. The answer, not the log, has before in
// front of the text.
func (s *Server) writeFailure(w http.ResponseWriter, err error, before, source, message string, quiet bool) {
	if errors.Is(err, sandbox.ErrForeignInstance) {
		writeError(w, http.StatusConflict, before+err.Error())
		return
	}
	if errors.Is(err, model.ErrPodLocked) {
		writeError(w, http.StatusLocked, before+"Pod workspace is locked — unlock it with your hardware security key or offline recovery key.")
		return
	}
	if errors.Is(err, model.ErrEncryptedPodsUnavailable) {
		writeError(w, http.StatusConflict, before+err.Error())
		return
	}
	if errors.Is(err, secrets.ErrKeyUnavailable) {
		writeError(w, http.StatusInternalServerError, before+"server secrets key unavailable — contact administrator")
		return
	}
	if errors.Is(err, model.ErrUserQuotaExceeded) {
		writeError(w, http.StatusTooManyRequests, before+err.Error())
		return
	}
	if errors.Is(err, model.ErrBotArchived) {
		writeError(w, http.StatusConflict, before+msgBotArchived)
		return
	}
	if errors.Is(err, model.ErrBotEnding) || errors.Is(err, model.ErrPodDeleted) || errors.Is(err, model.ErrPodSlugFixed) {
		writeError(w, http.StatusConflict, before+err.Error())
		return
	}
	if errors.Is(err, model.ErrPodImageNotApproved) {
		writeError(w, http.StatusConflict, before+msgSandboxImageAwaiting)
		return
	}
	if store.IsForeignKeyViolation(err) {
		writeGoneMeanwhile(w, err)
		return
	}
	msg := err.Error()
	if isNotFoundError(err) {
		writeError(w, http.StatusNotFound, before+msg)
		return
	}
	if !strings.HasPrefix(msg, "store:") {
		if quiet {
			// nobody is there to answer, and nothing is wrong
		} else if s.deps.Logs != nil {
			s.deps.Logs.Record(model.LogEntry{
				Level:   "error",
				Source:  source,
				Message: message,
				Details: msg,
			})
		} else {
			log.Printf("ratchet [ERROR] %s: %s", source, msg)
		}
		writeError(w, http.StatusInternalServerError, before+msg)
		return
	}
	writeError(w, http.StatusBadRequest, before+msg)
}

// removePodDiskDirs deletes <BlobsDir>/<podID> and <DataDir>/media/<podID> for
// a deleted Pod, guarded by a clean path-segment check and non-empty parents.
func (s *Server) removePodDiskDirs(podID string) {
	if podID == "" || podID == "." || podID == ".." || strings.Contains(podID, "..") || strings.ContainsAny(podID, `/\`) {
		return
	}
	var dirs []string
	if s.deps.Cfg.BlobsDir != "" {
		dirs = append(dirs, filepath.Join(s.deps.Cfg.BlobsDir, podID))
	}
	if s.deps.Cfg.DataDir != "" {
		dirs = append(dirs, filepath.Join(s.deps.Cfg.DataDir, "media", podID))
	}
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
}

// migrateUnlockedPodData re-encrypts any legacy plaintext rows and files for an
// encrypted Pod immediately after it is unlocked.
func (s *Server) migrateUnlockedPodData(ctx context.Context, pod model.Pod) error {
	if !pod.Encrypted {
		return nil
	}
	if err := s.deps.Store.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		return err
	}
	if s.deps.Vault == nil {
		return nil
	}
	dek, ok := s.deps.Vault.PeekPodDEK(pod.ID)
	if !ok || len(dek) != 32 {
		vault.ZeroBytes(dek)
		return model.ErrPodLocked
	}
	defer vault.ZeroBytes(dek)
	if err := s.migratePodBlobFiles(pod.ID, dek); err != nil {
		return err
	}
	if err := s.migratePodMediaFiles(pod.ID, dek); err != nil {
		return err
	}
	return nil
}

func (s *Server) migratePodBlobFiles(podID string, dek []byte) error {
	if s.deps.Cfg.BlobsDir == "" {
		return nil
	}
	dir := filepath.Join(s.deps.Cfg.BlobsDir, podID)
	return s.migrateDirFilesEncrypted(dir, podID, dek, func(name string) string {
		return "blob:" + strings.TrimSuffix(name, ".txt")
	})
}

func (s *Server) migratePodMediaFiles(podID string, dek []byte) error {
	if s.deps.Cfg.DataDir == "" {
		return nil
	}
	dir := filepath.Join(s.deps.Cfg.DataDir, "media", podID)
	return s.migrateDirFilesEncrypted(dir, podID, dek, func(name string) string {
		return "media:" + name
	})
}

// migrateDirFilesEncrypted seals any legacy plaintext files in dir lacking the
// RPODENC magic, atomically (temp file + rename, mode 0600).
func (s *Server) migrateDirFilesEncrypted(dir, podID string, dek []byte, scope func(name string) string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if vault.IsEncryptedPodBytes(data) {
			continue
		}
		sealed, err := vault.SealPodBytes(dek, podID, scope(e.Name()), data)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(dir, ".migrate-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(sealed); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, path); err != nil {
			os.Remove(tmpName)
			return err
		}
	}
	return nil
}
