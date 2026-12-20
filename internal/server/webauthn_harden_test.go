package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// deleteKey sends DELETE /api/security/webauthn/{id} with a step-up token.
func (c fidoClient) deleteKey(credRowID, stepUp string) (int, []byte) {
	c.t.Helper()
	rr := doFidoJSON(c.t, c.srv, http.MethodDelete, "/api/security/webauthn/"+credRowID,
		map[string]any{"step_up_token": stepUp}, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{c.cookie})
	return rr.Code, rr.Body.Bytes()
}

func recoveryStepUp(t *testing.T, c fidoClient, rk string) string {
	t.Helper()
	code, body := c.post("/api/security/step-up", map[string]any{"method": "recovery", "recovery_key": rk})
	var su model.StepUpVerifyResponse
	mustDecode(t, code, http.StatusOK, body, &su, "recovery step-up")
	return su.StepUpToken
}

func credRowID(t *testing.T, st model.Store, key *fidoKey) string {
	t.Helper()
	c, err := st.GetWebAuthnCredentialByCredID(context.Background(), key.credIDB64())
	if err != nil {
		t.Fatalf("GetWebAuthnCredentialByCredID: %v", err)
	}
	return c.ID
}

// Once a Vault exists, a login-only step-up grant cannot remove any key, and
// the last Vault-wrapped key cannot be removed while encrypted Pods exist even
// though a login-only passkey remains.
func TestDeleteWebAuthnRequiresVaultStepUpAndKeepsLastVaultKey(t *testing.T) {
	st, srv := newFidoTestServer(t)
	vaultKey, loginOnly := newFidoKey(t), newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("33333333333333333333333333333333"))
	fin, cookie := bootstrapEnroll(t, st, srv, vaultKey, prf)
	rk, _ := fin["recovery_key"].(string)
	if rk == "" {
		t.Fatalf("bootstrap = %v", fin)
	}
	enrollWithToken(t, st, srv, loginOnly, "", "enroll", "ryan")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	vaultID, loginID := credRowID(t, st, vaultKey), credRowID(t, st, loginOnly)

	// A login-only grant (no Vault key).
	var b secBeginResp
	code, body := c.post("/api/security/webauthn/authenticate/begin", map[string]any{"purpose": "step_up"})
	mustDecode(t, code, http.StatusOK, body, &b, "authenticate/begin step_up")
	code, body = c.post("/api/security/step-up", map[string]any{
		"method": "webauthn", "challenge_id": b.ChallengeID,
		"credential": loginOnly.assertionPayload(t, b.challenge(), 1, 0x01|0x04),
	})
	var su model.StepUpVerifyResponse
	mustDecode(t, code, http.StatusOK, body, &su, "login-only step-up")

	for _, id := range []string{vaultID, loginID} {
		if code, body := c.deleteKey(id, su.StepUpToken); code != http.StatusForbidden {
			t.Fatalf("delete %s with login-only grant code=%d body=%s, want 403", id, code, body)
		}
	}
	if code, body := c.deleteKey(vaultID, ""); code != http.StatusForbidden {
		t.Fatalf("delete without grant code=%d body=%s, want 403", code, body)
	}

	// An encrypted Pod: the only Vault-wrapped key cannot go, even with a Vault grant.
	if _, err := st.CreatePod(context.Background(), model.Pod{
		OwnerUserID: user, CreatedBy: user, Slug: "secret", DisplayName: "Secret",
		Encrypted: true, AutoLockSeconds: 3600,
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	vtok := recoveryStepUp(t, c, rk)
	if code, body := c.deleteKey(vaultID, vtok); code != http.StatusBadRequest {
		t.Fatalf("delete last Vault key with encrypted Pods code=%d body=%s, want 400", code, body)
	}
	if _, err := st.GetWebAuthnCredentialByCredID(context.Background(), vaultKey.credIDB64()); err != nil {
		t.Fatal("last Vault key was removed")
	}

	// The login-only key can go with a Vault grant (the Vault key still logs in).
	if code, body := c.deleteKey(loginID, vtok); code != http.StatusNoContent {
		t.Fatalf("delete login-only key with Vault grant code=%d body=%s, want 204", code, body)
	}
	if vcfg, _ := st.GetVaultConfig(context.Background(), user); vcfg == nil {
		t.Fatal("Vault removed while a Vault key and encrypted Pods remain")
	}
	if code, body := c.deleteKey("no-such-key", vtok); code != http.StatusNotFound {
		t.Fatalf("delete unknown key code=%d body=%s, want 404", code, body)
	}
}

// With a backup Vault key and no encrypted Pods, a Vault grant removes a Vault
// key; removing the last Vault-wrapped key (only login-only keys left) drops
// the Vault.
func TestDeleteWebAuthnLastVaultKeyWithoutPodsDropsVault(t *testing.T) {
	st, srv := newFidoTestServer(t)
	vaultKey, loginOnly := newFidoKey(t), newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("44444444444444444444444444444444"))
	fin, cookie := bootstrapEnroll(t, st, srv, vaultKey, prf)
	rk, _ := fin["recovery_key"].(string)
	enrollWithToken(t, st, srv, loginOnly, "", "enroll", "ryan")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")

	if code, body := c.deleteKey(credRowID(t, st, vaultKey), recoveryStepUp(t, c, rk)); code != http.StatusNoContent {
		t.Fatalf("delete Vault key code=%d body=%s, want 204", code, body)
	}
	if vcfg, _ := st.GetVaultConfig(context.Background(), user); vcfg != nil {
		t.Fatalf("Vault kept with no Vault key and no encrypted Pods: %+v", vcfg)
	}
}

func newProxyTestServer(t *testing.T) (model.Store, *server.Server) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Config{
		AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User",
		WebAuthnRPID: fidoRPID, WebAuthnOrigin: fidoOrigin, MaxBotHops: 12,
	}
	return st, server.New(server.Deps{
		Cfg: cfg, Store: st, Vault: vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
}

// Two first-key enrollments that both began before either finished, finished
// at the same time: exactly one creates the Vault; the other is refused and
// the winner's Vault and recovery key stay intact.
func TestConcurrentFirstKeyEnrollmentCannotOverwriteVault(t *testing.T) {
	for round := 0; round < 10; round++ {
		st, srv := newProxyTestServer(t)
		user := fmt.Sprintf("alice%d", round)
		hdr := map[string]string{"X-Forwarded-User": user, "Origin": fidoOrigin}
		const n = 2
		keys := make([]*fidoKey, n)
		prfs := make([]string, n)
		begins := make([]secBeginResp, n)
		for i := range keys {
			keys[i] = newFidoKey(t)
			prfs[i] = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%032d", i+1)))
			rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "Key"}, hdr, nil)
			mustDecode(t, rr.Code, http.StatusOK, rr.Body.Bytes(), &begins[i], "register/begin")
		}
		codes := make([]int, n)
		bodies := make([][]byte, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range keys {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				body := map[string]any{
					"challenge_id": begins[i].ChallengeID, "name": "Key", "prf_output": prfs[i],
					"credential": keys[i].registrationPayload(t, begins[i].challenge()),
				}
				<-start
				rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/webauthn/register/finish", body, hdr, nil)
				codes[i], bodies[i] = rr.Code, rr.Body.Bytes()
			}(i)
		}
		close(start)
		wg.Wait()

		winner := -1
		for i := range codes {
			if codes[i] == http.StatusCreated {
				if winner >= 0 {
					t.Fatalf("round %d: both enrollments created a Vault: %s / %s", round, bodies[0], bodies[1])
				}
				winner = i
				continue
			}
			// The loser either raced into the Vault-exists check (409) or saw
			// the Vault already and needed a Vault step-up (403).
			if codes[i] != http.StatusConflict && codes[i] != http.StatusForbidden {
				t.Fatalf("round %d: loser code=%d body=%s", round, codes[i], bodies[i])
			}
			if _, err := st.GetWebAuthnCredentialByCredID(context.Background(), keys[i].credIDB64()); err == nil {
				t.Fatalf("round %d: losing key was stored", round)
			}
		}
		if winner < 0 {
			t.Fatalf("round %d: no enrollment succeeded: %d %s / %d %s", round, codes[0], bodies[0], codes[1], bodies[1])
		}
		var fin model.WebAuthnFinishRegisterResponse
		if err := json.Unmarshal(bodies[winner], &fin); err != nil {
			t.Fatal(err)
		}
		// Proxy mode: the key is not a login passkey, so check the slots directly.
		vcfg, err := st.GetVaultConfig(context.Background(), user)
		if err != nil || vcfg == nil {
			t.Fatalf("round %d: vault config %v %v", round, vcfg, err)
		}
		stored, err := st.GetWebAuthnCredentialByCredID(context.Background(), keys[winner].credIDB64())
		if err != nil {
			t.Fatal(err)
		}
		viaPRF, err := vault.UnwrapVaultKeyWithPRF(user, stored.CredentialIDB64, prfs[winner], stored.WrappedKey)
		if err != nil {
			t.Fatalf("round %d: winner PRF slot: %v", round, err)
		}
		viaRK, err := vault.UnwrapVaultKeyWithRecovery(user, fin.RecoveryKey, vcfg.RecoverySaltB64, vcfg.RecoveryWrappedKey)
		if err != nil {
			t.Fatalf("round %d: winner recovery key no longer opens the Vault: %v", round, err)
		}
		if string(viaPRF) != string(viaRK) {
			t.Fatalf("round %d: PRF and recovery slots unwrap different Vault keys", round)
		}
	}
}

// fido mode requires user verification for Security enrollment. A 1-touch
// create() that returns a PRF output but did not verify the user (UV=0, e.g. a
// key without a PIN prompt) must not finalize: register/finish stages it and
// asks for a 2nd-touch activation with UV required, and only that activation
// stores the key and creates the Vault.
func TestFidoOneTouchPRFWithoutUVForcesSecondTouch(t *testing.T) {
	st, srv := newFidoTestServer(t)
	passkey := newFidoKey(t)
	_, cookie := bootstrapEnroll(t, st, srv, passkey, "")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	tok := loginOnlyStepUp(t, c, passkey, 1)

	var rb secBeginResp
	code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey", "step_up_token": tok})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin")
	if uv := authenticatorSelection(t, rb.PublicKey)["userVerification"]; uv != "required" {
		t.Fatalf("register/begin userVerification = %v, want required", uv)
	}

	yubi := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("55555555555555555555555555555555"))
	cd, att := yubi.buildRegistrationFlags(t, rb.challenge(), 0x01|0x40) // UP | AT, no UV
	var fin model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "YubiKey", "step_up_token": tok, "prf_output": prf,
		"credential": map[string]any{
			"id": yubi.credIDB64(), "raw_id": yubi.credIDB64(), "type": "public-key",
			"client_data_json": cd, "attestation_object": att, "transports": []string{"usb"},
		},
	})
	mustDecode(t, code, http.StatusOK, body, &fin, "register/finish (PRF, UV=0)")
	pk, _ := fin.PublicKey.(map[string]any)
	if !fin.ActivationRequired || fin.PendingID == "" || fin.ChallengeID == "" || pk["userVerification"] != "required" {
		t.Fatalf("finish = %+v, want a UV-required 2nd-touch activation", fin)
	}
	if fin.Credential != nil || fin.RecoveryKey != "" {
		t.Fatalf("finish finalized a UV=0 enrollment: %+v", fin)
	}
	if _, err := st.GetWebAuthnCredentialByCredID(context.Background(), yubi.credIDB64()); err == nil {
		t.Fatal("UV=0 key stored before activation")
	}
	if vcfg, _ := st.GetVaultConfig(context.Background(), user); vcfg != nil {
		t.Fatal("Vault created from a UV=0 create()")
	}

	chal, _ := pk["challenge"].(string)
	var done model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/activate", map[string]any{
		"pending_id": fin.PendingID, "challenge_id": fin.ChallengeID, "prf_output": prf, "step_up_token": tok,
		"credential": yubi.assertionPayload(t, chal, 1, 0x01|0x04),
	})
	mustDecode(t, code, http.StatusCreated, body, &done, "register/activate UV=1")
	if done.RecoveryKey == "" {
		t.Fatalf("activate = %+v, want the Vault created", done)
	}
	assertVaultUnlockable(t, st, user, yubi, prf, done.RecoveryKey)
}
