package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// readSignalStore tells of each GetPod that is done, if someone waits for it.
type readSignalStore struct {
	*store.SQLiteStore
	read chan struct{}
}

func (s *readSignalStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	pod, err := s.SQLiteStore.GetPod(ctx, id)
	select {
	case s.read <- struct{}{}:
	default:
	}
	return pod, err
}

// Two unlocks have read an expired Pod, and one of them is doing the rest of its lock. The
// Pod is then given a shorter time, or is deleted.
func TestUnlockOfPodChangedMeanwhile(t *testing.T) {
	const user = "u@example.com"
	for _, deleted := range []bool{false, true} {
		tmp := t.TempDir()
		st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		vt := vault.New()
		st.SetKeyring(vt)
		priv, pub, err := vault.GenerateVaultKeypair()
		if err != nil {
			t.Fatal(err)
		}
		prfSalt, _ := vault.GeneratePRFSalt()
		recovery, _ := vault.GenerateRecoveryKey()
		salt, wrapped, err := vault.WrapVaultKeyWithRecovery(priv, user, recovery)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveVaultConfig(t.Context(), model.VaultConfig{User: user, PublicKeyB64: pub, PRFSaltB64: prfSalt, RecoverySaltB64: salt, RecoveryWrappedKey: wrapped}); err != nil {
			t.Fatal(err)
		}
		dek, _ := vault.GenerateDEK()
		sealed, err := vault.SealPodDEKToPublicKey(pub, "p", dek)
		if err != nil {
			t.Fatal(err)
		}
		pod, err := st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p", CreatedBy: user, Encrypted: true, EncryptedDEK: sealed, AutoLockSeconds: 3600})
		if err != nil {
			t.Fatal(err)
		}
		signals := &readSignalStore{SQLiteStore: st, read: make(chan struct{})}
		cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Auth-Request-Email", DataDir: filepath.Join(tmp, "data")}
		srv := server.New(server.Deps{Cfg: cfg, Store: signals, Sandbox: newFakeSandbox(), Actor: &fakeActor{st: st}, Vault: vt,
			AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext})
		do := func(method, path string, body any) *httptest.ResponseRecorder {
			b, _ := json.Marshal(body)
			req := httptest.NewRequest(method, "/api/pods/p"+path, bytes.NewReader(b))
			req.Header.Set("X-Auth-Request-Email", user)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			return rec
		}
		inLock, goOn := make(chan struct{}), make(chan struct{})
		vt.StartAutoLocker(t.Context(), time.Hour, func(string) error {
			close(inLock)
			<-goOn
			return nil
		})
		vt.UnlockPodWithDEK(pod, dek)
		vt.UpdatePodAutoLock("p", 1)
		time.Sleep(1100 * time.Millisecond) // the Vault has only the real clock

		answers := make(chan *httptest.ResponseRecorder, 2)
		unlock := func() {
			answers <- do(http.MethodPost, "/unlock", model.UnlockPodRequest{Method: "recovery", RecoveryKey: recovery})
		}
		go unlock()
		<-inLock
		go unlock()
		<-signals.read
		if deleted {
			if rec := do(http.MethodDelete, "", model.DeletePodRequest{Method: "recovery", RecoveryKey: recovery}); rec.Code != http.StatusNoContent {
				t.Errorf("delete: %d %s", rec.Code, rec.Body)
			}
		} else if rec := do(http.MethodPut, "", map[string]any{"auto_lock_seconds": 120}); rec.Code != http.StatusOK {
			t.Errorf("shorter time: %d %s", rec.Code, rec.Body)
		}
		close(goOn)
		for range 2 {
			rec := <-answers
			var got model.UnlockPodResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if deleted {
				if rec.Code != http.StatusNotFound {
					t.Errorf("unlock of the deleted Pod: %d %s", rec.Code, rec.Body)
				}
			} else if rec.Code != http.StatusOK || got.UnlockedUntil == nil || time.Until(*got.UnlockedUntil) > 2*time.Minute {
				t.Errorf("unlock with a shorter time: %d %s", rec.Code, rec.Body)
			}
		}
		_, usable := vt.PeekPodDEK("p")
		if s := vt.PodAutoLockSeconds(pod); usable == deleted || !deleted && s != 120 {
			t.Errorf("deleted %v: usable %v, locks after %d s", deleted, usable, s)
		}
	}
}
