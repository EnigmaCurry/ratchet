package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/google/uuid"
)

// sshSandbox is the narrow slice of SandboxManager used by the SSH endpoints.
// *sandbox.SandboxManager and fakeSandbox both implement it; s.deps.Sandbox is
// type-asserted to it (same pattern as podTerminalManager).
type sshSandbox interface {
	EnsurePodRunning(ctx context.Context, pod model.Pod) (string, error)
	ServePodSSH(ctx context.Context, pod model.Pod, authorizedKeys []string) (*sandbox.SSHSession, error)
	ResetPodVM(ctx context.Context, pod model.Pod) error
}

// podSSHManager tracks active SSH WebSocket sessions keyed by pod and client so
// Pod lock, Pod reset, and client deletion can tear them down immediately.
type podSSHManager struct {
	mu       sync.Mutex
	byPod    map[string]map[string]context.CancelFunc // podID -> clientID -> cancel
	byClient map[string]map[string]context.CancelFunc // clientID -> podID -> cancel
}

func newPodSSHManager() *podSSHManager {
	return &podSSHManager{
		byPod:    map[string]map[string]context.CancelFunc{},
		byClient: map[string]map[string]context.CancelFunc{},
	}
}

func (m *podSSHManager) add(podID, clientID string, cancel context.CancelFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byPod[podID] == nil {
		m.byPod[podID] = map[string]context.CancelFunc{}
	}
	if m.byClient[clientID] == nil {
		m.byClient[clientID] = map[string]context.CancelFunc{}
	}
	m.byPod[podID][clientID] = cancel
	m.byClient[clientID][podID] = cancel
}

func (m *podSSHManager) remove(podID, clientID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cs := m.byPod[podID]; cs != nil {
		delete(cs, clientID)
		if len(cs) == 0 {
			delete(m.byPod, podID)
		}
	}
	if cs := m.byClient[clientID]; cs != nil {
		delete(cs, podID)
		if len(cs) == 0 {
			delete(m.byClient, clientID)
		}
	}
}

// ClosePod cancels every active SSH session for a Pod.
func (m *podSSHManager) ClosePod(podID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.byPod[podID]))
	for clientID, cancel := range m.byPod[podID] {
		cancels = append(cancels, cancel)
		if cs := m.byClient[clientID]; cs != nil {
			delete(cs, podID)
			if len(cs) == 0 {
				delete(m.byClient, clientID)
			}
		}
	}
	delete(m.byPod, podID)
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// CloseClient cancels every active SSH session for a paired workstation.
func (m *podSSHManager) CloseClient(clientID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.byClient[clientID]))
	for podID, cancel := range m.byClient[clientID] {
		cancels = append(cancels, cancel)
		if cs := m.byPod[podID]; cs != nil {
			delete(cs, clientID)
			if len(cs) == 0 {
				delete(m.byPod, podID)
			}
		}
	}
	delete(m.byClient, clientID)
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// ClosePodSSHSessions immediately tears down every active SSH WebSocket session
// for a Pod. It is invoked by the Vault auto-locker when a Pod's FIDO
// authentication window expires, and by handleLockPod/handleResetPodVM.
func (s *Server) ClosePodSSHSessions(podID string) {
	s.podSSH.ClosePod(podID)
}

// authenticateSSHClient validates an Authorization: Bearer <client_id>.<client_secret>
// header against the stored SHA-256 secret hash, updating last_used_at on
// success. It writes a 401 and returns false on failure.
func (s *Server) authenticateSSHClient(w http.ResponseWriter, r *http.Request) (*model.SSHClient, bool) {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		writeError(w, http.StatusUnauthorized, "missing ssh client credentials")
		return nil, false
	}
	cred := strings.TrimSpace(auth[len(prefix):])
	clientID, clientSecret, ok := strings.Cut(cred, ".")
	if !ok || clientID == "" || clientSecret == "" {
		writeError(w, http.StatusUnauthorized, "invalid ssh client credentials")
		return nil, false
	}
	client, err := s.deps.Store.GetSSHClient(r.Context(), clientID)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid ssh client credentials")
		return nil, false
	}
	if client.Status != model.SSHClientStatusActive {
		writeError(w, http.StatusUnauthorized, "ssh client is disabled")
		return nil, false
	}
	if subtle.ConstantTimeCompare([]byte(sha256Hex(clientSecret)), []byte(client.SecretHash)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid ssh client credentials")
		return nil, false
	}
	_ = s.deps.Store.TouchSSHClient(r.Context(), client.ID, time.Now().UTC())
	return &client, true
}

// sshKeyTypes are the OpenSSH public key types accepted by key enrollment.
var sshKeyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ssh-rsa":                            true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// validateOpenSSHPublicKey validates a single-line OpenSSH public key and
// returns its decoded key blob.
func validateOpenSSHPublicKey(raw string) ([]byte, error) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return nil, errors.New("public key is empty")
	}
	if strings.ContainsAny(line, "\r\n") {
		return nil, errors.New("public key must be a single line")
	}
	for _, r := range line {
		if r < 0x20 && r != '\t' {
			return nil, errors.New("public key contains control characters")
		}
		if r == 0x7f {
			return nil, errors.New("public key contains control characters")
		}
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return nil, errors.New("invalid OpenSSH public key (expected <type> <base64> [comment])")
	}
	keyType := fields[0]
	if !sshKeyTypes[keyType] {
		return nil, fmt.Errorf("unsupported SSH key type %q", keyType)
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, errors.New("invalid base64 key material")
	}
	if len(blob) < 4 {
		return nil, errors.New("malformed SSH key blob")
	}
	typeLen := int(binary.BigEndian.Uint32(blob[0:4]))
	if typeLen <= 0 || 4+typeLen > len(blob) {
		return nil, errors.New("malformed SSH key blob")
	}
	if string(blob[4:4+typeLen]) != keyType {
		return nil, errors.New("SSH key type does not match its key blob")
	}
	return blob, nil
}

// sshKeyFingerprint computes the OpenSSH SHA256 fingerprint: SHA256:<raw-b64(sha256(blob))>.
func sshKeyFingerprint(blob []byte) string {
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// handleSSHPairCode mints a 5-minute single-use workstation pair code.
func (s *Server) handleSSHPairCode(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	rawCode, err := generatePairCode()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generate pairing code: "+err.Error())
		return
	}
	now := time.Now().UTC()
	expiresAt := now.Add(5 * time.Minute)
	if _, err := s.deps.Store.CreateSSHPairCode(r.Context(), model.SSHPairCode{
		CodeHash:  sha256Hex(rawCode),
		UserID:    user,
		Label:     strings.TrimSpace(req.Label),
		ExpiresAt: expiresAt,
		CreatedAt: now,
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.SSHPairCodeResponse{
		Code:      rawCode,
		ExpiresAt: expiresAt.Format(time.RFC3339),
		ServerURL: s.originFromRequest(r),
	})
}

// handleListSSHClients returns the user's paired workstations (no secrets).
func (s *Server) handleListSSHClients(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	clients, err := s.deps.Store.ListSSHClientsByUser(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]model.SSHClientSummary, 0, len(clients))
	for _, c := range clients {
		out = append(out, model.SSHClientSummary{
			ID:         c.ID,
			Name:       c.Name,
			Status:     c.Status,
			LastUsedAt: c.LastUsedAt,
			CreatedAt:  c.CreatedAt,
			UpdatedAt:  c.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, model.SSHClientsResponse{Clients: out})
}

// handleDeleteSSHClient revokes a paired workstation and tears down its sessions.
func (s *Server) handleDeleteSSHClient(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	id := r.PathValue("id")
	client, err := s.deps.Store.GetSSHClient(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if client.UserID != user {
		writeError(w, http.StatusNotFound, "ssh client not found")
		return
	}
	if err := s.deps.Store.DeleteSSHClient(r.Context(), id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.podSSH.CloseClient(id)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// handleListSSHKeys returns the user's enrolled OpenSSH public keys.
func (s *Server) handleListSSHKeys(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	keys, err := s.deps.Store.ListSSHAuthorizedKeys(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if keys == nil {
		keys = []model.SSHAuthorizedKey{}
	}
	writeJSON(w, http.StatusOK, model.SSHKeysResponse{Keys: keys})
}

// handleCreateSSHKey enrolls a validated OpenSSH public key.
func (s *Server) handleCreateSSHKey(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	var req model.SSHEnrollKeyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "Key"
	}
	pub := strings.TrimSpace(req.PublicKey)
	blob, err := validateOpenSSHPublicKey(pub)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	fp := sshKeyFingerprint(blob)
	if _, err := s.deps.Store.GetSSHAuthorizedKeyByFingerprint(r.Context(), user, fp); err == nil {
		writeError(w, http.StatusConflict, "this SSH public key is already enrolled")
		return
	}
	created, err := s.deps.Store.CreateSSHAuthorizedKey(r.Context(), model.SSHAuthorizedKey{
		UserID:      user,
		Name:        name,
		PublicKey:   pub,
		Fingerprint: fp,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.SSHEnrollKeyResponse{Key: created})
}

// handleDeleteSSHKey deletes an enrolled OpenSSH public key.
func (s *Server) handleDeleteSSHKey(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	id := r.PathValue("id")
	key, err := s.deps.Store.GetSSHAuthorizedKey(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if key.UserID != user {
		writeError(w, http.StatusNotFound, "ssh key not found")
		return
	}
	if err := s.deps.Store.DeleteSSHAuthorizedKey(r.Context(), id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// handleSSHClientRegister exchanges a single-use pair code for a workstation
// credential, optionally enrolling the workstation's SSH public key.
func (s *Server) handleSSHClientRegister(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.sshRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many pairing attempts; try again later")
		return
	}

	var req model.SSHClientRegisterRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	// Validate the optional SSH public key BEFORE consuming the single-use pair
	// code so malformed input never burns a pairing code.
	var fingerprint string
	if pub := strings.TrimSpace(req.SSHPublicKey); pub != "" {
		blob, err := validateOpenSSHPublicKey(pub)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid ssh_public_key: "+err.Error())
			return
		}
		fingerprint = sshKeyFingerprint(blob)
	}

	pc, err := s.deps.Store.ConsumeSSHPairCode(r.Context(), sha256Hex(req.PairCode), time.Now().UTC())
	if err != nil {
		s.sshRateLimit.record(ip)
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		return
	}

	clientID := uuid.NewString()
	secret, err := generateDeviceSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generate client secret: "+err.Error())
		return
	}
	if _, err := s.deps.Store.CreateSSHClient(r.Context(), model.SSHClient{
		ID:         clientID,
		UserID:     pc.UserID,
		Name:       name,
		SecretHash: sha256Hex(secret),
		Status:     model.SSHClientStatusActive,
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}

	keyAdded := false
	if fingerprint != "" {
		if _, err := s.deps.Store.GetSSHAuthorizedKeyByFingerprint(r.Context(), pc.UserID, fingerprint); err != nil {
			if _, cerr := s.deps.Store.CreateSSHAuthorizedKey(r.Context(), model.SSHAuthorizedKey{
				UserID:      pc.UserID,
				Name:        name,
				PublicKey:   strings.TrimSpace(req.SSHPublicKey),
				Fingerprint: fingerprint,
			}); cerr == nil {
				keyAdded = true
			}
		}
	}

	writeJSON(w, http.StatusCreated, model.SSHClientRegisterResponse{
		ClientID:     clientID,
		ClientSecret: secret,
		User:         pc.UserID,
		ServerURL:    s.originFromRequest(r),
		RPID:         s.resolveRPID(r),
		Origin:       s.originFromRequest(r),
		KeyAdded:     keyAdded,
	})
}

// handleSSHListPods lists the Pods accessible to an authenticated SSH client.
func (s *Server) handleSSHListPods(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticateSSHClient(w, r)
	if !ok {
		return
	}
	pods, err := s.deps.Store.ListPodsForUser(r.Context(), client.UserID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]model.SSHPodSummary, 0, len(pods))
	for _, p := range pods {
		out = append(out, model.SSHPodSummary{
			ID:         p.ID,
			Slug:       p.Slug,
			Name:       p.DisplayName,
			SSHEnabled: p.SSHEnabled,
			Encrypted:  p.Encrypted,
			Locked:     s.isPodLocked(p),
		})
	}
	writeJSON(w, http.StatusOK, model.SSHPodsResponse{Pods: out})
}

// handleSSHPodStatus reports a Pod's SSH/lock state for an SSH client.
func (s *Server) handleSSHPodStatus(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticateSSHClient(w, r)
	if !ok {
		return
	}
	pod, err := s.deps.Store.GetPodBySlugOrIDForUser(r.Context(), client.UserID, r.PathValue("podRef"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	locked := s.isPodLocked(pod)
	resp := model.SSHPodStatusResponse{
		PodID:      pod.ID,
		Slug:       pod.Slug,
		Name:       pod.DisplayName,
		SSHEnabled: pod.SSHEnabled,
		Encrypted:  pod.Encrypted,
		Locked:     locked,
	}
	if locked {
		resp.UnlockURL = s.originFromRequest(r) + "/?unlock=" + url.QueryEscape(pod.Slug)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleSSHUnlockBegin issues a single-use WebAuthn/CTAP2 challenge for headless
// FIDO2 unlock of an encrypted Pod.
func (s *Server) handleSSHUnlockBegin(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticateSSHClient(w, r)
	if !ok {
		return
	}
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	if err := s.deps.Vault.CheckRateLimit(client.UserID); err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	pod, err := s.deps.Store.GetPodBySlugOrIDForUser(r.Context(), client.UserID, r.PathValue("podRef"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !pod.Encrypted {
		writeError(w, http.StatusBadRequest, "pod is not encrypted")
		return
	}

	user := client.UserID
	vcfg, err := s.deps.Store.GetVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	creds, err := s.deps.Store.ListWebAuthnCredentials(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	creds = vaultWrappedCredentials(creds)
	if vcfg == nil || len(creds) == 0 {
		writeError(w, http.StatusBadRequest, "No hardware security keys are enrolled for this account.")
		return
	}

	rpID := s.resolveRPID(r)
	prfSalt := vcfg.PRFSaltB64
	uvMode := "preferred"
	if len(creds) > 0 {
		first := vault.NormalizeUserVerification(creds[0].UserVerification)
		same := true
		for _, c := range creds[1:] {
			if vault.NormalizeUserVerification(c.UserVerification) != first {
				same = false
				break
			}
		}
		if same {
			uvMode = first
		}
	}

	chalB64, _, err := vault.BuildAssertionOptionsWithUV(rpID, prfSalt, uvMode, creds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID, err := s.deps.Vault.IssueWebAuthnChallengeWithUV(user, "authenticate", chalB64, prfSalt, rpID, uvMode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	credOut := make([]model.SSHUnlockCredential, 0, len(creds))
	for _, c := range creds {
		salt := c.PRFSaltB64
		if strings.TrimSpace(salt) == "" {
			salt = prfSalt
		}
		saltBytes, err := vault.DecodeBase64Loose(salt)
		if err != nil {
			continue
		}
		ctap := vault.WebAuthnPRFSaltToCTAP(saltBytes)
		credOut = append(credOut, model.SSHUnlockCredential{
			CredentialID:     c.CredentialIDB64,
			Label:            c.Name,
			PRFSalt:          salt,
			CTAPSalt:         base64.RawURLEncoding.EncodeToString(ctap[:]),
			UserVerification: vault.NormalizeUserVerification(c.UserVerification),
		})
	}

	writeJSON(w, http.StatusOK, model.SSHUnlockBeginResponse{
		ChallengeID: chalID,
		Challenge:   chalB64,
		RPID:        rpID,
		Origin:      s.originFromRequest(r),
		TimeoutMS:   60000,
		Credentials: credOut,
	})
}

// handleSSHUnlockFinish verifies a WebAuthn PRF assertion, unwraps the Pod DEK,
// boots the Pod, and publishes the unlock event.
func (s *Server) handleSSHUnlockFinish(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticateSSHClient(w, r)
	if !ok {
		return
	}
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	r = r.WithContext(s.deps.Vault.UnlockBegins(r.Context()))
	if err := s.deps.Vault.CheckRateLimit(client.UserID); err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	pod, err := s.deps.Store.GetPodBySlugOrIDForUser(r.Context(), client.UserID, r.PathValue("podRef"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !pod.Encrypted {
		writeError(w, http.StatusBadRequest, "pod is not encrypted")
		return
	}
	if err := s.encryptedPodsAvailable(r.Context()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	var req model.SSHUnlockFinishRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	user := client.UserID
	usedCredIDB64, _ := canonicalAssertionCredID(req.Credential)
	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, pod.CreatedBy, "webauthn", req.ChallengeID, "", req.Credential, req.PRFOutput, "")
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, map[string]any{"pod_id": pod.ID, "pin_migration": pinMig})
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	until, err := s.deps.Vault.UnlockPodWithVaultKeyOrigin(r.Context(), pod, vaultPriv, "webauthn", usedCredIDB64)
	if errors.Is(err, vault.ErrStaysLocked) {
		s.writeOperationError(w, r, "sandbox", err)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Failed to decrypt Pod volume key: "+err.Error())
		return
	}

	if merr := s.migrateUnlockedPodData(r.Context(), pod); merr != nil && s.deps.Logs != nil {
		s.deps.Logs.Record(model.LogEntry{
			Level:   "error",
			Source:  "store",
			PodID:   pod.ID,
			PodSlug: pod.Slug,
			Message: "Encrypted Pod data migration failed",
			Details: merr.Error(),
		})
	}

	if sm, ok := s.deps.Sandbox.(sshSandbox); ok {
		_, _ = sm.EnsurePodRunning(r.Context(), pod)
	}

	s.onPodUnlocked(r.Context(), pod.ID)
	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
	}
	writeJSON(w, http.StatusOK, model.SSHUnlockFinishResponse{
		Unlocked:  true,
		PodID:     pod.ID,
		Slug:      pod.Slug,
		ExpiresAt: until,
	})
}

// handleSSHPodConnect upgrades to a WebSocket and bridges it to an in-Pod
// `sshd -i` over a non-TTY docker exec.
func (s *Server) handleSSHPodConnect(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticateSSHClient(w, r)
	if !ok {
		return
	}
	pod, err := s.deps.Store.GetPodBySlugOrIDForUser(r.Context(), client.UserID, r.PathValue("podRef"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if !pod.SSHEnabled {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "SSH access is not enabled for this Pod. Enable it in Pod Settings.",
			"code":  "ssh_disabled",
		})
		return
	}
	if pod.Encrypted && s.isPodLocked(pod) {
		writeJSON(w, http.StatusLocked, map[string]any{
			"error":      "Pod is locked",
			"code":       "pod_locked",
			"pod_id":     pod.ID,
			"slug":       pod.Slug,
			"unlock_url": s.originFromRequest(r) + "/?unlock=" + url.QueryEscape(pod.Slug),
		})
		return
	}

	sm, ok := s.deps.Sandbox.(sshSandbox)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod SSH")
		return
	}

	keys, err := s.deps.Store.ListSSHAuthorizedKeys(r.Context(), client.UserID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	authorizedKeys := make([]string, 0, len(keys))
	for _, k := range keys {
		authorizedKeys = append(authorizedKeys, k.PublicKey)
	}

	// A present Origin must exact-match (browser CSWSH); absent (CLI ssh-proxy)
	// is allowed.
	if !s.checkWebSocketOrigin(w, r, false) {
		return
	}

	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer ws.Close()

	sshCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	s.podSSH.add(pod.ID, client.ID, cancel)
	defer s.podSSH.remove(pod.ID, client.ID)

	var lockoutFired atomic.Bool
	lockoutDone := make(chan struct{})
	if pod.Encrypted && s.deps.Vault != nil {
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-sshCtx.Done():
					return
				case <-t.C:
					locked, _ := s.deps.Vault.PodLockState(pod)
					if locked {
						defer close(lockoutDone)
						lockoutFired.Store(true)
						cancel()
						bg := context.Background()
						s.podSSH.ClosePod(pod.ID)
						s.ClosePodPreviewTunnels(pod.ID)
						s.ClosePodCDPSessions(pod.ID)
						if s.deps.Actor != nil && s.deps.Store != nil {
							if bots, berr := s.deps.Store.ListBotsByPod(bg, pod.ID); berr == nil {
								for _, b := range bots {
									s.deps.Actor.StopBot(b.ID)
								}
							}
						}
						_ = sm.ResetPodVM(bg, pod)
						s.publishPodVMStatus(bg, pod)
						return
					}
				}
			}
		}()
	}

	session, err := sm.ServePodSSH(sshCtx, pod, authorizedKeys)
	if err != nil {
		if lockoutFired.Load() {
			<-lockoutDone
			_ = ws.WriteJSON(map[string]any{"type": "locked"})
		} else if errors.Is(err, model.ErrPodLocked) {
			s.podSSH.ClosePod(pod.ID)
			s.ClosePodPreviewTunnels(pod.ID)
			s.ClosePodCDPSessions(pod.ID)
			_ = ws.WriteJSON(map[string]any{"type": "locked"})
		} else {
			_ = ws.WriteJSON(map[string]any{"type": "error", "message": err.Error()})
		}
		_ = ws.CloseNormal("")
		return
	}

	stdout := session.Stdout()
	stdin := session.Stdin()

	outDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := stdout.Read(buf)
			if n > 0 {
				if werr := ws.WriteBinary(buf[:n]); werr != nil {
					outDone <- werr
					return
				}
			}
			if rerr != nil {
				outDone <- rerr
				return
			}
		}
	}()

	inDone := make(chan error, 1)
	go func() {
		for {
			opcode, payload, err := ws.ReadMessage()
			if err != nil {
				inDone <- err
				return
			}
			if opcode == 0x2 { // binary -> sshd stdin
				if _, werr := stdin.Write(payload); werr != nil {
					inDone <- werr
					return
				}
			}
		}
	}()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	awaitLockout := func() {
		if lockoutFired.Load() {
			<-lockoutDone
		}
	}

	for {
		select {
		case err := <-outDone:
			_ = stdin.Close()
			_ = session.Close()
			if !lockoutFired.Load() && err != nil && !errors.Is(err, io.EOF) {
				log.Printf("ratchet [DEBUG] ssh session %s/%s stdout ended: %v", pod.ID, client.ID, err)
			}
			_ = session.Wait()
			awaitLockout()
			_ = ws.CloseNormal("")
			return
		case <-inDone:
			cancel()
			_ = stdin.Close()
			_ = session.Close()
			_ = session.Wait()
			awaitLockout()
			_ = ws.CloseNormal("")
			return
		case <-sshCtx.Done():
			_ = stdin.Close()
			_ = session.Close()
			_ = session.Wait()
			awaitLockout()
			_ = ws.CloseNormal("")
			return
		case <-keepalive.C:
			_ = ws.WritePing()
		case <-r.Context().Done():
			cancel()
			_ = stdin.Close()
			_ = session.Close()
			_ = session.Wait()
			awaitLockout()
			return
		}
	}
}
