package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"strings"
)

// EncryptedTextPrefix marks SQLite TEXT columns that hold AES-256-GCM sealed
// ciphertext (base64) rather than plaintext.
const EncryptedTextPrefix = "enc:v1:"

// EncryptedBlobMagic is the 8-byte header prepended to sealed binary blobs
// (spilled tool output and uploaded media) so callers can distinguish
// ciphertext from legacy plaintext files.
var EncryptedBlobMagic = []byte("RPODENC\x01")

// IsEncryptedPodText reports whether a stored TEXT column value is sealed.
func IsEncryptedPodText(s string) bool {
	return strings.HasPrefix(s, EncryptedTextPrefix)
}

// IsEncryptedPodBytes reports whether a stored BLOB file is sealed.
func IsEncryptedPodBytes(b []byte) bool {
	return bytes.HasPrefix(b, EncryptedBlobMagic)
}

// DerivePodDataKey derives a 32-byte AES-256-GCM subkey isolated from the
// Pod's gocryptfs volume key, bound to podID so ciphertext cannot be swapped
// between Pods.
func DerivePodDataKey(dek []byte, podID string) ([]byte, error) {
	if len(dek) != 32 {
		return nil, errors.New("vault: pod data key requires a 32-byte DEK")
	}
	if podID == "" {
		return nil, errors.New("vault: pod data key requires a non-empty podID")
	}
	return hkdfSHA256(dek, nil, []byte("ratchet-pod-data-v1:"+podID)), nil
}

// SealPodText seals a plaintext string for storage in a SQLite TEXT column.
// Empty plaintext round-trips to empty (never encrypted), so NOT NULL DEFAULT ”
// columns stay empty for unencrypted-empty rows.
func SealPodText(dek []byte, podID, scope, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	key, err := DerivePodDataKey(dek, podID)
	if err != nil {
		return "", err
	}
	defer ZeroBytes(key)
	sealed, err := aesGCMSealB64(key, []byte("pod-text-v1:"+podID+":"+scope), []byte(plaintext))
	if err != nil {
		return "", err
	}
	return EncryptedTextPrefix + sealed, nil
}

// OpenPodText unseals a SQLite TEXT column value. Empty and legacy plaintext
// values (written while unlocked before migration) pass through unchanged.
func OpenPodText(dek []byte, podID, scope, stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !IsEncryptedPodText(stored) {
		return stored, nil
	}
	key, err := DerivePodDataKey(dek, podID)
	if err != nil {
		return "", err
	}
	defer ZeroBytes(key)
	pt, err := aesGCMOpenB64(key, []byte("pod-text-v1:"+podID+":"+scope), strings.TrimPrefix(stored, EncryptedTextPrefix))
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// SealPodBytes seals arbitrary binary content (spilled blobs, media) as
// EncryptedBlobMagic || nonce || ciphertextWithTag.
func SealPodBytes(dek []byte, podID, scope string, plain []byte) ([]byte, error) {
	key, err := DerivePodDataKey(dek, podID)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(key)

	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte("pod-bytes-v1:"+podID+":"+scope))

	out := make([]byte, 0, len(EncryptedBlobMagic)+len(nonce)+len(ct))
	out = append(out, EncryptedBlobMagic...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// OpenPodBytes unseals binary content. Legacy plaintext content (without the
// RPODENC magic) passes through unchanged.
func OpenPodBytes(dek []byte, podID, scope string, data []byte) ([]byte, error) {
	if !IsEncryptedPodBytes(data) {
		return data, nil
	}
	key, err := DerivePodDataKey(dek, podID)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(key)

	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	rest := data[len(EncryptedBlobMagic):]
	ns := gcm.NonceSize()
	if len(rest) < ns+gcm.Overhead() {
		return nil, errors.New("vault: encrypted pod bytes too short")
	}
	pt, err := gcm.Open(nil, rest[:ns], rest[ns:], []byte("pod-bytes-v1:"+podID+":"+scope))
	if err != nil {
		return nil, err
	}
	return pt, nil
}
