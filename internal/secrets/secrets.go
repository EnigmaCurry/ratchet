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
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// Prefix tags every ciphertext produced by Sealer.Seal so callers can tell
// sealed values apart from empty or unencrypted strings.
const Prefix = "enc:sec:v1:"

const keySize = 32

var (
	// ErrKeyUnavailable is returned when opening sealed data (or loading a
	// corrupt/unreadable/insecure key file, or refusing to re-key when sealed
	// data already exists) and the server secrets key file cannot be used.
	ErrKeyUnavailable = errors.New("secrets: encryption key file unavailable")

	// ErrDecryptFailed is returned when AES-256-GCM authentication fails
	// (wrong key, tampered ciphertext, or mismatched AAD).
	ErrDecryptFailed = errors.New("secrets: failed to decrypt sealed secret")
)

// EndpointAAD builds an unambiguous, length-prefixed authenticated additional
// data string binding a ciphertext to a specific owner, endpoint, and field so
// rows cannot be swapped across users or endpoints even if identifiers contain
// delimiter characters.
func EndpointAAD(ownerUserID, endpointID, field string) []byte {
	return []byte(fmt.Sprintf(
		"llm-secret-v1:%d:%s:%d:%s:%d:%s",
		len(ownerUserID), ownerUserID,
		len(endpointID), endpointID,
		len(field), field,
	))
}

// StoreAAD is EndpointAAD for a secret in another table: column is its table and column, and
// ids name its row and whom that belongs to.
func StoreAAD(column string, ids ...string) []byte {
	aad := fmt.Sprintf("store-secret-v1:%d:%s", len(column), column)
	for _, id := range ids {
		aad += fmt.Sprintf(":%d:%s", len(id), id)
	}
	return []byte(aad)
}

// sealedOverhead is the length of the nonce and the tag of AES-256-GCM.
const sealedOverhead = 12 + 16

// IsSealed reports whether s has the form of what Seal returns: the prefix, and the base64 of
// at least a nonce and a tag. A secret that only begins with the prefix has not.
func IsSealed(s string) bool {
	payload, ok := strings.CutPrefix(s, Prefix)
	raw, err := base64.StdEncoding.DecodeString(payload)
	return ok && err == nil && len(raw) >= sealedOverhead && base64.StdEncoding.EncodeToString(raw) == payload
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
// and atomically created (0700 parent dir, 0600 file via temp+Sync+Link) on
// first Seal if it does not yet exist AND no sealed rows already exist.
// Open never creates a key file: if sealed data exists while the key file is
// missing, unreadable, or has group/other permissions, Open fails closed with
// ErrKeyUnavailable.
type Sealer struct {
	mu            sync.RWMutex
	path          string
	key           []byte
	hasSealedData func() (bool, error)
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

// SetHasSealedDataCheck registers a callback checked before auto-creating a
// brand-new key file on Seal. When the callback reports that sealed data
// already exists (or returns an error), loadOrCreateKey refuses to silently
// re-key and returns ErrKeyUnavailable instead.
func (s *Sealer) SetHasSealedDataCheck(fn func() (bool, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hasSealedData = fn
	s.mu.Unlock()
}

// KeyPath returns the configured key file path (empty for in-memory sealers).
func (s *Sealer) KeyPath() string {
	if s == nil {
		return ""
	}
	return s.path
}

// VerifyKeyIfSealed checks on startup that, if sealed data already exists, the
// key file is present, readable, properly permissioned, and valid. The error says what to do.
func (s *Sealer) VerifyKeyIfSealed() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	check := s.hasSealedData
	s.mu.RUnlock()
	if check == nil {
		return nil
	}
	has, err := check()
	if err != nil {
		return fmt.Errorf("%w: check existing sealed data: %v", ErrKeyUnavailable, err)
	}
	if !has {
		return nil
	}
	if _, err = s.loadExistingKey(); err != nil {
		err = fmt.Errorf("%w. Secrets in the database are sealed with this file: put it back from the backup that was made with the database. If it is gone for good, those secrets are lost and must be entered again, once there is a new file: see \"Lost secrets key\" in docs/setup.md", err)
	}
	return err
}

// Prepare loads the key, or makes the key file as Seal does, so that a later Seal reads
// nothing: neither the file nor, for the check before a new key, the database.
func (s *Sealer) Prepare() error {
	if s == nil {
		return fmt.Errorf("%w: sealer is nil", ErrKeyUnavailable)
	}
	_, err := s.loadOrCreateKey()
	return err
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
// atomically generates and writes a new 0600 key file on first use (refusing
// to auto-create if sealed data already exists).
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

	// Refuse to silently generate a fresh key when sealed ciphertexts already
	// exist (e.g. missing keyfile / unmounted secret volume after restart).
	if s.hasSealedData != nil {
		has, herr := s.hasSealedData()
		if herr != nil {
			return nil, fmt.Errorf("%w: verify existing sealed rows before creating key file: %v", ErrKeyUnavailable, herr)
		}
		if has {
			return nil, fmt.Errorf("%w: key file %q is missing while sealed secrets already exist; refusing to generate a replacement key", ErrKeyUnavailable, s.path)
		}
	}

	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if merr := os.MkdirAll(dir, 0o700); merr != nil {
			return nil, fmt.Errorf("%w: create key directory %q: %v", ErrKeyUnavailable, dir, merr)
		}
	}

	fresh := make([]byte, keySize)
	if _, rerr := io.ReadFull(rand.Reader, fresh); rerr != nil {
		return nil, fmt.Errorf("secrets: generate master key: %w", rerr)
	}

	// Atomic create-exclusive: write + Sync + Close a 0600 temp file in the
	// same directory, then publish with os.Link (fails with os.ErrExist without
	// overwriting if a concurrent creator won the race, and never exposes a
	// 0-byte/partial key file).
	tmp, cerr := os.CreateTemp(dir, ".secrets.key.tmp-*")
	if cerr != nil {
		return nil, fmt.Errorf("%w: create temp key file in %q: %v", ErrKeyUnavailable, dir, cerr)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if cerr := tmp.Chmod(0o600); cerr != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("%w: chmod temp key file: %v", ErrKeyUnavailable, cerr)
	}
	if _, werr := tmp.Write(fresh); werr != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("%w: write temp key file: %v", ErrKeyUnavailable, werr)
	}
	if serr := tmp.Sync(); serr != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("%w: sync temp key file: %v", ErrKeyUnavailable, serr)
	}
	if cerr := tmp.Close(); cerr != nil {
		return nil, fmt.Errorf("%w: close temp key file: %v", ErrKeyUnavailable, cerr)
	}

	if lerr := os.Link(tmpPath, s.path); lerr != nil {
		if errors.Is(lerr, os.ErrExist) {
			// Another process atomically published the complete key file first.
			k, rerr := readKeyFile(s.path)
			if rerr == nil {
				rerr = syncKeyDir(dir)
			}
			if rerr != nil {
				return nil, rerr
			}
			s.key = k
			return s.key, nil
		}
		return nil, fmt.Errorf("%w: publish key file %q: %v", ErrKeyUnavailable, s.path, lerr)
	}
	_ = os.Remove(tmpPath)
	cleanupTmp = false
	if serr := syncKeyDir(dir); serr != nil {
		return nil, serr
	}

	s.key = fresh
	return s.key, nil
}

// syncKeyDir has the disk keep the name of a new key file in dir, and that of dir, which can
// be new too, before anything is sealed with it: a power failure must not leave sealed secrets
// without their key.
func syncKeyDir(dir string) error {
	for _, d := range []string{dir, filepath.Dir(dir)} {
		f, err := os.Open(d)
		if errors.Is(err, os.ErrPermission) { // it need not be readable to hold the file
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: sync key directory: %v", ErrKeyUnavailable, err)
		}
		err = f.Sync()
		_ = f.Close()
		// Some file systems cannot do this for a directory.
		if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
			return fmt.Errorf("%w: sync key directory: %v", ErrKeyUnavailable, err)
		}
	}
	return nil
}

func readKeyFile(path string) ([]byte, error) {
	info, serr := os.Stat(path)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: key file %q does not exist (%w)", ErrKeyUnavailable, path, os.ErrNotExist)
		}
		return nil, fmt.Errorf("%w: stat key file %q: %v", ErrKeyUnavailable, path, serr)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: key file %q is not a regular file", ErrKeyUnavailable, path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("%w: key file %q has insecure permissions %04o (must not be group- or world-accessible; chmod 0600)", ErrKeyUnavailable, path, perm)
	}
	b, err := os.ReadFile(path)
	if err != nil {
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
// secret). Short keys (< 12 chars) return "configured" so hints never reveal
// most of a short secret; keys >= 16 chars reveal prefix+suffix; 12-15 chars
// reveal only the last 4 characters.
func MaskAPIKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) >= 16 {
		return key[:3] + "…" + key[len(key)-4:]
	}
	if len(key) >= 12 {
		return "…" + key[len(key)-4:]
	}
	return "configured"
}

// ScrubSecrets replaces any occurrence of secret values (length >= 6 after
// trimming) — including raw, bare-Bearer, URL-query-escaped, URL-path-escaped,
// JSON-escaped ("\/") and Base64-encoded variants — in text with "[redacted]". Longer candidates
// are replaced first so shared substrings never leave fragments behind.
func ScrubSecrets(text string, secretValues ...string) string {
	if text == "" || len(secretValues) == 0 {
		return text
	}
	seen := make(map[string]struct{}, len(secretValues)*4)
	var candidates []string
	add := func(s string) {
		if len(s) < 6 {
			return
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			candidates = append(candidates, s)
		}
	}
	addWithEncodings := func(s string) {
		if len(s) < 6 {
			return
		}
		add(s)
		add(url.QueryEscape(s))
		add(url.PathEscape(s))
		add(strings.ReplaceAll(s, "/", `\/`)) // as some write it in JSON
		add(base64.StdEncoding.EncodeToString([]byte(s)))
		add(base64.RawStdEncoding.EncodeToString([]byte(s)))
	}
	for _, raw := range secretValues {
		v := strings.TrimSpace(raw)
		if len(v) < 6 {
			continue
		}
		addWithEncodings(v)
		if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
			bare := strings.TrimSpace(v[7:])
			addWithEncodings(bare)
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
