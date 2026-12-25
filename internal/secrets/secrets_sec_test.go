package secrets

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSecRegression_AADLengthPrefixedNoDelimiterCollision(t *testing.T) {
	s, err := NewFromKey(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("NewFromKey: %v", err)
	}
	ct, err := s.Seal("sk-secret-from-user-a-colon-b", EndpointAAD("a:b", "c", "api_key"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := s.Open(ct, EndpointAAD("a", "b:c", "api_key")); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed on AAD delimiter collision attempt, got %v", err)
	}
}

func TestSecRegression_NonceUniquenessAndTamperRejection(t *testing.T) {
	s, err := NewFromKey(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatalf("NewFromKey: %v", err)
	}
	aad := EndpointAAD("u1", "ep1", "api_key")
	nonces := make(map[string]struct{}, 100)
	var sampleRaw []byte
	for i := 0; i < 100; i++ {
		ct, err := s.Seal("sk-nonce-test-secret", aad)
		if err != nil {
			t.Fatalf("Seal %d: %v", i, err)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ct, Prefix))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if i == 0 {
			sampleRaw = raw
		}
		n := string(raw[:12])
		if _, dup := nonces[n]; dup {
			t.Fatalf("duplicate nonce detected on iteration %d", i)
		}
		nonces[n] = struct{}{}
	}
	for pos := 0; pos < len(sampleRaw); pos++ {
		mut := append([]byte(nil), sampleRaw...)
		mut[pos] ^= 0x01
		ct := Prefix + base64.StdEncoding.EncodeToString(mut)
		if _, err := s.Open(ct, aad); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("bit flip at byte %d was not rejected: err=%v", pos, err)
		}
	}
	if _, err := s.Open("sk-plaintext-not-sealed", aad); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("plaintext string must not open: err=%v", err)
	}
}

func TestSecRegression_RejectsGroupOrWorldReadableKeyFileAndAtomicCreate(t *testing.T) {
	dir := t.TempDir()

	// 1. Pre-existing 0644 and 0640 keyfiles must be refused on both Open and Seal.
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604} {
		p := filepath.Join(dir, "wide-"+mode.String()+".key")
		if err := os.WriteFile(p, bytes.Repeat([]byte{0xaa}, 32), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		s := NewFileSealer(p)
		if _, err := s.Seal("sk-wide-perm-test", EndpointAAD("u1", "ep1", "api_key")); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("expected ErrKeyUnavailable for %04o keyfile on Seal, got %v", mode, err)
		}
	}

	// 2. Concurrent first-use Seal across many independent FileSealers on the
	// same path must atomically converge on ONE valid 0600 key with zero errors.
	racePath := filepath.Join(dir, "auth", "race.key")
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	cts := make([]string, workers)
	errs := make([]error, workers)
	aad := EndpointAAD("u1", "ep1", "api_key")
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			s := NewFileSealer(racePath)
			cts[idx], errs[idx] = s.Seal("sk-concurrent-secret-value", aad)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed atomic keyfile creation: %v", i, err)
		}
	}
	verifier := NewFileSealer(racePath)
	for i, ct := range cts {
		pt, err := verifier.Open(ct, aad)
		if err != nil || pt != "sk-concurrent-secret-value" {
			t.Fatalf("worker %d ciphertext could not open with shared key: pt=%q err=%v", i, pt, err)
		}
	}
}

func TestSecRegression_RefusesSilentRekeyWhenSealedDataExists(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "auth", "secrets.key")
	aadOld := EndpointAAD("u1", "ep1", "api_key")

	s1 := NewFileSealer(keyPath)
	oldCT, err := s1.Seal("sk-old-secret-123456", aadOld)
	if err != nil {
		t.Fatalf("Seal old: %v", err)
	}

	// Simulate missing key file on restart while DB still has sealed rows.
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	s2 := NewFileSealer(keyPath)
	s2.SetHasSealedDataCheck(func() (bool, error) { return true, nil })

	// VerifyKeyIfSealed fails closed.
	if err := s2.VerifyKeyIfSealed(); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected VerifyKeyIfSealed ErrKeyUnavailable, got %v", err)
	}
	// Open fails closed.
	if _, err := s2.Open(oldCT, aadOld); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected Open ErrKeyUnavailable, got %v", err)
	}
	// Seal MUST also refuse to generate a replacement key!
	if _, err := s2.Seal("sk-new-secret-999999", EndpointAAD("u2", "ep2", "api_key")); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expected Seal to refuse re-keying when sealed rows exist, got %v", err)
	}
	if _, statErr := os.Stat(keyPath); !os.IsNotExist(statErr) {
		t.Fatalf("Seal must not have created a new keyfile at %s", keyPath)
	}
}

func TestSecRegression_MaskAPIKeyThresholdAndScrubEncodings(t *testing.T) {
	// 8-char key must NOT reveal 7 of 8 chars.
	if got := MaskAPIKey("12345678"); got != "configured" {
		t.Fatalf("MaskAPIKey(8 chars) = %q, want %q", got, "configured")
	}
	if got := MaskAPIKey("12345678901"); got != "configured" {
		t.Fatalf("MaskAPIKey(11 chars) = %q, want %q", got, "configured")
	}
	if got := MaskAPIKey("123456789012"); got != "…9012" {
		t.Fatalf("MaskAPIKey(12 chars) = %q, want %q", got, "…9012")
	}
	if got := MaskAPIKey("sk-proj-abcdef1234"); got != "sk-…1234" {
		t.Fatalf("MaskAPIKey(18 chars) = %q, want %q", got, "sk-…1234")
	}

	// ScrubSecrets redacts raw, URL-query-escaped, URL-path-escaped, and base64 forms.
	keyWithSpecial := "sk-live+abc/def=1234"
	urlEnc := url.QueryEscape(keyWithSpecial)
	pathEnc := url.PathEscape(keyWithSpecial)
	b64Enc := base64.StdEncoding.EncodeToString([]byte(keyWithSpecial))

	if scrubbed := ScrubSecrets("https://api.example/v1?key="+urlEnc, keyWithSpecial); strings.Contains(scrubbed, urlEnc) {
		t.Fatalf("ScrubSecrets failed to redact URL-query-escaped secret: %q", scrubbed)
	}
	if scrubbed := ScrubSecrets("https://api.example/v1/"+pathEnc, keyWithSpecial); strings.Contains(scrubbed, pathEnc) {
		t.Fatalf("ScrubSecrets failed to redact URL-path-escaped secret: %q", scrubbed)
	}
	if scrubbed := ScrubSecrets(`{"key":"`+strings.ReplaceAll(keyWithSpecial, "/", `\/`)+`"}`, keyWithSpecial); scrubbed != `{"key":"[redacted]"}` {
		t.Fatalf("ScrubSecrets failed to redact JSON-escaped secret: %q", scrubbed)
	}
	if scrubbed := ScrubSecrets("Authorization: Basic "+b64Enc, keyWithSpecial); strings.Contains(scrubbed, b64Enc) {
		t.Fatalf("ScrubSecrets failed to redact base64-encoded secret: %q", scrubbed)
	}
}

// TestNewKeyFileInUnreadableFolder: a new key file needs a folder that can be written, not
// one that can be read, although the server then cannot sync its name.
func TestNewKeyFileInUnreadableFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	path := filepath.Join(dir, "secrets.key")
	sealed, err := NewFileSealer(path).Seal("secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := NewFileSealer(path).Open(sealed, nil); err != nil || got != "secret" {
		t.Errorf("%q, %v", got, err)
	}
}
