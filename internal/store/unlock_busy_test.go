package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// Another process writes to the database. An unlock waits for it no longer than its
// request does, and the Pod stays locked.
func TestUnlockEndsWithItsRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ratchet.db")
	st, err := Open(path)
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
	dek, _ := vault.GenerateDEK()
	sealed, err := vault.SealPodDEKToPublicKey(pub, "p", dek)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p", CreatedBy: "u", Encrypted: true, EncryptedDEK: sealed})
	if err != nil {
		t.Fatal(err)
	}

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)
	if _, err := other.Exec(`BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err = vt.UnlockPodWithVaultKeyOrigin(ctx, pod, priv, "", "")
	t.Logf("%v: %v", time.Since(began), err)
	if _, usable := vt.PeekPodDEK("p"); usable || !errors.Is(err, vault.ErrStaysLocked) || time.Since(began) > 10*time.Second {
		t.Errorf("%v after %v, usable %v; want the Pod to stay locked", err, time.Since(began), usable)
	}
	if _, err := other.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if _, err := vt.UnlockPodWithVaultKeyOrigin(t.Context(), pod, priv, "", ""); err != nil {
		t.Error(err)
	}
}
