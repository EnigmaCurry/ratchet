package server_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// enrollBackupKey adds key as a backup Vault key with a Vault step-up grant.
func enrollBackupKey(t *testing.T, c fidoClient, key *fidoKey, prf, stepUp string) model.WebAuthnFinishRegisterResponse {
	t.Helper()
	var rb secBeginResp
	code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"name": "Backup", "step_up_token": stepUp})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin (backup)")
	var fin model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "Backup", "prf_output": prf, "step_up_token": stepUp,
		"credential": key.registrationPayload(t, rb.challenge()),
	})
	mustDecode(t, code, http.StatusCreated, body, &fin, "register/finish (backup)")
	return fin
}

func vaultKeyCount(t *testing.T, st model.Store, user string) int {
	t.Helper()
	creds, err := st.ListWebAuthnCredentials(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range creds {
		if c.WrappedKey != "" {
			n++
		}
	}
	return n
}

// Two DELETEs of the last two Vault keys, sent at once with one reusable Vault
// grant while an encrypted Pod exists: at most one may succeed, so a Vault key
// always remains.
func TestConcurrentDeletesKeepLastVaultKey(t *testing.T) {
	for round := 0; round < 30; round++ {
		st, srv := newFidoTestServer(t)
		keyA, keyB := newFidoKey(t), newFidoKey(t)
		prfA := base64.RawURLEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
		prfB := base64.RawURLEncoding.EncodeToString([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
		fin, cookie := bootstrapEnroll(t, st, srv, keyA, prfA)
		rk, _ := fin["recovery_key"].(string)
		c := fidoClient{t: t, srv: srv, cookie: cookie}
		user := userIDOf(t, st, "ryan")
		tok := recoveryStepUp(t, c, rk)
		enrollBackupKey(t, c, keyB, prfB, tok)
		if _, err := st.CreatePod(context.Background(), model.Pod{
			OwnerUserID: user, CreatedBy: user, Slug: "secret", DisplayName: "Secret",
			Encrypted: true, AutoLockSeconds: 3600,
		}); err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		ids := []string{credRowID(t, st, keyA), credRowID(t, st, keyB)}

		codes := make([]int, 2)
		bodies := make([][]byte, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range ids {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				codes[i], bodies[i] = c.deleteKey(ids[i], tok)
			}(i)
		}
		close(start)
		wg.Wait()

		ok := 0
		for i := range codes {
			switch codes[i] {
			case http.StatusNoContent:
				ok++
			case http.StatusBadRequest:
			default:
				t.Fatalf("round %d: delete code=%d body=%s", round, codes[i], bodies[i])
			}
		}
		if ok != 1 {
			t.Fatalf("round %d: %d deletes succeeded (%s / %s), want exactly 1", round, ok, bodies[0], bodies[1])
		}
		if n := vaultKeyCount(t, st, user); n != 1 {
			t.Fatalf("round %d: %d Vault keys left, want 1", round, n)
		}
	}
}

// fido mode: two DELETEs of the last two login passkeys at once (no Vault, one
// reusable grant) leave one login passkey.
func TestConcurrentDeletesKeepLastLoginPasskey(t *testing.T) {
	for round := 0; round < 30; round++ {
		st, srv := newFidoTestServer(t)
		keyA, keyB := newFidoKey(t), newFidoKey(t)
		_, cookie := bootstrapEnroll(t, st, srv, keyA, "")
		enrollWithToken(t, st, srv, keyB, "", "enroll", "ryan")
		c := fidoClient{t: t, srv: srv, cookie: cookie}
		user := userIDOf(t, st, "ryan")
		tok := loginOnlyStepUp(t, c, keyA, 1)
		ids := []string{credRowID(t, st, keyA), credRowID(t, st, keyB)}

		codes := make([]int, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range ids {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				codes[i], _ = c.deleteKey(ids[i], tok)
			}(i)
		}
		close(start)
		wg.Wait()
		ok := 0
		for _, code := range codes {
			if code == http.StatusNoContent {
				ok++
			} else if code != http.StatusBadRequest {
				t.Fatalf("round %d: codes %v", round, codes)
			}
		}
		creds, _ := st.ListWebAuthnCredentials(context.Background(), user)
		if ok != 1 || len(creds) != 1 {
			t.Fatalf("round %d: codes %v, %d keys left; want one delete and one key", round, codes, len(creds))
		}
	}
}

// A Vault grant issued before the Vault was dropped and re-created (same user,
// within the grant's lifetime) carries the old Vault's key: it must not
// authorize enrolling, deleting or enabling a key on the new Vault.
func TestStepUpGrantFromReplacedVaultIsRefused(t *testing.T) {
	st, srv := newFidoTestServer(t)
	ctx := context.Background()
	keyA := newFidoKey(t)
	prfA := base64.RawURLEncoding.EncodeToString([]byte("cccccccccccccccccccccccccccccccc"))
	fin, cookie := bootstrapEnroll(t, st, srv, keyA, prfA)
	rk1, _ := fin["recovery_key"].(string)
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	oldTok := recoveryStepUp(t, c, rk1)

	// The Vault is dropped and a new one created (the session survives).
	if _, _, err := st.(*store.SQLiteStore).AdminResetVault(ctx, user); err != nil {
		t.Fatal(err)
	}
	keyC, keyD := newFidoKey(t), newFidoKey(t)
	prfC := base64.RawURLEncoding.EncodeToString([]byte("dddddddddddddddddddddddddddddddd"))
	fin2, _ := enrollWithToken(t, st, srv, keyC, prfC, "enroll", "ryan")
	rk2, _ := fin2["recovery_key"].(string)
	if rk2 == "" {
		t.Fatalf("re-enroll did not create a new Vault: %v", fin2)
	}
	enrollWithToken(t, st, srv, keyD, "", "enroll", "ryan") // login-only

	if code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"step_up_token": oldTok}); code != http.StatusForbidden {
		t.Fatalf("register/begin with old-Vault grant code=%d body=%s, want 403", code, body)
	}
	if code, body := c.deleteKey(credRowID(t, st, keyD), oldTok); code != http.StatusForbidden {
		t.Fatalf("delete with old-Vault grant code=%d body=%s, want 403", code, body)
	}
	prfD := base64.RawURLEncoding.EncodeToString([]byte("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"))
	if code, _ := enableVault(t, st, srv, cookie, keyD, prfD, oldTok, 1); code != http.StatusForbidden {
		t.Fatalf("enable-vault with old-Vault grant code=%d, want 403", code)
	}

	// A grant for the current Vault still works.
	newTok := recoveryStepUp(t, c, rk2)
	if code, out := enableVault(t, st, srv, cookie, keyD, prfD, newTok, 2); code != http.StatusOK {
		t.Fatalf("enable-vault with current grant code=%d out=%v", code, out)
	}
	if code, body := c.deleteKey(credRowID(t, st, keyD), newTok); code != http.StatusNoContent {
		t.Fatalf("delete with current grant code=%d body=%s, want 204", code, body)
	}
}
