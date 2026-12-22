// Package secrets provides authenticated at-rest encryption (AES-256-GCM) for
// server-usable account secrets (such as per-user LLM API keys and custom
// headers) backed by a 0600 server key file, plus secret redaction helpers.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Prefix tags every ciphertext produced by Sealer.Seal so callers can tell
// sealed values apart from empty or unencrypted strings.
const Prefix = "enc:sec:v1:"

const keySize = 32

var (
	// ErrKeyUnavailable is returned when opening sealed data (or loading a
	// corrupt/unreadable key file) and the server secrets key file is missing,
	// unreadable, or invalid.
	ErrKeyUnavailable = errors.New("secrets: encryption key file unavailable")

	// ErrDecryptFailed is returned when AES-256-GCM authentication fails
	// (wrong key, tampered ciphertext, or mismatched AAD).
	ErrDecryptFailed = errors.New("secrets: failed to decrypt sealed secret")
)

// EndpointAAD builds the authenticated additional data binding a ciphertext to
// a specific owner, endpoint, and field so rows cannot be swapped across users
// or endpoints.
func EndpointAAD(ownerUserID, endpointID, field string) []byte {
	return []byte("llm-secret-v1:" + ownerUserID + ":" + endpointID + ":" + field)
}

// IsSealed reports whether s carries the sealed ciphertext prefix.
func IsSealed(s string) bool {
	return strings.HasPrefix(s, Prefix)
}

// ResolveKeyPath returns the effective path for the server secrets key file:
// explicit RATCHET_SECRETS_KEY_FILE when non-empty, otherwise
// <dataDir>/auth/secrets.key.
func ResolveKeyPath(explicitPath, dataDir string) string {
	if p := strings.TrimSpace(explicitPath); p != "" {
		return p
	}
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "auth", "secrets.key")
}

// Sealer encrypts and decrypts secrets using a 32-byte AES-256-GCM key.
// When created with NewFileSealer, the key file is lazily loaded on first use
// and created (0700 parent dir, 0600 file) on first Seal if it does not yet
// exist. Open never creates a key file: if sealed data exists while the key
// file is missing or unreadable, Open fails closed with ErrKeyUnavailable.
type Sealer struct {
	mu   sync.RWMutex
	path string
	key  []byte
}

// NewFileSealer constructs a Sealer backed by keyPath.
func NewFileSealer(keyPath string) *Sealer {
	return &Sealer{path: strings.TrimSpace(keyPath)}
}

// NewFromKey constructs an in-memory Sealer from an explicit 32-byte key (used
// in unit tests).
func NewFromKey(key []byte) (*Sealer, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("secrets: key must be %d bytes", keySize)
	}
	cp := make([]byte, keySize)
	copy(cp, key)
	return &Sealer{key: cp}, nil
}

// KeyPath returns the configured key file path (empty for in-memory sealers).
func (s *Sealer) KeyPath() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Seal encrypts plaintext with AES-256-GCM bound to aad and returns a prefixed
// string ("enc:sec:v1:..."). Empty plaintext returns "" without touching the
// key file.
func (s *Sealer) Seal(plaintext string, aad []byte) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if s == nil {
		return "", fmt.Errorf("%w: sealer is nil", ErrKeyUnavailable)
	}
	key, err := s.loadOrCreateKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("secrets: init cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secrets: init gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("secrets: generate nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return Prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decrypts a ciphertext produced by Seal, authenticating aad. Empty
// ciphertext returns "" without touching the key file.
func (s *Sealer) Open(ciphertext string, aad []byte) (string, error) {
	if ciphertext == "" {
		return "", nil
	}
	if s == nil {
		return "", fmt.Errorf("%w: sealer is nil", ErrKeyUnavailable)
	}
	if !strings.HasPrefix(ciphertext, Prefix) {
		return "", fmt.Errorf("%w: unrecognized ciphertext format", ErrDecryptFailed)
	}
	key, err := s.loadExistingKey()
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, Prefix))
	if err != nil {
		return "", fmt.Errorf("%w: invalid base64 payload", ErrDecryptFailed)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("secrets: init cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secrets: init gcm: %w", err)
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("%w: ciphertext truncated", ErrDecryptFailed)
	}
	nonce := raw[:gcm.NonceSize()]
	ct := raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return "", ErrDecryptFailed
	}
	return string(pt), nil
}

// loadExistingKey returns the cached key or reads it from disk without creating
// a new key file.
func (s *Sealer) loadExistingKey() ([]byte, error) {
	s.mu.RLock()
	if len(s.key) == keySize {
		k := s.key
		s.mu.RUnlock()
		return k, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == keySize {
		return s.key, nil
	}
	if s.path == "" {
		return nil, fmt.Errorf("%w: no secrets key path configured", ErrKeyUnavailable)
	}
	k, err := readKeyFile(s.path)
	if err != nil {
		return nil, err
	}
	s.key = k
	return s.key, nil
}

// loadOrCreateKey returns the cached key, loads it from disk if present, or
// atomically generates and writes a new 0600 key file on first use.
func (s *Sealer) loadOrCreateKey() ([]byte, error) {
	s.mu.RLock()
	if len(s.key) == keySize {
		k := s.key
		s.mu.RUnlock()
		return k, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == keySize {
		return s.key, nil
	}
	if s.path == "" {
		return nil, fmt.Errorf("%w: no secrets key path configured", ErrKeyUnavailable)
	}

	k, err := readKeyFile(s.path)
	if err == nil {
		s.key = k
		return s.key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if merr := os.MkdirAll(dir, 0o700); merr != nil {
			return nil, fmt.Errorf("%w: create key directory %q: %v", ErrKeyUnavailable, dir, merr)
		}
	}

	fresh := make([]byte, keySize)
	if _, rerr := io.ReadFull(rand.Reader, fresh); rerr != nil {
		return nil, fmt.Errorf("secrets: generate master key: %w", rerr)
	}

	f, oerr := os.OpenFile(s.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if oerr != nil {
		if errors.Is(oerr, os.ErrExist) {
			// Another process created the key file concurrently; load it.
			k, rerr := readKeyFile(s.path)
			if rerr != nil {
				return nil, rerr
			}
			s.key = k
			return s.key, nil
		}
		return nil, fmt.Errorf("%w: create key file %q: %v", ErrKeyUnavailable, s.path, oerr)
	}
	if _, werr := f.Write(fresh); werr != nil {
		_ = f.Close()
		_ = os.Remove(s.path)
		return nil, fmt.Errorf("%w: write key file %q: %v", ErrKeyUnavailable, s.path, werr)
	}
	if cerr := f.Close(); cerr != nil {
		return nil, fmt.Errorf("%w: close key file %q: %v", ErrKeyUnavailable, s.path, cerr)
	}
	_ = os.Chmod(s.path, 0o600)
	s.key = fresh
	return s.key, nil
}

func readKeyFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: key file %q does not exist (%w)", ErrKeyUnavailable, path, os.ErrNotExist)
		}
		return nil, fmt.Errorf("%w: read key file %q: %v", ErrKeyUnavailable, path, err)
	}
	if len(b) == keySize {
		return b, nil
	}
	// Also accept a 64-character hex-encoded 32-byte key (e.g. from Docker/systemd secret mounts).
	trimmed := strings.TrimSpace(string(b))
	if len(trimmed) == keySize*2 {
		if decoded, herr := hex.DecodeString(trimmed); herr == nil && len(decoded) == keySize {
			return decoded, nil
		}
	}
	return nil, fmt.Errorf("%w: key file %q has invalid length %d (expected %d raw bytes or %d hex chars)", ErrKeyUnavailable, path, len(b), keySize, keySize*2)
}

// MaskAPIKey returns a safe display hint for a stored API key (never the full
// secret), matching the existing image-settings masking convention.
func MaskAPIKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) >= 8 {
		return key[:3] + "…" + key[len(key)-4:]
	}
	return "configured"
}

// ScrubSecrets replaces any occurrence of secret values (length >= 6 after
// trimming) in text with "[redacted]". Longer secrets are replaced first so
// shared substrings never leave fragments behind.
func ScrubSecrets(text string, secretValues ...string) string {
	if text == "" || len(secretValues) == 0 {
		return text
	}
	seen := make(map[string]struct{}, len(secretValues))
	var candidates []string
	for _, raw := range secretValues {
		v := strings.TrimSpace(raw)
		if len(v) < 6 {
			continue
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			candidates = append(candidates, v)
		}
		if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
			bare := strings.TrimSpace(v[7:])
			if len(bare) >= 6 {
				if _, ok := seen[bare]; !ok {
					seen[bare] = struct{}{}
					candidates = append(candidates, bare)
				}
			}
		}
	}
	if len(candidates) == 0 {
		return text
	}
	sort.Slice(candidates, func(i, j int) bool {
		return len(candidates[i]) > len(candidates[j])
	})
	out := text
	for _, c := range candidates {
		out = strings.ReplaceAll(out, c, "[redacted]")
	}
	return out
}
