package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

var recoveryBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

const (
	recoveryPrefix     = "RATCHET-RK-"
	recoveryPBKDF2Iter = 100_000
	p256UncompPubLen   = 65
)

// ZeroBytes overwrites a sensitive byte slice in RAM.
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// GenerateDEK creates a fresh cryptographically random 256-bit volume key.
func GenerateDEK() ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	return dek, nil
}

// GeneratePRFSalt creates a 32-byte random base64url salt for WebAuthn PRF (`hmac-secret`).
func GeneratePRFSalt() (string, error) {
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(salt), nil
}

// GenerateVaultKeypair creates a zero-knowledge P-256 ECDH Vault keypair.
// The private key (32 bytes) is wrapped under WebAuthn PRF and Offline Recovery
// Key slots and then wiped from RAM; only pubB64 (65-byte uncompressed public
// key) is stored in plaintext so new encrypted Pods can wrap their DEKs via ECIES.
func GenerateVaultKeypair() (privBytes []byte, pubB64 string, err error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	rawPriv := priv.Bytes()
	cp := make([]byte, len(rawPriv))
	copy(cp, rawPriv)
	return cp, base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}

// VaultPublicKeyB64 returns the base64 public key (as stored in vault_config)
// of a 32-byte P-256 Vault private key.
func VaultPublicKeyB64(priv []byte) (string, error) {
	k, err := ecdh.P256().NewPrivateKey(priv)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// GenerateRecoveryKey creates a 256-bit high-entropy Offline Recovery Key
// formatted as RATCHET-RK-XXXX-XXXX-... (52 Base32 characters in 13 groups of 4).
func GenerateRecoveryKey() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	defer ZeroBytes(raw)
	enc := recoveryBase32.EncodeToString(raw) // 52 uppercase chars
	var sb strings.Builder
	sb.WriteString(recoveryPrefix)
	for i := 0; i < len(enc); i += 4 {
		if i > 0 {
			sb.WriteByte('-')
		}
		end := i + 4
		if end > len(enc) {
			end = len(enc)
		}
		sb.WriteString(enc[i:end])
	}
	return sb.String(), nil
}

// ParseRecoveryKey normalizes and decodes a formatted 256-bit Offline Recovery Key.
func ParseRecoveryKey(input string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimSpace(input))
	s = strings.NewReplacer("-", "", " ", "", "\n", "", "\r", "", "\t", "").Replace(s)
	s = strings.TrimPrefix(s, "RATCHETRK")
	if len(s) != 52 {
		return nil, errors.New("vault: invalid recovery key length")
	}
	raw, err := recoveryBase32.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("vault: invalid recovery key encoding")
	}
	return raw, nil
}

// WrapVaultKeyWithPRF encrypts the 32-byte Vault private key under a hardware
// security key's 32-byte WebAuthn PRF (`hmac-secret`) output.
func WrapVaultKeyWithPRF(vaultPriv []byte, user, credIDB64, prfOutputB64 string) (string, error) {
	if len(vaultPriv) != 32 {
		return "", errors.New("vault: vault private key must be 32 bytes")
	}
	prfBytes, err := DecodeBase64Loose(prfOutputB64)
	if err != nil || len(prfBytes) < 32 {
		return "", errors.New("vault: invalid WebAuthn PRF output (expected >= 32 bytes)")
	}
	defer ZeroBytes(prfBytes)

	kek := hkdfSHA256(prfBytes, []byte(credIDB64), []byte("ratchet-vault-prf-v1:"+user))
	defer ZeroBytes(kek)

	aad := []byte("ratchet-prf-slot-v1:" + user + ":" + credIDB64)
	return aesGCMSealB64(kek, aad, vaultPriv)
}

// UnwrapVaultKeyWithPRF decrypts the 32-byte Vault private key using a hardware
// security key's 32-byte WebAuthn PRF (`hmac-secret`) output.
func UnwrapVaultKeyWithPRF(user, credIDB64, prfOutputB64, wrappedB64 string) ([]byte, error) {
	if strings.TrimSpace(wrappedB64) == "" {
		return nil, errors.New("vault: hardware key has no PRF encryption slot")
	}
	prfBytes, err := DecodeBase64Loose(prfOutputB64)
	if err != nil || len(prfBytes) < 32 {
		return nil, errors.New("vault: security key did not return WebAuthn PRF output")
	}
	defer ZeroBytes(prfBytes)

	kek := hkdfSHA256(prfBytes, []byte(credIDB64), []byte("ratchet-vault-prf-v1:"+user))
	defer ZeroBytes(kek)

	aad := []byte("ratchet-prf-slot-v1:" + user + ":" + credIDB64)
	pt, err := aesGCMOpenB64(kek, aad, wrappedB64)
	if err != nil {
		return nil, errors.New("vault: failed to unwrap Vault key with WebAuthn PRF output")
	}
	if len(pt) != 32 {
		ZeroBytes(pt)
		return nil, errors.New("vault: corrupted wrapped Vault key")
	}
	return pt, nil
}

// WrapVaultKeyWithRecovery encrypts the 32-byte Vault private key under a
// 256-bit Offline Recovery Key using PBKDF2-HMAC-SHA256 + AES-256-GCM.
func WrapVaultKeyWithRecovery(vaultPriv []byte, user, recoveryKey string) (saltB64, wrappedB64 string, err error) {
	if len(vaultPriv) != 32 {
		return "", "", errors.New("vault: vault private key must be 32 bytes")
	}
	rkBytes, err := ParseRecoveryKey(recoveryKey)
	if err != nil {
		return "", "", err
	}
	defer ZeroBytes(rkBytes)

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", "", err
	}
	kek := pbkdf2SHA256(rkBytes, salt, recoveryPBKDF2Iter, 32)
	defer ZeroBytes(kek)

	aad := []byte("ratchet-recovery-slot-v1:" + user)
	wrapped, err := aesGCMSealB64(kek, aad, vaultPriv)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(salt), wrapped, nil
}

// UnwrapVaultKeyWithRecovery decrypts the 32-byte Vault private key using the
// user's 256-bit Offline Recovery Key.
func UnwrapVaultKeyWithRecovery(user, recoveryKey, saltB64, wrappedB64 string) ([]byte, error) {
	return UnwrapVaultKeyWithRecoveryIter(user, recoveryKey, saltB64, wrappedB64, recoveryPBKDF2Iter)
}

// UnwrapVaultKeyWithRecoveryIter decrypts the 32-byte Vault private key using the
// user's 256-bit Offline Recovery Key and an explicit PBKDF2 iteration count
// (used by exported FIDO archives, which record their `pbkdf2_iter`).
func UnwrapVaultKeyWithRecoveryIter(user, recoveryKey, saltB64, wrappedB64 string, iterations int) ([]byte, error) {
	rkBytes, err := ParseRecoveryKey(recoveryKey)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(rkBytes)

	salt, err := base64.StdEncoding.DecodeString(strings.TrimSpace(saltB64))
	if err != nil || len(salt) < 16 {
		return nil, errors.New("vault: invalid recovery slot salt")
	}
	if iterations <= 0 {
		iterations = recoveryPBKDF2Iter
	}
	kek := pbkdf2SHA256(rkBytes, salt, iterations, 32)
	defer ZeroBytes(kek)

	aad := []byte("ratchet-recovery-slot-v1:" + user)
	pt, err := aesGCMOpenB64(kek, aad, wrappedB64)
	if err != nil {
		return nil, errors.New("vault: invalid offline recovery key")
	}
	if len(pt) != 32 {
		ZeroBytes(pt)
		return nil, errors.New("vault: corrupted recovery slot")
	}
	return pt, nil
}

// SealPodDEKToPublicKey encrypts a Pod's 32-byte DEK to the user's P-256 Vault
// public key using ECIES (ephemeral P-256 ECDH + HKDF-SHA256 + AES-256-GCM).
// Because encryption requires only the public key, new encrypted Pods can be
// provisioned without keeping the Vault private key on the server.
func SealPodDEKToPublicKey(vaultPubB64, podID string, dek []byte) (string, error) {
	if podID == "" {
		return "", errors.New("vault: empty podID")
	}
	if len(dek) != 32 {
		return "", errors.New("vault: pod DEK must be 32 bytes")
	}
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(vaultPubB64))
	if err != nil {
		return "", fmt.Errorf("vault: decode vault public key: %w", err)
	}
	recipientPub, err := ecdh.P256().NewPublicKey(pubRaw)
	if err != nil {
		return "", fmt.Errorf("vault: parse vault public key: %w", err)
	}

	ephPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	ephPubBytes := ephPriv.PublicKey().Bytes() // 65 bytes
	shared, err := ephPriv.ECDH(recipientPub)
	if err != nil {
		return "", err
	}
	defer ZeroBytes(shared)

	aesKey := hkdfSHA256(shared, ephPubBytes, []byte("ratchet-pod-ecies-v1:"+podID))
	defer ZeroBytes(aesKey)

	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, dek, []byte("pod-dek:"+podID))

	envelope := make([]byte, 0, len(ephPubBytes)+len(nonce)+len(ct))
	envelope = append(envelope, ephPubBytes...)
	envelope = append(envelope, nonce...)
	envelope = append(envelope, ct...)
	return base64.StdEncoding.EncodeToString(envelope), nil
}

// UnsealPodDEKWithPrivateKey decrypts a Pod's ECIES-sealed 32-byte DEK using
// the transiently unwrapped 32-byte P-256 Vault private key.
func UnsealPodDEKWithPrivateKey(vaultPrivBytes []byte, podID, sealedB64 string) ([]byte, error) {
	if podID == "" || strings.TrimSpace(sealedB64) == "" {
		return nil, errors.New("vault: missing podID or sealed DEK")
	}
	priv, err := ecdh.P256().NewPrivateKey(vaultPrivBytes)
	if err != nil {
		return nil, fmt.Errorf("vault: invalid vault private key: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealedB64))
	if err != nil {
		return nil, fmt.Errorf("vault: decode ECIES envelope: %w", err)
	}
	if len(raw) < p256UncompPubLen+12+16+32 {
		return nil, errors.New("vault: ECIES envelope too short")
	}
	ephPubBytes := raw[:p256UncompPubLen]
	ephPub, err := ecdh.P256().NewPublicKey(ephPubBytes)
	if err != nil {
		return nil, fmt.Errorf("vault: invalid ephemeral public key: %w", err)
	}
	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(shared)

	aesKey := hkdfSHA256(shared, ephPubBytes, []byte("ratchet-pod-ecies-v1:"+podID))
	defer ZeroBytes(aesKey)

	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	nonce := raw[p256UncompPubLen : p256UncompPubLen+ns]
	ct := raw[p256UncompPubLen+ns:]
	dek, err := gcm.Open(nil, nonce, ct, []byte("pod-dek:"+podID))
	if err != nil {
		return nil, errors.New("vault: failed to decrypt pod DEK")
	}
	if len(dek) != 32 {
		ZeroBytes(dek)
		return nil, errors.New("vault: invalid pod DEK length")
	}
	return dek, nil
}

// hkdfSHA256 implements RFC 5869 HKDF-SHA256 returning a 32-byte key.
func hkdfSHA256(ikm, salt, info []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	extract := hmac.New(sha256.New, salt)
	_, _ = extract.Write(ikm)
	prk := extract.Sum(nil)
	defer ZeroBytes(prk)

	expand := hmac.New(sha256.New, prk)
	_, _ = expand.Write(info)
	_, _ = expand.Write([]byte{0x01})
	return expand.Sum(nil)
}

// pbkdf2SHA256 implements RFC 8018 PBKDF2-HMAC-SHA256.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	numBlocks := (keyLen + sha256.Size - 1) / sha256.Size
	dk := make([]byte, 0, numBlocks*sha256.Size)
	var blockIdx [4]byte
	u := make([]byte, sha256.Size)
	t := make([]byte, sha256.Size)

	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockIdx[:], uint32(block))
		prf := hmac.New(sha256.New, password)
		_, _ = prf.Write(salt)
		_, _ = prf.Write(blockIdx[:])
		u = prf.Sum(u[:0])
		copy(t, u)
		for i := 2; i <= iter; i++ {
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	ZeroBytes(u)
	ZeroBytes(t)
	return dk[:keyLen]
}

func aesGCMSealB64(key, aad, plaintext []byte) (string, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, plaintext, aad)
	return base64.StdEncoding.EncodeToString(ct), nil
}

func aesGCMOpenB64(key, aad []byte, encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	return gcm.Open(nil, raw[:ns], raw[ns:], aad)
}
