package secrets

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSealerRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "auth", "secrets.key")
	sealer := NewFileSealer(keyPath)

	// Empty plaintext does not create the key file.
	gotEmpty, err := sealer.Seal("", EndpointAAD("u1", "ep1", "api_key"))
	if err != nil {
		t.Fatalf("Seal empty: %v", err)
	}
	if gotEmpty != "" {
		t.Fatalf("expected empty ciphertext, got %q", gotEmpty)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("key file should not be created for empty plaintext")
	}

	aad := EndpointAAD("u1", "ep1", "api_key")
	secret := "sk-live-super-secret-token-9999"
	ct, err := sealer.Seal(secret, aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !IsSealed(ct) {
		t.Fatalf("expected sealed prefix, got %q", ct)
	}
	if strings.Contains(ct, secret) {
		t.Fatalf("ciphertext must not contain plaintext secret")
	}

	// Verify 0600 file permissions and 0700 dir permissions.
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected key file perm 0600, got %04o", perm)
	}
	if info.Size() != 32 {
		t.Fatalf("expected 32-byte key file, got %d", info.Size())
	}
	dirInfo, err := os.Stat(filepath.Dir(keyPath))
	if err != nil {
		t.Fatalf("stat key dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected key dir perm 0700, got %04o", perm)
	}

	// Fresh sealer reading the persisted key file must decrypt cleanly.
	sealer2 := NewFileSealer(keyPath)
	pt, err := sealer2.Open(ct, aad)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if pt != secret {
		t.Fatalf("round-trip mismatch: got %q, want %q", pt, secret)
	}

	// Nonce randomness: sealing same plaintext twice produces distinct ciphertexts.
	ct2, err := sealer.Seal(secret, aad)
	if err != nil {
		t.Fatalf("Seal 2: %v", err)
	}
	if ct == ct2 {
		t.Fatalf("two seals of identical plaintext produced identical ciphertext")
	}
}

func TestSealerRejectsWrongAADAndWrongKey(t *testing.T) {
	k1 := bytes.Repeat([]byte{0x11}, 32)
	k2 := bytes.Repeat([]byte{0x22}, 32)
	s1, err := NewFromKey(k1)
	if err != nil {
		t.Fatalf("NewFromKey k1: %v", err)
	}
	s2, err := NewFromKey(k2)
	if err != nil {
		t.Fatalf("NewFromKey k2: %v", err)
	}

	aad := EndpointAAD("user-a", "ep-1", "api_key")
	ct, err := s1.Seal("sk-test-1234567890", aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Wrong user AAD.
	if _, err := s1.Open(ct, EndpointAAD("user-b", "ep-1", "api_key")); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for wrong user AAD, got %v", err)
	}
	// Wrong endpoint AAD.
	if _, err := s1.Open(ct, EndpointAAD("user-a", "ep-2", "api_key")); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for wrong endpoint AAD, got %v", err)
	}
	// Wrong field AAD.
	if _, err := s1.Open(ct, EndpointAAD("user-a", "ep-1", "headers")); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for wrong field AAD, got %v", err)
	}
	// Wrong key.
	if _, err := s2.Open(ct, aad); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for wrong key, got %v", err)
	}
	// Corrupted ciphertext.
	if _, err := s1.Open(Prefix+"not-valid-base64!!!", aad); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for corrupt base64, got %v", err)
	}
}

func TestOpenMissingOrCorruptKeyFileFailsClosedWithoutCreatingKey(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "auth", "secrets.key")
	s1 := NewFileSealer(keyPath)
	aad := EndpointAAD("u1", "ep1", "api_key")
	ct, err := s1.Seal("sk-secret-value-1234", aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Remove the key file; opening existing sealed data must fail with ErrKeyUnavailable
	// and must NOT create a replacement key file.
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove key file: %v", err)
	}
	s2 := NewFileSealer(keyPath)
	_, err = s2.Open(ct, aad)
	if !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected ErrKeyUnavailable, got %v", err)
	}
	if _, statErr := os.Stat(keyPath); !os.IsNotExist(statErr) {
		t.Fatalf("Open must not create a new key file when missing")
	}

	// Corrupt key file (wrong length).
	if err := os.WriteFile(keyPath, []byte("short"), 0o600); err != nil {
		t.Fatalf("write corrupt key: %v", err)
	}
	s3 := NewFileSealer(keyPath)
	if _, err := s3.Open(ct, aad); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected ErrKeyUnavailable for corrupt key file, got %v", err)
	}
	if _, err := s3.Seal("another-secret", aad); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected ErrKeyUnavailable on Seal with corrupt key file, got %v", err)
	}
}

func TestHexKeyFileSupported(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "mounted.key")
	rawKey := bytes.Repeat([]byte{0xab}, 32)
	if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(rawKey)+"\n"), 0o600); err != nil {
		t.Fatalf("write hex key: %v", err)
	}
	s := NewFileSealer(keyPath)
	aad := EndpointAAD("u1", "ep1", "api_key")
	ct, err := s.Seal("sk-hex-key-test-0001", aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	sRef, _ := NewFromKey(rawKey)
	pt, err := sRef.Open(ct, aad)
	if err != nil {
		t.Fatalf("Open with raw key: %v", err)
	}
	if pt != "sk-hex-key-test-0001" {
		t.Fatalf("unexpected plaintext %q", pt)
	}
}

func TestMaskAPIKeyAndScrubSecrets(t *testing.T) {
	if got := MaskAPIKey(""); got != "" {
		t.Fatalf("MaskAPIKey empty = %q", got)
	}
	if got := MaskAPIKey("short"); got != "configured" {
		t.Fatalf("MaskAPIKey short = %q", got)
	}
	if got := MaskAPIKey("sk-proj-abcdef1234"); got != "sk-…1234" {
		t.Fatalf("MaskAPIKey long = %q", got)
	}

	errText := "upstream 401: invalid api key sk-proj-abcdef1234 and header X-Secret=my-custom-header-token; short=abc"
	scrubbed := ScrubSecrets(errText, "Bearer sk-proj-abcdef1234", "my-custom-header-token", "abc")
	if strings.Contains(scrubbed, "sk-proj-abcdef1234") {
		t.Fatalf("API key leaked after scrub: %q", scrubbed)
	}
	if strings.Contains(scrubbed, "my-custom-header-token") {
		t.Fatalf("header value leaked after scrub: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, "short=abc") {
		t.Fatalf("short (<6) token should not have been scrubbed: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, "[redacted]") {
		t.Fatalf("expected [redacted] marker: %q", scrubbed)
	}
}
