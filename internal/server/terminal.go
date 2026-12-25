package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// podTerminalManager is the narrow slice of SandboxManager used by the pod
// terminal endpoints. *sandbox.SandboxManager and fakeSandbox both implement it;
// s.deps.Sandbox is type-asserted to it (same pattern as security.go).
type podTerminalManager interface {
	PodTerminalActive(ctx context.Context, pod model.Pod) (bool, error)
	ServePodTerminal(ctx context.Context, pod model.Pod, start bool, view string, rows, cols int, stdin io.Reader, stdout io.Writer, onStarted func(resize func(r, c int))) (tmuxStillActive bool, exitCode int, err error)
	StopPodTerminal(ctx context.Context, pod model.Pod) (int, error)
	KillPodTerminalView(ctx context.Context, pod model.Pod, view string) (bool, error)
	ResetPodVM(ctx context.Context, pod model.Pod) error
}

// The terminal status and stop requests exec into the Pod, where a stopped
// (SIGSTOP) tmux server never answers; these bound them so the request cannot
// hang. Status reads as "not active" when it times out; stop reports an error.
// (Closing a view is bounded inside SandboxManager.KillPodTerminalView.)
var (
	podTerminalStatusTimeout = 10 * time.Second
	podTerminalStopTimeout   = 30 * time.Second
)

// podUnlockedUntil returns the auto-lock deadline for an encrypted unlocked Pod
// (nil for non-encrypted Pods, or when the Vault is unavailable).
func (s *Server) podUnlockedUntil(pod model.Pod) *time.Time {
	if !pod.Encrypted || s.deps.Vault == nil {
		return nil
	}
	_, until := s.deps.Vault.PodLockState(pod)
	return until
}

// publishPodVMStatus broadcasts a fresh pod_vm_status SSE event.
func (s *Server) publishPodVMStatus(ctx context.Context, pod model.Pod) {
	if s.deps.Hub == nil {
		return
	}
	st := s.podVMStatus(ctx, pod)
	s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
}

// handleGetPodTerminalStatus reports whether the pod-wide tmux terminal is
// active without booting the container or touching the Vault.
func (s *Server) handleGetPodTerminalStatus(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	active := false
	if tm, ok := s.deps.Sandbox.(podTerminalManager); ok {
		ctx, cancel := context.WithTimeout(r.Context(), podTerminalStatusTimeout)
		if a, aerr := tm.PodTerminalActive(ctx, pod); aerr == nil {
			active = a
		}
		cancel()
	}
	locked := s.isPodLocked(pod)
	var until any
	if u := s.podUnlockedUntil(pod); u != nil {
		until = *u
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pod_id":         pod.ID,
		"active":         active,
		"encrypted":      pod.Encrypted,
		"locked":         locked,
		"unlocked_until": until,
	})
}

// handleStopPodTerminal kills the pod-wide tmux session and its process tree.
func (s *Server) handleStopPodTerminal(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	tm, ok := s.deps.Sandbox.(podTerminalManager)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod terminal")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), podTerminalStopTimeout)
	killed, err := tm.StopPodTerminal(ctx, pod)
	cancel()
	if err != nil {
		writeError(w, conflictStatus(err, http.StatusInternalServerError), err.Error())
		return
	}
	s.publishPodVMStatus(r.Context(), pod)
	writeJSON(w, http.StatusOK, map[string]any{
		"pod_id":      pod.ID,
		"active":      false,
		"killed_pids": killed,
	})
}

// handleDeletePodTerminalView kills one terminal tile's tmux view session
// (v-<viewID>) and nothing else: the windows live on through the Pod's main
// session, and "running" is unchanged. Same role as attaching a terminal.
func (s *Server) handleDeletePodTerminalView(w http.ResponseWriter, r *http.Request) {
	view := r.PathValue("viewID")
	if !sandbox.ValidTerminalViewID(view) {
		writeError(w, http.StatusBadRequest, sandbox.ErrInvalidTerminalView.Error())
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	tm, ok := s.deps.Sandbox.(podTerminalManager)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod terminal")
		return
	}
	killed, err := tm.KillPodTerminalView(r.Context(), pod, view)
	switch {
	case errors.Is(err, sandbox.ErrInvalidTerminalView):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, sandbox.ErrTerminalViewUngrouped):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		// Never echo the failure: it may carry text from inside the Pod.
		log.Printf("ratchet [WARN] pod %s: close terminal view %q: %v", pod.ID, view, err)
		writeError(w, http.StatusInternalServerError, "could not close the terminal view")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pod_id": pod.ID,
		"view":   view,
		"killed": killed,
	})
}

// handleReupPodUnlockBegin issues a same-token WebAuthn PRF assertion challenge
// for extending an unlocked encrypted Pod's timeout.
func (s *Server) handleReupPodUnlockBegin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !pod.Encrypted {
		writeError(w, http.StatusBadRequest, "pod is not encrypted")
		return
	}
	method, unlockCredID, unlocked := s.deps.Vault.PodUnlockOrigin(pod.ID)
	if !unlocked {
		writeError(w, http.StatusLocked, "Pod workspace is locked — unlock it first.")
		return
	}
	if method == "recovery" {
		writeError(w, http.StatusForbidden, "This Pod was unlocked with an Offline Recovery Key; lock and unlock it with a FIDO2 hardware key to extend timeout.")
		return
	}

	user := s.deps.UserFromContext(r.Context())
	vcfg, err := s.deps.Store.GetVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	var allowedCreds []model.WebAuthnCredential
	var prfSalt string
	if unlockCredID != "" {
		stored, err := s.deps.Store.GetWebAuthnCredentialByCredID(r.Context(), unlockCredID)
		if err != nil || stored.User != user {
			writeError(w, http.StatusForbidden, "Original FIDO2 security key is no longer enrolled on this account.")
			return
		}
		allowedCreds = []model.WebAuthnCredential{stored}
		prfSalt = stored.PRFSaltB64
		if prfSalt == "" && vcfg != nil {
			prfSalt = vcfg.PRFSaltB64
		}
	} else {
		creds, _ := s.deps.Store.ListWebAuthnCredentials(r.Context(), user)
		creds = vaultWrappedCredentials(creds)
		if len(creds) == 0 {
			writeError(w, http.StatusBadRequest, "No hardware security keys are enrolled for this account.")
			return
		}
		allowedCreds = creds
		if vcfg != nil {
			prfSalt = vcfg.PRFSaltB64
		}
	}

	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildAssertionOptions(rpID, prfSalt, allowedCreds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID, err := s.deps.Vault.IssueWebAuthnChallenge(user, "authenticate", chalB64, prfSalt, rpID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, model.WebAuthnBeginResponse{
		ChallengeID: chalID,
		PRFSalt:     prfSalt,
		PublicKey:   opts,
	})
}

// handleReupPodUnlock resets an unlocked encrypted Pod's FIDO authentication
// auto-lockout window and optionally extends it (e.g. {"hours": 24}), requiring
// a fresh WebAuthn PRF assertion from the exact FIDO2 token that unlocked the Pod.
func (s *Server) handleReupPodUnlock(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !pod.Encrypted {
		writeError(w, http.StatusBadRequest, "pod is not encrypted")
		return
	}
	method, unlockCredID, unlocked := s.deps.Vault.PodUnlockOrigin(pod.ID)
	if !unlocked {
		writeError(w, http.StatusLocked, "Pod workspace is locked — unlock it first.")
		return
	}
	if method == "recovery" {
		writeError(w, http.StatusForbidden, "This Pod was unlocked with an Offline Recovery Key; lock and unlock it with a FIDO2 hardware key to extend timeout.")
		return
	}

	var req struct {
		Hours       float64                         `json:"hours"`
		Method      string                          `json:"method"`
		ChallengeID string                          `json:"challenge_id"`
		MigrationID string                          `json:"migration_id,omitempty"`
		Credential  *model.WebAuthnAssertionPayload `json:"credential,omitempty"`
		PRFOutput   string                          `json:"prf_output,omitempty"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if strings.ToLower(strings.TrimSpace(req.Method)) != "webauthn" || req.Credential == nil || strings.TrimSpace(req.ChallengeID) == "" {
		writeError(w, http.StatusUnauthorized, "FIDO2 security key authentication is required to extend timeout.")
		return
	}

	user := s.deps.UserFromContext(r.Context())
	credIDB64, err := canonicalAssertionCredID(req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if unlockCredID != "" && credIDB64 != unlockCredID {
		s.deps.Vault.RecordFailure(user)
		writeError(w, http.StatusForbidden, "Timeout can only be extended with the same FIDO2 security key used to unlock this Pod.")
		return
	}

	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, pod.CreatedBy, "webauthn", req.ChallengeID, req.MigrationID, req.Credential, req.PRFOutput, "")
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, map[string]any{"pod_id": pod.ID, "pin_migration": pinMig})
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	if pod.EncryptedDEK != "" {
		dek, derr := vault.UnsealPodDEKWithPrivateKey(vaultPriv, pod.ID, pod.EncryptedDEK)
		vault.ZeroBytes(dek)
		if derr != nil {
			writeError(w, http.StatusUnauthorized, "Security key could not decrypt Pod volume key")
			return
		}
	}

	if unlockCredID == "" {
		s.deps.Vault.SetPodUnlockOrigin(pod.ID, "webauthn", credIDB64)
	}

	until, err := s.reupPodUnlock(r.Context(), pod.ID, time.Duration(req.Hours*float64(time.Hour)))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publishPodVMStatus(r.Context(), pod)
	writeJSON(w, http.StatusOK, map[string]any{
		"pod_id":            pod.ID,
		"unlocked_until":    until,
		"auto_lock_seconds": s.deps.Vault.PodAutoLockSeconds(pod),
	})
}

// reupPodUnlock is the Vault's ReupPodUnlock with the Pod as it is stored now: the key check
// before it takes time, and the Pod's auto-lock time can have been changed meanwhile.
func (s *Server) reupPodUnlock(ctx context.Context, podID string, minDuration time.Duration) (time.Time, error) {
	defer s.lockPodAutoLock(podID)()
	pod, err := s.deps.Store.GetPod(ctx, podID)
	if err != nil {
		return time.Time{}, err
	}
	return s.deps.Vault.ReupPodUnlock(pod, minDuration)
}

// wsBinaryWriter adapts a *wsConn into an io.Writer emitting binary frames.
type wsBinaryWriter struct{ ws *wsConn }

func (w *wsBinaryWriter) Write(p []byte) (int, error) {
	if err := w.ws.WriteBinary(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// handlePodTerminalWS upgrades to WebSocket and bridges it to the pod-wide tmux
// PTY, enforcing strict encrypted-Pod lockout.
func (s *Server) handlePodTerminalWS(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	tm, ok := s.deps.Sandbox.(podTerminalManager)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod terminal")
		return
	}

	mode := r.URL.Query().Get("mode")
	if mode != "start" {
		mode = "attach"
	}
	// view names the terminal tile's own tmux view session; without it the
	// client attaches to the Pod's main session as before views existed.
	view := r.URL.Query().Get("view")
	if view != "" && !sandbox.ValidTerminalViewID(view) {
		writeError(w, http.StatusBadRequest, sandbox.ErrInvalidTerminalView.Error())
		return
	}
	cols, rows := 80, 24
	if v, e := strconv.Atoi(r.URL.Query().Get("cols")); e == nil && v >= 1 && v <= 1000 {
		cols = v
	}
	if v, e := strconv.Atoi(r.URL.Query().Get("rows")); e == nil && v >= 1 && v <= 500 {
		rows = v
	}

	requireOrigin := s.deps.Cfg.EffectiveAuthMode() == "fido"
	if !s.checkWebSocketOrigin(w, r, requireOrigin) {
		return
	}

	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer ws.Close()

	// Refuse a locked encrypted Pod cleanly up-front.
	if pod.Encrypted && s.deps.Vault != nil {
		if locked, _ := s.deps.Vault.PodLockState(pod); locked {
			if s.podSSH != nil {
				s.podSSH.ClosePod(pod.ID)
			}
			s.ClosePodPreviewTunnels(pod.ID)
			s.ClosePodCDPSessions(pod.ID)
			_ = ws.WriteJSON(map[string]any{"type": "locked", "tmux_active": false})
			_ = ws.CloseNormal("")
			return
		}
	}

	termCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Strict lockout enforcer: poll the Vault every 2s while the WS is open.
	var lockoutC <-chan time.Time
	if pod.Encrypted && s.deps.Vault != nil {
		lockoutTicker := time.NewTicker(2 * time.Second)
		defer lockoutTicker.Stop()
		lockoutC = lockoutTicker.C
	}

	ptyStdinR, ptyStdinW := io.Pipe()
	defer ptyStdinW.Close()
	defer ptyStdinR.Close()

	var resizeMu sync.Mutex
	var resizeFn func(r, c int)
	curRows, curCols := rows, cols

	onStarted := func(resize func(r, c int)) {
		resizeMu.Lock()
		resizeFn = resize
		resizeMu.Unlock()
		_ = ws.WriteJSON(map[string]any{
			"type":           "ready",
			"pod_id":         pod.ID,
			"tmux_active":    true,
			"unlocked_until": s.podUnlockedUntil(pod),
		})
		s.publishPodVMStatus(termCtx, pod)
	}

	type terminalResult struct {
		stillActive bool
		exitCode    int
		err         error
	}
	termDone := make(chan terminalResult, 1)
	go func() {
		stillActive, code, terr := tm.ServePodTerminal(termCtx, pod, mode == "start", view, rows, cols, ptyStdinR, &wsBinaryWriter{ws: ws}, onStarted)
		termDone <- terminalResult{stillActive: stillActive, exitCode: code, err: terr}
	}()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			opcode, payload, err := ws.ReadMessage()
			if err != nil {
				return
			}
			switch opcode {
			case 0x2: // binary -> raw PTY stdin
				_, _ = ptyStdinW.Write(payload)
			case 0x1: // text -> control messages
				var msg struct {
					Type string `json:"type"`
					Data string `json:"data"`
					Rows int    `json:"rows"`
					Cols int    `json:"cols"`
				}
				if json.Unmarshal(payload, &msg) == nil {
					switch msg.Type {
					case "resize":
						resizeMu.Lock()
						if msg.Rows > 0 {
							curRows = msg.Rows
						}
						if msg.Cols > 0 {
							curCols = msg.Cols
						}
						fn := resizeFn
						r, c := curRows, curCols
						resizeMu.Unlock()
						if fn != nil {
							fn(r, c)
						}
					case "input":
						if msg.Data != "" {
							_, _ = ptyStdinW.Write([]byte(msg.Data))
						}
					case "ping":
						_ = ws.WriteJSON(map[string]any{"type": "pong", "unlocked_until": s.podUnlockedUntil(pod)})
					}
				}
			}
		}
	}()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	resizeKeepalive := time.NewTicker(4 * time.Minute)
	defer resizeKeepalive.Stop()

	var result terminalResult
	gotResult := false
	lockoutFired := false
	for !gotResult {
		select {
		case result = <-termDone:
			gotResult = true
		case <-readDone:
			// Client disconnected: tear down the terminal session.
			cancel()
			_ = ptyStdinW.Close()
			result = <-termDone
			gotResult = true
		case <-lockoutC:
			if locked, _ := s.deps.Vault.PodLockState(pod); locked {
				lockoutFired = true
				cancel()
				_ = ptyStdinW.Close()
				bg := context.Background()
				if s.podSSH != nil {
					s.podSSH.ClosePod(pod.ID)
				}
				s.ClosePodPreviewTunnels(pod.ID)
				s.ClosePodCDPSessions(pod.ID)
				if s.deps.Actor != nil && s.deps.Store != nil {
					if bots, berr := s.deps.Store.ListBotsByPod(bg, pod.ID); berr == nil {
						for _, b := range bots {
							s.deps.Actor.StopBot(b.ID)
						}
					}
				}
				_ = tm.ResetPodVM(bg, pod)
				result = <-termDone
				s.publishPodVMStatus(bg, pod)
				gotResult = true
			}
		case <-keepalive.C:
			_ = ws.WritePing()
		case <-resizeKeepalive.C:
			resizeMu.Lock()
			fn := resizeFn
			r, c := curRows, curCols
			resizeMu.Unlock()
			if fn != nil {
				fn(r, c)
			}
		case <-r.Context().Done():
			cancel()
			_ = ptyStdinW.Close()
			result = <-termDone
			gotResult = true
		}
	}

	if lockoutFired {
		_ = ws.WriteJSON(map[string]any{"type": "locked", "tmux_active": false})
		_ = ws.CloseNormal("")
		return
	}

	switch {
	case errors.Is(result.err, model.ErrTerminalNotRunning):
		_ = ws.WriteJSON(map[string]any{"type": "inactive", "tmux_active": false})
		_ = ws.CloseNormal("")
	case errors.Is(result.err, model.ErrPodLocked):
		if s.podSSH != nil {
			s.podSSH.ClosePod(pod.ID)
		}
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		_ = ws.WriteJSON(map[string]any{"type": "locked", "tmux_active": false})
		_ = ws.CloseNormal("")
	case errors.Is(result.err, sandbox.ErrTerminalViewLimit), errors.Is(result.err, sandbox.ErrTerminalViewHeld):
		// The tile's view could not be made; the Pod's tmux is untouched.
		_ = ws.WriteJSON(map[string]any{"type": "error", "message": result.err.Error(), "tmux_active": result.stillActive})
		_ = ws.CloseNormal("")
	case result.err != nil && !result.stillActive:
		viewer := s.resolveUserReadOnly(context.WithoutCancel(r.Context()), s.deps.UserFromContext(r.Context()))
		_ = ws.WriteJSON(map[string]any{"type": "error", "message": model.QuotaErrorText(result.err, viewer.ID), "tmux_active": false})
		_ = ws.CloseNormal("")
	case result.stillActive:
		_ = ws.WriteJSON(map[string]any{"type": "detached", "tmux_active": true})
		_ = ws.CloseNormal("")
	default:
		_ = ws.WriteJSON(map[string]any{"type": "exit", "tmux_active": false, "code": result.exitCode})
		_ = ws.CloseNormal("")
	}
}
