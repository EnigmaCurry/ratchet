package server

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func (s *Server) resolveRPID(r *http.Request) string {
	if !s.deps.Cfg.TrustProxyHeaders() {
		// fido/dev mode: pin the RP ID from config (origin host or explicit
		// RATCHET_WEBAUTHN_RP_ID), never from X-Forwarded-Host.
		if rp := s.deps.Cfg.EffectiveRPID(); rp != "" {
			return rp
		}
		if host := normalizeHost(r.Host); host != "" {
			return host
		}
		return "localhost"
	}

	// proxy mode: preserve historical behavior (explicit RP ID, then
	// X-Forwarded-Host, then r.Host).
	if rp := strings.TrimSpace(s.deps.Cfg.WebAuthnRPID); rp != "" {
		return strings.ToLower(rp)
	}
	host := firstHeaderValue(r, "X-Forwarded-Host")
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" {
		return "localhost"
	}
	return normalizeHost(host)
}

func (s *Server) allowedOrigins(r *http.Request) []string {
	var out []string
	if o := strings.TrimRight(s.deps.Cfg.EffectiveOrigin(), "/"); o != "" {
		out = append(out, o)
	}
	return out
}

func (s *Server) hasAnyEncryptedPods(ctx context.Context, user string) bool {
	if s.deps.Store == nil {
		return false
	}
	pods, err := s.deps.Store.ListPodsForUser(ctx, user)
	if err != nil {
		return false
	}
	for _, p := range pods {
		if p.Encrypted {
			return true
		}
	}
	return false
}

// effectiveVaultConfig returns the user's Vault configuration and enrolled
// WebAuthn credentials, automatically clearing an orphaned empty Vault row when
// 0 hardware keys and 0 encrypted Pods remain (e.g. after deleting the last key).
func (s *Server) effectiveVaultConfig(ctx context.Context, user string) (*model.VaultConfig, []model.WebAuthnCredential, error) {
	vcfg, err := s.deps.Store.GetVaultConfig(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	creds, err := s.deps.Store.ListWebAuthnCredentials(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	if creds == nil {
		creds = []model.WebAuthnCredential{}
	}
	// A login-only passkey (WrappedKey == "") must never keep an orphaned empty
	// Vault row alive: only vault-wrapped keys count as Vault unlock factors.
	// The store re-checks both conditions in the same statement as the delete,
	// so a concurrent Enable Vault or new encrypted Pod is never orphaned.
	if vcfg != nil && len(vaultWrappedCredentials(creds)) == 0 && !s.hasAnyEncryptedPods(ctx, user) {
		if dropped, derr := s.deps.Store.DeleteVaultConfigIfOrphan(ctx, user); derr == nil && dropped {
			vcfg = nil
		}
	}
	return vcfg, creds, nil
}

// vaultWrappedCredentials filters to credentials that carry a PRF-wrapped Vault
// key slot (i.e. can actually unlock encrypted Pods).
func vaultWrappedCredentials(creds []model.WebAuthnCredential) []model.WebAuthnCredential {
	out := make([]model.WebAuthnCredential, 0, len(creds))
	for _, c := range creds {
		if strings.TrimSpace(c.WrappedKey) != "" {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) handleSecurityStatus(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	vcfg, creds, err := s.effectiveVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	resp := model.SecurityStatusResponse{
		User:              user,
		AuthMode:          s.deps.Cfg.EffectiveAuthMode(),
		RPID:              s.resolveRPID(r),
		VaultInitialized:  vcfg != nil,
		HasUnlockFactors:  vcfg != nil && len(vaultWrappedCredentials(creds)) > 0,
		WebAuthn:          creds,
		RecoveryKeyActive: vcfg != nil && strings.TrimSpace(vcfg.RecoveryWrappedKey) != "",
	}
	// Expose derived login/vault factor flags on every credential.
	for i := range resp.WebAuthn {
		resp.WebAuthn[i].VaultEnabled = strings.TrimSpace(resp.WebAuthn[i].WrappedKey) != ""
	}
	if vcfg != nil {
		created := vcfg.CreatedAt
		resp.VaultCreatedAt = &created
		resp.RecoveryRotatedAt = vcfg.RecoveryRotatedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleArchiveKeyring serves the authenticated offline-archive keyring: the
// Vault public key, PRF salt, Offline Recovery Key slot, and every enrolled
// FIDO2 key's PRF-wrapped Vault-key slot, so the browser can embed a
// `vault_envelope` into an exported `.7z.fido` archive. It is sensitive and is
// never cached.
func (s *Server) handleArchiveKeyring(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	vcfg, creds, err := s.effectiveVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")

	resp := model.ArchiveKeyringResponse{
		RPID:             s.resolveRPID(r),
		VaultInitialized: vcfg != nil,
		User:             user,
		Credentials:      []model.ArchiveKeyringCredential{},
	}
	if vcfg != nil {
		resp.PublicKeyB64 = vcfg.PublicKeyB64
		resp.PRFSaltB64 = vcfg.PRFSaltB64
		resp.RecoverySaltB64 = vcfg.RecoverySaltB64
		resp.RecoveryWrappedKey = vcfg.RecoveryWrappedKey
		resp.PBKDF2Iter = 100000
	}

	vaultCreds := vaultWrappedCredentials(creds)
	if len(vaultCreds) > 0 {
		resp.Credentials = make([]model.ArchiveKeyringCredential, 0, len(vaultCreds))
		for _, c := range vaultCreds {
			prfSalt := c.PRFSaltB64
			if strings.TrimSpace(prfSalt) == "" && vcfg != nil {
				prfSalt = vcfg.PRFSaltB64
			}
			resp.Credentials = append(resp.Credentials, model.ArchiveKeyringCredential{
				CredentialIDB64:  c.CredentialIDB64,
				Name:             c.Name,
				PRFSaltB64:       prfSalt,
				WrappedKey:       c.WrappedKey,
				UserVerification: c.UserVerification,
				Transports:       c.Transports,
			})
		}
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

	vcfg, creds, err := s.effectiveVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	fidoMode := s.deps.Cfg.EffectiveAuthMode() == "fido"

	// Adding a key to an existing Vault needs a step-up grant that carries the
	// unwrapped Vault key; adding one to an account that already has login
	// passkeys (fido mode, no Vault yet) needs any step-up grant.
	if status, aerr := s.checkKeyEnrollmentStepUp(user, vcfg, creds, req.StepUpToken); aerr != nil {
		msg := aerr.Error()
		if vcfg != nil {
			msg = "Verify an existing Vault key or offline recovery key before enrolling a backup key."
		}
		writeError(w, status, msg)
		return
	}

	var prfSalt string
	if vcfg != nil {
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

	// In fido mode the new key is also a login passkey, and login requires user
	// verification (PIN or biometric), so enrollment must require it too.
	uvMode := "preferred"
	if req.RequirePIN || fidoMode {
		uvMode = "required"
	}

	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildRegistrationOptionsWithUV(rpID, "Ratchet", user, prfSalt, uvMode, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// In fido mode this key also becomes a login passkey (finalizeKeyEnrollment),
	// so make it discoverable like the first-run passkey.
	if fidoMode {
		vault.PreferDiscoverable(opts)
		if u, uerr := s.deps.Store.GetUser(r.Context(), user); uerr == nil {
			vault.SetUserName(opts, u.Username)
		}
	}
	chalID, err := s.deps.Vault.IssueWebAuthnChallengeWithUV(user, "register", chalB64, prfSalt, rpID, uvMode)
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
	cred, regUV, err := vault.VerifyRegistrationWithFlags(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Reject an unauthorized enrollment up front so the 2-touch path never
	// stages a pending registration it cannot finalize.
	if status, aerr := s.authorizeKeyEnrollment(r.Context(), user, req.StepUpToken); aerr != nil {
		writeError(w, status, aerr.Error())
		return
	}
	cred.User = user
	cred.Name = strings.TrimSpace(req.Name)
	if cred.Name == "" {
		cred.Name = "Security Key"
	}
	cred.PRFSaltB64 = ch.PRFSaltB64
	cred.UserVerification = vault.NormalizeUserVerification(ch.UserVerification)

	// Run a 2nd-touch `getAssertion` whenever:
	// 1. Pre-5.8 YubiKeys report `prf.enabled = true` on `create` without `results.first`; or
	// 2. The user requested `RequirePIN` ("required") and `makeCredential` did not verify UV.
	needActivation := strings.TrimSpace(req.PRFOutput) == "" ||
		(cred.UserVerification == "required" && !regUV)
	if needActivation {
		pendingID, err := s.deps.Vault.IssuePendingRegistration(user, ch.PRFSaltB64, cred)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		actChalB64, actOpts, err := vault.BuildAssertionOptionsWithUV(ch.RPID, ch.PRFSaltB64, cred.UserVerification, []model.WebAuthnCredential{cred})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		actChalID, err := s.deps.Vault.IssueWebAuthnChallengeWithUV(user, "activate", actChalB64, ch.PRFSaltB64, ch.RPID, cred.UserVerification)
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
	newCount, gotUV, err := vault.VerifyAssertionWithFlags(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), pr.Credential, req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if vault.NormalizeUserVerification(ch.UserVerification) == "required" && !gotUV {
		writeError(w, http.StatusBadRequest, "User verification (PIN or biometric) is required to enroll this key; verify your key's PIN or biometric and try again.")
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
	vcfg, creds, err := s.effectiveVaultConfig(ctx, user)
	if err != nil {
		return model.WebAuthnCredential{}, "", http.StatusInternalServerError, err
	}
	// Same authorization as register/begin: adding a login passkey to an account
	// that already has one requires a step-up grant, checked before the Vault is
	// initialized or the credential stored.
	if status, aerr := s.checkKeyEnrollmentStepUp(user, vcfg, creds, stepUpToken); aerr != nil {
		return model.WebAuthnCredential{}, "", status, aerr
	}

	var vaultPriv []byte
	var oneTimeRecovery string
	var newVaultCfg *model.VaultConfig

	if vcfg == nil {
		// First key enrollment: initialize zero-knowledge P-256 Vault keypair + Offline Recovery Key.
		priv, cfg, rk, gerr := newVaultKeypair(user, cred.PRFSaltB64)
		if gerr != nil {
			return model.WebAuthnCredential{}, "", http.StatusInternalServerError, gerr
		}
		vaultPriv = priv
		defer vault.ZeroBytes(vaultPriv)
		newVaultCfg = &cfg
		oneTimeRecovery = rk
	} else {
		// Backup key enrollment: unwrap existing Vault private key from step-up grant.
		priv, ok := s.stepUpVaultKeyFor(user, stepUpToken, vcfg)
		if !ok {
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

	// In fido mode a freshly enrolled Vault key is also a login passkey so one
	// YubiKey serves both login and Vault unlock.
	if s.deps.Cfg.EffectiveAuthMode() == "fido" {
		cred.CanLogin = true
	}

	if newVaultCfg != nil {
		// Create the Vault and its first slot in one transaction that fails if
		// a concurrent enrollment already created a Vault, so the winner's
		// vault_config (and recovery key) is never overwritten.
		saved, err := s.deps.Store.CreateVaultWithCredential(ctx, *newVaultCfg, cred)
		if errors.Is(err, store.ErrVaultExists) {
			return model.WebAuthnCredential{}, "", http.StatusConflict, errVaultCreatedConcurrently
		}
		if err != nil {
			return model.WebAuthnCredential{}, "", http.StatusBadRequest, err
		}
		return saved, oneTimeRecovery, http.StatusCreated, nil
	}
	// Backup key: stored only if vcfg is still the user's Vault, in the same
	// transaction, so a deletion that drops the Vault meanwhile cannot leave
	// this key wrapped for a Vault that no longer exists.
	saved, err := s.deps.Store.CreateWebAuthnCredentialInVault(ctx, cred, vcfg.PublicKeyB64)
	if errors.Is(err, store.ErrVaultChanged) {
		return model.WebAuthnCredential{}, "", http.StatusConflict, errVaultChanged
	}
	if err != nil {
		return model.WebAuthnCredential{}, "", http.StatusBadRequest, err
	}
	return saved, oneTimeRecovery, http.StatusCreated, nil
}

// errVaultChanged is returned when the Vault a request was authorized for was
// dropped or replaced before the request could finish.
var errVaultChanged = errors.New("the Vault changed during setup; verify again and retry")

// errVaultCreatedConcurrently is returned when a first-key Vault
// initialization lost a race with another enrollment that created the Vault.
var errVaultCreatedConcurrently = errors.New("the Vault was just set up by another key enrollment; verify a Vault key and add this key as a backup")

// errEnrollStepUpRequired is returned when a new key would be added to an
// account that already has login passkeys without a step-up grant.
var errEnrollStepUpRequired = errors.New("Verify an existing key or passkey before enrolling a new key.")

// errEnrollVaultStepUpRequired is returned when a key would be added to an
// existing Vault without a step-up grant carrying the unwrapped Vault key.
var errEnrollVaultStepUpRequired = errors.New("step-up authorization expired; verify an existing Vault key or offline recovery key")

// stepUpVaultKeyFor returns the Vault private key carried by stepUpToken when
// it is the private key of vcfg, the user's current Vault. A grant issued for a
// Vault that has since been dropped and re-created (same user, within the
// grant's lifetime) carries another key and is refused. The caller must zero
// the returned key.
func (s *Server) stepUpVaultKeyFor(user, stepUpToken string, vcfg *model.VaultConfig) ([]byte, bool) {
	priv, ok := s.deps.Vault.StepUpVaultKey(user, stepUpToken)
	if !ok || len(priv) != 32 || vcfg == nil {
		vault.ZeroBytes(priv)
		return nil, false
	}
	pub, err := vault.VaultPublicKeyB64(priv)
	if err != nil || subtle.ConstantTimeCompare([]byte(pub), []byte(strings.TrimSpace(vcfg.PublicKeyB64))) != 1 {
		vault.ZeroBytes(priv)
		return nil, false
	}
	return priv, true
}

// checkKeyEnrollmentStepUp enforces the step-up policy for Security key
// enrollment given the user's current Vault config and credentials:
//   - Vault exists: the grant must carry this Vault's private key (a login-only
//     grant cannot wrap the new key's slot).
//   - No Vault, but login passkeys exist (fido mode): any valid grant, which a
//     login-only passkey can obtain via authenticate/begin {"purpose":"step_up"}.
//   - First key: no grant needed.
func (s *Server) checkKeyEnrollmentStepUp(user string, vcfg *model.VaultConfig, creds []model.WebAuthnCredential, stepUpToken string) (int, error) {
	if vcfg != nil {
		priv, ok := s.stepUpVaultKeyFor(user, stepUpToken, vcfg)
		vault.ZeroBytes(priv)
		if !ok {
			return http.StatusForbidden, errEnrollVaultStepUpRequired
		}
		return 0, nil
	}
	if len(creds) > 0 && s.deps.Cfg.EffectiveAuthMode() == "fido" && !s.deps.Vault.ValidStepUpToken(user, stepUpToken) {
		return http.StatusForbidden, errEnrollStepUpRequired
	}
	return 0, nil
}

// authorizeKeyEnrollment loads the user's Vault state and applies
// checkKeyEnrollmentStepUp.
func (s *Server) authorizeKeyEnrollment(ctx context.Context, user, stepUpToken string) (int, error) {
	vcfg, creds, err := s.effectiveVaultConfig(ctx, user)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	return s.checkKeyEnrollmentStepUp(user, vcfg, creds, stepUpToken)
}

// newVaultKeypair generates a fresh zero-knowledge P-256 Vault keypair and a
// one-time offline recovery key for user. The returned config holds the public
// key and the recovery-wrapped private key; the caller must wrap the returned
// private key under a hardware key PRF output and then zero it.
func newVaultKeypair(user, prfSaltB64 string) (vaultPriv []byte, cfg model.VaultConfig, recoveryKey string, err error) {
	priv, pubB64, err := vault.GenerateVaultKeypair()
	if err != nil {
		return nil, model.VaultConfig{}, "", err
	}
	rk, err := vault.GenerateRecoveryKey()
	if err != nil {
		vault.ZeroBytes(priv)
		return nil, model.VaultConfig{}, "", err
	}
	recSalt, recWrapped, err := vault.WrapVaultKeyWithRecovery(priv, user, rk)
	if err != nil {
		vault.ZeroBytes(priv)
		return nil, model.VaultConfig{}, "", err
	}
	now := time.Now().UTC()
	return priv, model.VaultConfig{
		User:               user,
		PublicKeyB64:       pubB64,
		PRFSaltB64:         prfSaltB64,
		RecoverySaltB64:    recSalt,
		RecoveryWrappedKey: recWrapped,
		RecoveryRotatedAt:  &now,
		CreatedAt:          now,
	}, rk, nil
}

// newFirstVaultSlot generates a new Vault for user and wraps its private key
// under cred's PRF output, returning the vault config to store, cred's wrapped
// key and the one-time recovery key. Nothing is stored.
func newFirstVaultSlot(user string, cred model.WebAuthnCredential, prfOutputB64 string) (cfg model.VaultConfig, wrappedKey, recoveryKey string, err error) {
	priv, cfg, rk, err := newVaultKeypair(user, cred.PRFSaltB64)
	if err != nil {
		return model.VaultConfig{}, "", "", err
	}
	defer vault.ZeroBytes(priv)
	wrapped, err := vault.WrapVaultKeyWithPRF(priv, user, cred.CredentialIDB64, prfOutputB64)
	if err != nil {
		return model.VaultConfig{}, "", "", err
	}
	return cfg, wrapped, rk, nil
}

// initVaultForCredential creates the Vault for user with the existing
// login-only credential cred as its first PRF unlock slot, atomically: the
// vault config and the credential's wrapped key are stored in one transaction
// that fails with store.ErrVaultExists (changing nothing) if the user already
// has a Vault. It returns the one-time recovery key.
func (s *Server) initVaultForCredential(ctx context.Context, user string, cred model.WebAuthnCredential, prfOutputB64 string) (recoveryKey string, err error) {
	if strings.TrimSpace(prfOutputB64) == "" {
		return "", errors.New("security key did not return a WebAuthn PRF output")
	}
	cfg, wrapped, rk, err := newFirstVaultSlot(user, cred, prfOutputB64)
	if err != nil {
		return "", err
	}
	if err := s.deps.Store.CreateVaultForCredential(ctx, cfg, cred.ID, wrapped, cred.PRFSaltB64); err != nil {
		return "", err
	}
	return rk, nil
}

// writeInitVaultError reports an initVaultForCredential failure.
func (s *Server) writeInitVaultError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrVaultExists):
		writeError(w, http.StatusConflict, errVaultCreatedConcurrently.Error())
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusConflict, "this key already unlocks the Vault")
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func (s *Server) handleWebAuthnAuthenticateBegin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	// Optional body: {"purpose":"step_up"}. An empty body is the default
	// Vault-unlock assertion used by every existing caller.
	var req model.WebAuthnBeginAuthenticateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	purpose := strings.ToLower(strings.TrimSpace(req.Purpose))
	if purpose != "" && purpose != "step_up" {
		writeError(w, http.StatusBadRequest, `unsupported purpose (use "step_up" or omit)`)
		return
	}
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
	rpID := s.resolveRPID(r)
	if purpose == "step_up" && vcfg == nil {
		// No Vault yet: step-up is proof of possession of an existing login
		// passkey (handleSecurityStepUp verifies UV and issues a grant without
		// Vault key material), so no PRF is requested.
		loginCreds := make([]model.WebAuthnCredential, 0, len(creds))
		for _, c := range creds {
			if c.CanLogin {
				loginCreds = append(loginCreds, c)
			}
		}
		if len(loginCreds) == 0 {
			writeError(w, http.StatusBadRequest, "No login passkeys are enrolled for this account.")
			return
		}
		chalB64, opts, err := vault.BuildAssertionOptionsWithUV(rpID, "", "required", loginCreds)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		chalID, err := s.deps.Vault.IssueWebAuthnChallengeWithUV(user, "authenticate", chalB64, "", rpID, "required")
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, model.WebAuthnBeginResponse{
			ChallengeID: chalID,
			PublicKey:   opts,
		})
		return
	}
	creds = vaultWrappedCredentials(creds)
	if vcfg == nil || len(creds) == 0 {
		writeError(w, http.StatusBadRequest, "No hardware security keys are enrolled for this account.")
		return
	}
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

// canonicalAssertionCredID returns the canonical base64url credential ID of a
// WebAuthn assertion payload, preferring RawID and falling back to ID.
func canonicalAssertionCredID(assertion *model.WebAuthnAssertionPayload) (string, error) {
	if assertion == nil {
		return "", errors.New("missing webauthn credential assertion")
	}
	rawIDStr := strings.TrimSpace(assertion.RawID)
	if rawIDStr == "" {
		rawIDStr = strings.TrimSpace(assertion.ID)
	}
	rawID, err := vault.DecodeBase64Loose(rawIDStr)
	if err != nil {
		return "", errors.New("invalid credential id")
	}
	return base64.RawURLEncoding.EncodeToString(rawID), nil
}

func (s *Server) unwrapUserVaultKey(
	ctx context.Context,
	r *http.Request,
	user, fallbackOwner, method, challengeID, migrationID string,
	assertion *model.WebAuthnAssertionPayload,
	prfOutputB64, recoveryKey string,
) ([]byte, *model.PINMigrationChallenge, int, error) {
	if s.deps.Vault == nil {
		return nil, nil, http.StatusServiceUnavailable, errors.New("vault keyring unavailable")
	}
	if err := s.deps.Vault.CheckRateLimit(user); err != nil {
		return nil, nil, http.StatusTooManyRequests, err
	}

	switch strings.ToLower(strings.TrimSpace(method)) {
	case "webauthn":
		if assertion == nil {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusBadRequest, errors.New("missing webauthn credential assertion")
		}
		ch, err := s.deps.Vault.ConsumeWebAuthnChallenge(challengeID, user, "authenticate")
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, err
		}
		credIDB64, err := canonicalAssertionCredID(assertion)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusBadRequest, err
		}
		stored, err := s.deps.Store.GetWebAuthnCredentialByCredID(ctx, credIDB64)
		if err != nil || stored.User != user {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, errors.New("unknown security key")
		}
		if strings.TrimSpace(stored.WrappedKey) == "" {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, errors.New("this passkey is for login only and cannot unlock the Vault")
		}
		newCount, gotUV, err := vault.VerifyAssertionWithFlags(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), stored, *assertion)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, err
		}
		vaultPriv, err := vault.UnwrapVaultKeyWithPRF(user, stored.CredentialIDB64, prfOutputB64, stored.WrappedKey)
		if err != nil {
			// Legacy credentials enrolled under `userVerification: "preferred"` when a
			// FIDO2 PIN was set on the YubiKey wrapped their slot under CTAP2 `credWithUV`.
			// On the first touch-only (`!gotUV`) attempt, issue a one-time `"preferred"`
			// migration challenge so the slot is re-wrapped under `credWithoutUV` and
			// never asks for a PIN again.
			if !gotUV && stored.UserVerification == "preferred" && strings.TrimSpace(migrationID) == "" {
				if migID, merr := s.deps.Vault.IssuePendingSlotMigration(user, stored.ID, stored.CredentialIDB64, prfOutputB64); merr == nil {
					prfSalt := stored.PRFSaltB64
					if prfSalt == "" {
						prfSalt = ch.PRFSaltB64
					}
					if migChalB64, migOpts, berr := vault.BuildAssertionOptionsWithUV(ch.RPID, prfSalt, "preferred", []model.WebAuthnCredential{stored}); berr == nil {
						if migChalID, ierr := s.deps.Vault.IssueWebAuthnChallengeWithUV(user, "authenticate", migChalB64, prfSalt, ch.RPID, "preferred"); ierr == nil {
							_ = s.deps.Store.UpdateWebAuthnCredentialUsage(ctx, stored.ID, newCount, time.Now().UTC())
							return nil, &model.PINMigrationChallenge{
								MigrationID: migID,
								ChallengeID: migChalID,
								PRFSalt:     prfSalt,
								PublicKey:   migOpts,
							}, http.StatusOK, nil
						}
					}
				}
			}
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, err
		}

		// Complete one-time PIN -> touch-only slot re-wrap when migrationID was supplied.
		if strings.TrimSpace(migrationID) != "" {
			if mig, merr := s.deps.Vault.ConsumePendingSlotMigration(strings.TrimSpace(migrationID), user, stored.CredentialIDB64); merr == nil {
				if newWrapped, werr := vault.WrapVaultKeyWithPRF(vaultPriv, user, stored.CredentialIDB64, mig.TouchPRFOutputB64); werr == nil {
					_ = s.deps.Store.UpdateWebAuthnCredentialSlot(ctx, stored.ID, newWrapped, "discouraged")
				}
			}
		} else if !gotUV && stored.UserVerification == "preferred" {
			_ = s.deps.Store.UpdateWebAuthnCredentialSlot(ctx, stored.ID, stored.WrappedKey, "discouraged")
		}

		_ = s.deps.Store.UpdateWebAuthnCredentialUsage(ctx, stored.ID, newCount, time.Now().UTC())
		return vaultPriv, nil, http.StatusOK, nil

	case "recovery":
		owner := user
		vcfg, err := s.deps.Store.GetVaultConfig(ctx, owner)
		if err != nil {
			return nil, nil, http.StatusInternalServerError, err
		}
		if vcfg == nil && fallbackOwner != "" && fallbackOwner != owner {
			owner = fallbackOwner
			vcfg, _ = s.deps.Store.GetVaultConfig(ctx, owner)
		}
		if vcfg == nil || strings.TrimSpace(vcfg.RecoveryWrappedKey) == "" {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusBadRequest, errors.New("vault is not initialized")
		}
		vaultPriv, err := vault.UnwrapVaultKeyWithRecovery(owner, recoveryKey, vcfg.RecoverySaltB64, vcfg.RecoveryWrappedKey)
		if err != nil {
			s.deps.Vault.RecordFailure(user)
			return nil, nil, http.StatusUnauthorized, err
		}
		return vaultPriv, nil, http.StatusOK, nil

	default:
		return nil, nil, http.StatusBadRequest, errors.New(`unsupported verification method (use "webauthn" or "recovery")`)
	}
}

func (s *Server) handleSecurityStepUp(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	var req model.StepUpVerifyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	if err := s.deps.Vault.CheckRateLimit(user); err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}

	// Login-only passkeys (WrappedKey == "") still prove possession and complete
	// step-up verification, issuing a step-up grant without Vault key material.
	if strings.EqualFold(strings.TrimSpace(req.Method), "webauthn") && req.Credential != nil {
		credIDB64, cidErr := canonicalAssertionCredID(req.Credential)
		if cidErr == nil {
			if stored, gerr := s.deps.Store.GetWebAuthnCredentialByCredID(r.Context(), credIDB64); gerr == nil && stored.User == user && strings.TrimSpace(stored.WrappedKey) == "" {
				ch, cerr := s.deps.Vault.ConsumeWebAuthnChallenge(req.ChallengeID, user, "authenticate")
				if cerr != nil {
					s.deps.Vault.RecordFailure(user)
					writeError(w, http.StatusUnauthorized, cerr.Error())
					return
				}
				newCount, gotUV, verr := vault.VerifyAssertionWithFlags(ch.ChallengeB64, ch.RPID, s.allowedOrigins(r), stored, *req.Credential)
				if verr != nil || !gotUV {
					s.deps.Vault.RecordFailure(user)
					writeError(w, http.StatusUnauthorized, "step-up verification failed")
					return
				}
				_ = s.deps.Store.UpdateWebAuthnCredentialUsage(r.Context(), stored.ID, newCount, time.Now().UTC())
				tok, exp, terr := s.deps.Vault.IssueStepUpToken(user, nil)
				if terr != nil {
					writeError(w, http.StatusInternalServerError, terr.Error())
					return
				}
				writeJSON(w, http.StatusOK, model.StepUpVerifyResponse{StepUpToken: tok, ExpiresAt: exp})
				return
			}
		}
	}

	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, "", req.Method, req.ChallengeID, req.MigrationID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, model.StepUpVerifyResponse{PINMigration: pinMig})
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

	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, "", req.Method, req.ChallengeID, req.MigrationID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, model.RotateRecoveryKeyResponse{PINMigration: pinMig})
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
	// Bound to the Vault the key was unwrapped from (its public key derived
	// from the unwrapped private key): if that Vault was dropped or replaced
	// meanwhile, nothing is written, so a dropped Vault is never re-created and
	// a newer Vault never gets a recovery slot for another key.
	pubB64, err := vault.VaultPublicKeyB64(vaultPriv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.deps.Store.RotateVaultRecoveryKey(r.Context(), user, pubB64, saltB64, wrappedB64, now); err != nil {
		if errors.Is(err, store.ErrVaultChanged) {
			writeError(w, http.StatusConflict, errVaultChanged.Error())
			return
		}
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
	vcfg, _, err := s.effectiveVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	// Once a Vault exists, removing a key needs a step-up grant that proves
	// possession of the Vault key (a Vault-wrapped key or the offline recovery
	// key); a grant from a login-only passkey is not enough. Without a Vault,
	// any valid step-up grant will do.
	if vcfg != nil {
		priv, ok := s.stepUpVaultKeyFor(user, stepTok, vcfg)
		vault.ZeroBytes(priv)
		if !ok {
			writeError(w, http.StatusForbidden, "Verify a Vault key or your offline recovery key before removing a hardware security key.")
			return
		}
	} else if !s.deps.Vault.ValidStepUpToken(user, stepTok) {
		writeError(w, http.StatusForbidden, "Step-up verification required before removing a hardware security key.")
		return
	}

	// The store checks the rules and deletes in one transaction, so concurrent
	// deletes (one step-up grant is reusable for minutes) cannot race past
	// them: in fido mode the last login passkey stays; the last key that can
	// unlock the Vault stays while encrypted Pods exist, even if login-only
	// passkeys remain (they cannot unlock Pods); and once nothing can unlock the
	// Vault and nothing needs it, the Vault is dropped in the same transaction.
	// The grant was checked against vcfg; the store re-checks in the delete's
	// transaction that vcfg is still the user's Vault (or that there still is
	// none), so a Vault replaced meanwhile cannot have a key removed through an
	// old grant.
	authorizedVault := ""
	if vcfg != nil {
		authorizedVault = vcfg.PublicKeyB64
	}
	_, err = s.deps.Store.DeleteWebAuthnCredentialGuarded(r.Context(), r.PathValue("credID"), user, s.deps.Cfg.EffectiveAuthMode() == "fido", authorizedVault)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown security key")
		return
	case errors.Is(err, store.ErrLastLoginKey):
		writeError(w, http.StatusBadRequest, "Cannot remove your last login passkey.")
		return
	case errors.Is(err, store.ErrVaultChanged):
		writeError(w, http.StatusConflict, errVaultChanged.Error())
		return
	case errors.Is(err, store.ErrLastVaultKey):
		writeError(w, http.StatusBadRequest, "Cannot remove your last Vault key while encrypted Pods exist. Enroll a backup key first.")
		return
	default:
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

	if err := s.encryptedPodsAvailable(r.Context()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	var req model.UnlockPodRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	user := s.deps.UserFromContext(r.Context())
	method := strings.ToLower(strings.TrimSpace(req.Method))
	var usedCredIDB64 string
	if method == "webauthn" {
		usedCredIDB64, _ = canonicalAssertionCredID(req.Credential)
	}
	vaultPriv, pinMig, status, err := s.unwrapUserVaultKey(r.Context(), r, user, pod.CreatedBy, req.Method, req.ChallengeID, req.MigrationID, req.Credential, req.PRFOutput, req.RecoveryKey)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if pinMig != nil {
		writeJSON(w, http.StatusOK, model.UnlockPodResponse{
			PodID:        pod.ID,
			Unlocked:     false,
			VMStatus:     s.podVMStatus(r.Context(), pod),
			PINMigration: pinMig,
		})
		return
	}
	defer vault.ZeroBytes(vaultPriv)

	until, err := s.deps.Vault.UnlockPodWithVaultKeyOrigin(pod, vaultPriv, method, usedCredIDB64)
	if errors.Is(err, vault.ErrStaysLocked) {
		s.writeStoreError(w, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Failed to decrypt Pod volume key: "+err.Error())
		return
	}

	// Seamlessly migrate any legacy plaintext chat/blobs/media written before
	// at-rest encryption was introduced. Best-effort: a failure here must not
	// block the unlock itself.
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

	s.onPodUnlocked(r.Context(), pod.ID)
	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
	}
	writeJSON(w, http.StatusOK, model.UnlockPodResponse{
		PodID:         pod.ID,
		Unlocked:      true,
		UnlockedUntil: &until,
		VMStatus:      st,
	})
}

func (s *Server) onPodUnlocked(ctx context.Context, podID string) {
	if s.deps.Actor == nil {
		return
	}
	bg := context.WithoutCancel(ctx)
	s.deps.Actor.RecoverPodInterruptedTurns(bg, podID)
	if aprActor, ok := s.deps.Actor.(bashApprovalActor); ok {
		aprActor.SweepPodExpiredApprovals(bg, podID)
	}
	if bpa, ok := s.deps.Actor.(budgetPauseActor); ok {
		bpa.ResumeBudgetPausedForPod(bg, podID)
	}
	if waker, ok := s.deps.Actor.(interface {
		WakePendingForPod(context.Context, string)
	}); ok {
		waker.WakePendingForPod(bg, podID)
	}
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
		if tasks, terr := s.deps.Store.ListTasksByPod(r.Context(), pod.ID); terr == nil {
			for _, tk := range tasks {
				s.deps.Actor.StopBot(tk.ID)
			}
		}
	}
	// Cancel any approved-not-yet-run bash approvals right before evicting the
	// Pod DEK so stale approvals never auto-run on a future unlock and their
	// cancelled decision rows can still be written sealed to the timeline
	// (pending rows remain sealed intact).
	cancelApproved := func() {
		ctx := context.WithoutCancel(r.Context())
		if aprActor, ok := s.deps.Actor.(bashApprovalActor); ok {
			aprActor.CancelApprovedBashApprovalsForPod(ctx, pod.ID, "system:pod_locked")
		} else if aprStore := s.bashApprovalStore(); aprStore != nil {
			_, _ = aprStore.CancelApprovedBashApprovalsByPod(ctx, pod.ID, "system:pod_locked", time.Now().UTC())
		}
	}
	cancelApproved()
	s.deps.Vault.LockPod(pod.ID)
	cancelApproved() // those approved between the two
	// Unmount the plaintext workspace at once, before anything that may
	// wait (ResetPodVM waits for the Pod's lock).
	if d, ok := s.deps.Sandbox.(encryptedWorkspaceDetacher); ok {
		d.DetachEncryptedWorkspace(r.Context(), pod)
	}
	s.podSSH.ClosePod(pod.ID)
	s.ClosePodPreviewTunnels(pod.ID)
	s.ClosePodCDPSessions(pod.ID)
	s.purgePodTTSSummaries(r.Context(), pod.ID)
	if s.deps.Sandbox != nil {
		_ = s.deps.Sandbox.ResetPodVM(r.Context(), pod)
	}
	st := s.podVMStatus(r.Context(), pod)
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: st})
	}
	writeJSON(w, http.StatusOK, st)
}

// --- Enable Vault on a login-only key ---------------------------------------
//
// Every key should both sign in and unlock the Vault. A key can still end up
// login-only (enrolled before the Vault existed, or re-enrolled with a CLI
// token after losing all keys); these endpoints add its Vault slot with one
// touch. If no Vault exists yet, this creates it (returning the recovery key);
// otherwise a step-up grant carrying the Vault private key is required.

type enableVaultRequest struct {
	StepUpToken string                          `json:"step_up_token"`
	ChallengeID string                          `json:"challenge_id"`
	Credential  *model.WebAuthnAssertionPayload `json:"credential"`
	PRFOutput   string                          `json:"prf_output"`
}

// loginOnlyCredential returns user's credential with row id credRowID if it
// has no Vault slot yet.
func (s *Server) loginOnlyCredential(ctx context.Context, user, credRowID string) (model.WebAuthnCredential, *model.VaultConfig, int, error) {
	vcfg, creds, err := s.effectiveVaultConfig(ctx, user)
	if err != nil {
		return model.WebAuthnCredential{}, nil, http.StatusInternalServerError, err
	}
	for _, c := range creds {
		if c.ID != credRowID {
			continue
		}
		if strings.TrimSpace(c.WrappedKey) != "" {
			return model.WebAuthnCredential{}, nil, http.StatusConflict, errors.New("this key already unlocks the Vault")
		}
		return c, vcfg, http.StatusOK, nil
	}
	return model.WebAuthnCredential{}, nil, http.StatusNotFound, errors.New("unknown security key")
}

func (s *Server) handleEnableVaultBegin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req enableVaultRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	cred, vcfg, status, err := s.loginOnlyCredential(r.Context(), user, r.PathValue("credID"))
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	var salt string
	if vcfg != nil {
		priv, ok := s.stepUpVaultKeyFor(user, req.StepUpToken, vcfg)
		vault.ZeroBytes(priv)
		if !ok {
			writeError(w, http.StatusForbidden, "Verify a Vault key or your offline recovery key before enabling the Vault on this key.")
			return
		}
		salt = vcfg.PRFSaltB64
	} else {
		salt = cred.PRFSaltB64
		if salt == "" {
			if salt, err = vault.GeneratePRFSalt(); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildAssertionOptionsWithUV(rpID, salt, cred.UserVerification, []model.WebAuthnCredential{cred})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID := s.issueFidoChallenge(fidoSourceUser(user), "enable-vault:"+cred.ID, user, chalB64, rpID, cred.UserVerification, salt)
	writeJSON(w, http.StatusOK, model.WebAuthnBeginResponse{
		ChallengeID: chalID,
		PRFSalt:     salt,
		PublicKey:   opts,
	})
}

func (s *Server) handleEnableVaultFinish(w http.ResponseWriter, r *http.Request) {
	if s.deps.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault keyring unavailable")
		return
	}
	user := s.deps.UserFromContext(r.Context())
	var req enableVaultRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	credRowID := r.PathValue("credID")
	ch, err := s.consumeFidoChallenge(req.ChallengeID, "enable-vault:"+credRowID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ch.user != user {
		writeError(w, http.StatusForbidden, "challenge was issued for another account")
		return
	}
	if req.Credential == nil {
		writeError(w, http.StatusBadRequest, "missing webauthn credential assertion")
		return
	}
	if strings.TrimSpace(req.PRFOutput) == "" {
		writeError(w, http.StatusBadRequest, "Security key did not return a WebAuthn PRF output; it may not support FIDO2 hmac-secret.")
		return
	}
	cred, vcfg, status, err := s.loginOnlyCredential(r.Context(), user, credRowID)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	assertedID, err := canonicalAssertionCredID(req.Credential)
	if err != nil || assertedID != cred.CredentialIDB64 {
		writeError(w, http.StatusBadRequest, "touched a different security key")
		return
	}
	newCount, err := vault.VerifyAssertion(ch.challengeB64, ch.rpID, s.allowedOrigins(r), cred, *req.Credential)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var recoveryKey string
	if vcfg == nil {
		cred.PRFSaltB64 = ch.prfSaltB64
		recoveryKey, err = s.initVaultForCredential(r.Context(), user, cred, req.PRFOutput)
		if err != nil {
			s.writeInitVaultError(w, err)
			return
		}
	} else {
		if ch.prfSaltB64 != vcfg.PRFSaltB64 {
			writeError(w, http.StatusConflict, "the Vault changed during setup; try again")
			return
		}
		priv, ok := s.stepUpVaultKeyFor(user, req.StepUpToken, vcfg)
		if !ok {
			writeError(w, http.StatusForbidden, "step-up authorization expired; verify a Vault key or your offline recovery key")
			return
		}
		wrapped, err := vault.WrapVaultKeyWithPRF(priv, user, cred.CredentialIDB64, req.PRFOutput)
		vault.ZeroBytes(priv)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.deps.Store.EnableWebAuthnCredentialVault(r.Context(), cred.ID, user, wrapped, ch.prfSaltB64, vcfg.PublicKeyB64); err != nil {
			if errors.Is(err, store.ErrVaultChanged) {
				writeError(w, http.StatusConflict, errVaultChanged.Error())
				return
			}
			s.writeStoreError(w, err)
			return
		}
	}
	_ = s.deps.Store.UpdateWebAuthnCredentialUsage(r.Context(), cred.ID, newCount, time.Now().UTC())
	resp := map[string]any{"ok": true}
	if recoveryKey != "" {
		resp["recovery_key"] = recoveryKey
	}
	writeJSON(w, http.StatusOK, resp)
}

// encryptedWorkspaceDetacher is the sandbox's DetachEncryptedWorkspace:
// unmount an encrypted Pod's plaintext without waiting for the Pod's lock.
type encryptedWorkspaceDetacher interface {
	DetachEncryptedWorkspace(ctx context.Context, pod model.Pod)
}
