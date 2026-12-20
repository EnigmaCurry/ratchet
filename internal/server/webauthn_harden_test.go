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
