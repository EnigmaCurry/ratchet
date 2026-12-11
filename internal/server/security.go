package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func (s *Server) resolveRPID(r *http.Request) string {
	if rp := strings.TrimSpace(s.deps.Cfg.WebAuthnRPID); rp != "" {
		return rp
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	if host == "" {
		return "localhost"
	}
	return strings.ToLower(host)
}

func (s *Server) allowedOrigins(r *http.Request) []string {
	var out []string
	if o := strings.TrimSpace(s.deps.Cfg.WebAuthnOrigin); o != "" {
		out = append(out, o)
	}
	if orig := strings.TrimSpace(r.Header.Get("Origin")); orig != "" {
		// Origin itself is verified against rpId inside vault.VerifyRegistration/VerifyAssertion;
		// explicit WebAuthnOrigin takes precedence when configured.
		_ = orig
	}
	return out
}

func (s *Server) handleSecurityStatus(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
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
	if creds == nil {
		creds = []model.WebAuthnCredential{}
	}
	resp := model.SecurityStatusResponse{
		User:              user,
		VaultInitialized:  vcfg != nil,
		HasUnlockFactors:  vcfg != nil && len(creds) > 0,
		WebAuthn:          creds,
		RecoveryKeyActive: vcfg != nil && strings.TrimSpace(vcfg.RecoveryWrappedKey) != "",
	}
	if vcfg != nil {
		created := vcfg.CreatedAt
		resp.VaultCreatedAt = &created
		resp.RecoveryRotatedAt = vcfg.RecoveryRotatedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWebAuthnRegisterBegin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req model.WebAuthnBeginRegisterRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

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

	var prfSalt string
	if vcfg != nil {
		if !s.deps.Vault.ValidStepUpToken(user, req.StepUpToken) {
			writeError(w, http.StatusForbidden, "Verify an existing hardware security key or offline recovery key before enrolling a backup key.")
			return
		}
		prfSalt = vcfg.PRFSaltB64
	} else {
		prfSalt, err = vault.GeneratePRFSalt()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	exclude := make([]string, 0, len(creds))
	for _, c := range creds {
		exclude = append(exclude, c.CredentialIDB64)
	}

	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildRegistrationOptions(rpID, "Ratchet", user, prfSalt, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID, err := s.deps.Vault.IssueWebAuthnChallenge(user, "register", chalB64, prfSalt, rpID)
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

func (s *Server) handleWebAuthnRegisterFinish(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req model.WebAuthnFinishRegisterRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ch, err := s.deps.Vault.ConsumeWebAuthnChallenge(req.ChallengeID, user, "register")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cred, err := vault.VerifyRegistration(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cred.User = user
	cred.Name = strings.TrimSpace(req.Name)
	if cred.Name == "" {
		cred.Name = "Security Key"
	}
	cred.PRFSaltB64 = ch.PRFSaltB64

	// Pre-5.8 YubiKeys report `prf.enabled = true` on create without `results.first`,
	// requiring a 2nd-touch assertion (`navigator.credentials.get`) to derive PRF output.
	if strings.TrimSpace(req.PRFOutput) == "" {
		pendingID, err := s.deps.Vault.IssuePendingRegistration(user, ch.PRFSaltB64, cred)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		actChalB64, actOpts, err := vault.BuildAssertionOptions(ch.RPID, ch.PRFSaltB64, []model.WebAuthnCredential{cred})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		actChalID, err := s.deps.Vault.IssueWebAuthnChallenge(user, "activate", actChalB64, ch.PRFSaltB64, ch.RPID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, model.WebAuthnFinishRegisterResponse{
			ActivationRequired: true,
			PendingID:          pendingID,
			ChallengeID:        actChalID,
			PRFSalt:            ch.PRFSaltB64,
			PublicKey:          actOpts,
		})
		return
	}

	saved, recoveryKey, status, err := s.finalizeKeyEnrollment(r.Context(), user, cred, req.PRFOutput, req.StepUpToken)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, model.WebAuthnFinishRegisterResponse{
		ActivationRequired: false,
		Credential:         &saved,
		RecoveryKey:        recoveryKey,
	})
}

func (s *Server) handleWebAuthnRegisterActivate(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req model.WebAuthnActivateRegisterRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.PRFOutput) == "" {
		writeError(w, http.StatusBadRequest, "Security key did not return WebAuthn PRF output; ensure your key supports FIDO2 hmac-secret (e.g. YubiKey 5).")
		return
	}
	pr, err := s.deps.Vault.ConsumePendingRegistration(req.PendingID, user)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ch, err := s.deps.Vault.ConsumeWebAuthnChallenge(req.ChallengeID, user, "activate")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	newCount, err := vault.VerifyAssertion(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), pr.Credential, req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pr.Credential.SignCount = newCount

	saved, recoveryKey, status, err := s.finalizeKeyEnrollment(r.Context(), user, pr.Credential, req.PRFOutput, req.StepUpToken)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, model.WebAuthnFinishRegisterResponse{
		ActivationRequired: false,
		Credential:         &saved,
		RecoveryKey:        recoveryKey,
	})
}

func (s *Server) finalizeKeyEnrollment(ctx context.Context, user string, cred model.WebAuthnCredential, prfOutputB64, stepUpToken string) (model.WebAuthnCredential, string, int, error) {
	vcfg, err := s.deps.Store.GetVaultConfig(ctx, user)
	if err != nil {
		return model.WebAuthnCredential{}, "", http.StatusInternalServerError, err
	}

	var vaultPriv []byte
	var oneTimeRecovery string
	var newVaultCfg *model.VaultConfig

	if vcfg == nil {
		// First key enrollment: initialize zero-knowledge P-256 Vault keypair + Offline Recovery Key.
		priv, pubB64, gerr := vault.GenerateVaultKeypair()
		if gerr != nil {
			return model.WebAuthnCredential{}, "", http.StatusInternalServerError, gerr
		}
		vaultPriv = priv
		defer vault.ZeroBytes(vaultPriv)

		rk, rerr := vault.GenerateRecoveryKey()
		if rerr != nil {
			return model.WebAuthnCredential{}, "", http.StatusInternalServerError, rerr
		}
		recSalt, recWrapped, werr := vault.WrapVaultKeyWithRecovery(vaultPriv, user, rk)
		if werr != nil {
			return model.WebAuthnCredential{}, "", http.StatusInternalServerError, werr
		}
		now := time.Now().UTC()
		newVaultCfg = &model.VaultConfig{
			User:               user,
			PublicKeyB64:       pubB64,
			PRFSaltB64:         cred.PRFSaltB64,
			RecoverySaltB64:    recSalt,
			RecoveryWrappedKey: recWrapped,
			RecoveryRotatedAt:  &now,
			CreatedAt:          now,
		}
		oneTimeRecovery = rk
	} else {
		// Backup key enrollment: unwrap existing Vault private key from step-up grant.
		priv, ok := s.deps.Vault.StepUpVaultKey(user, stepUpToken)
		if !ok || len(priv) != 32 {
			vault.ZeroBytes(priv)
			return model.WebAuthnCredential{}, "", http.StatusForbidden, errors.New("step-up authorization expired; verify an existing hardware key or offline recovery key")
		}
		vaultPriv = priv
		defer vault.ZeroBytes(vaultPriv)
		cred.PRFSaltB64 = vcfg.PRFSaltB64
	}

	wrappedPRF, err := vault.WrapVaultKeyWithPRF(vaultPriv, user, cred.CredentialIDB64, prfOutputB64)
	if err != nil {
		return model.WebAuthnCredential{}, "", http.StatusBadRequest, err
	}
	cred.WrappedKey = wrappedPRF

	if newVaultCfg != nil {
		if err := s.deps.Store.SaveVaultConfig(ctx, *newVaultCfg); err != nil {
			return model.WebAuthnCredential{}, "", http.StatusInternalServerError, err
		}
	}
	saved, err := s.deps.Store.CreateWebAuthnCredential(ctx, cred)
	if err != nil {
		return model.WebAuthnCredential{}, "", http.StatusBadRequest, err
	}
	return saved, oneTimeRecovery, http.StatusCreated, nil
}

func (s *Server) handleWebAuthnAuthenticateBegin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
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
	if vcfg == nil || len(creds) == 0 {
		writeError(w, http.StatusBadRequest, "No hardware security keys are enrolled for this account.")
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildAssertionOptions(rpID, vcfg.PRFSaltB64, creds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID, err := s.deps.Vault.IssueWebAuthnChallenge(user, "authenticate", chalB64, vcfg.PRFSaltB64, rpID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, model.WebAuthnBeginResponse{
		ChallengeID: chalID,
		PRFSalt:     vcfg.PRFSaltB64,
		PublicKey:   opts,
	})
}

func (s *Server) unwrapUserVaultKey(
	ctx context.Context,
	r *http.Request,
	user, fallbackOwner, method, challengeID string,
	assertion *model.WebAuthnAssertionPayload,
	prfOutputB64, recoveryKey string,
) ([]byte, int, error) {
	if s.deps.Vault == nil {
		return nil, http.StatusServiceUnavailable, errors.New("vault keyring unavailable")
	}
	if err := s.deps.Vault.CheckRateLimit(user); err != nil {
		return nil, http.StatusTooManyRequests, err
	}

	switch strings.ToLower(strings.TrimSpace(method)) {
	case "webauthn":
		if assertion == nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusBadRequest, errors.New("missing webauthn credential assertion")
		}
		ch, err := s.deps.Vault.ConsumeWebAuthnChallenge(challengeID, user, "authenticate")
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusUnauthorized, err
		}
		rawIDStr := strings.TrimSpace(assertion.RawID)
		if rawIDStr == "" {
			rawIDStr = strings.TrimSpace(assertion.ID)
		}
		rawID, err := vault.DecodeBase64Loose(rawIDStr)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusBadRequest, errors.New("invalid credential id")
		}
		credIDB64 := base64.RawURLEncoding.EncodeToString(rawID)
		stored, err := s.deps.Store.GetWebAuthnCredentialByCredID(ctx, credIDB64)
		if err != nil || stored.User != user {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusUnauthorized, errors.New("unknown security key")
		}
		newCount, err := vault.VerifyAssertion(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), stored, *assertion)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusUnauthorized, err
		}
		vaultPriv, err := vault.UnwrapVaultKeyWithPRF(user, stored.CredentialIDB64, prfOutputB64, stored.WrappedKey)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusUnauthorized, err
		}
		_ = s.deps.Store.UpdateWebAuthnCredentialUsage(ctx, stored.ID, newCount, time.Now().UTC())
		return vaultPriv, http.StatusOK, nil

	case "recovery":
		owner := user
		vcfg, err := s.deps.Store.GetVaultConfig(ctx, owner)
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		if vcfg == nil && fallbackOwner != "" && fallbackOwner != owner {
			owner = fallbackOwner
			vcfg, _ = s.deps.Store.GetVaultConfig(ctx, owner)
		}
		if vcfg == nil || strings.TrimSpace(vcfg.RecoveryWrappedKey) == "" {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusBadRequest, errors.New("vault is not initialized")
		}
		vaultPriv, err := vault.UnwrapVaultKeyWithRecovery(owner, recoveryKey, vcfg.RecoverySaltB64, vcfg.RecoveryWrappedKey)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, http.StatusUnauthorized, err
		}
		return vaultPriv, http.StatusOK, nil

	default:
		return nil, http.StatusBadRequest, errors.New(`unsupported verification method (use "webauthn" or "recovery")`)
	}
}

func (s *Server) handleSecurityStepUp(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	var req model.StepUpVerifyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	vaultPriv, status, err := s.unwrapUserVaultKey(r.Context(), r, user, "", req.Method, req.ChallengeID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	tok, exp, err := s.deps.Vault.IssueStepUpToken(user, vaultPriv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, model.StepUpVerifyResponse{
		StepUpToken: tok,
		ExpiresAt:   exp,
	})
}

func (s *Server) handleRotateRecoveryKey(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	var req model.RotateRecoveryKeyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	vcfg, err := s.deps.Store.GetVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if vcfg == nil {
		writeError(w, http.StatusBadRequest, "Vault is not initialized.")
		return
	}

	vaultPriv, status, err := s.unwrapUserVaultKey(r.Context(), r, user, "", req.Method, req.ChallengeID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	rk, err := vault.GenerateRecoveryKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	saltB64, wrappedB64, err := vault.WrapVaultKeyWithRecovery(vaultPriv, user, rk)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	vcfg.RecoverySaltB64 = saltB64
	vcfg.RecoveryWrappedKey = wrappedB64
	vcfg.RecoveryRotatedAt = &now
	if err := s.deps.Store.SaveVaultConfig(r.Context(), *vcfg); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.RotateRecoveryKeyResponse{
		RecoveryKey: rk,
		RotatedAt:   now,
	})
}

func (s *Server) handleDeleteWebAuthn(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req model.DeleteFactorRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	stepTok := strings.TrimSpace(req.StepUpToken)
	if stepTok == "" {
		stepTok = strings.TrimSpace(r.Header.Get("X-Step-Up-Token"))
	}
	if !s.deps.Vault.ValidStepUpToken(user, stepTok) {
		writeError(w, http.StatusForbidden, "Step-up verification required before removing a hardware security key.")
		return
	}

	creds, err := s.deps.Store.ListWebAuthnCredentials(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(creds) <= 1 {
		if pods, perr := s.deps.Store.ListPods(r.Context()); perr == nil {
			for _, p := range pods {
				if p.Encrypted {
					writeError(w, http.StatusBadRequest, "Cannot remove your last hardware security key while encrypted Pods exist. Enroll a backup key first.")
					return
				}
			}
		}
	}

	if err := s.deps.Store.DeleteWebAuthnCredential(r.Context(), r.PathValue("credID"), user); err != nil {
		s.writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUnlockPod(w http.ResponseWriter, r *http.Request) {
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
		st := s.podVMStatus(r.Context(), pod)
		writeJSON(w, http.StatusOK, model.UnlockPodResponse{
			PodID:    pod.ID,
			Unlocked: true,
			VMStatus: st,
		})
		return
	}

	var req model.UnlockPodRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	user := s.deps.UserFromContext(r.Context())
	vaultPriv, status, err := s.unwrapUserVaultKey(r.Context(), r, user, pod.CreatedBy, req.Method, req.ChallengeID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	until, err := s.deps.Vault.UnlockPodWithVaultKey(pod, vaultPriv)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Failed to decrypt Pod volume key: "+err.Error())
		return
	}

	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
	}
	if waker, ok := s.deps.Actor.(interface {
		WakePendingForPod(context.Context, string)
	}); ok {
		waker.WakePendingForPod(r.Context(), pod.ID)
	}
	writeJSON(w, http.StatusOK, model.UnlockPodResponse{
		PodID:         pod.ID,
		Unlocked:      true,
		UnlockedUntil: &until,
		VMStatus:      st,
	})
}

func (s *Server) handleLockPod(w http.ResponseWriter, r *http.Request) {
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
		writeError(w, http.StatusBadRequest, "Pod workspace is not encrypted.")
		return
	}

	if s.deps.Actor != nil {
		if bots, berr := s.deps.Store.ListBotsByPod(r.Context(), pod.ID); berr == nil {
			for _, b := range bots {
				s.deps.Actor.StopBot(b.ID)
			}
		}
	}
	s.deps.Vault.LockPod(pod.ID)
	if s.deps.Sandbox != nil {
		_ = s.deps.Sandbox.ResetPodVM(r.Context(), pod)
	}
	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
	}
	writeJSON(w, http.StatusOK, st)
}
