// Package push implements zero-dependency Web Push (RFC 8291 + RFC 8188
// aes128gcm) encryption, SSRF-safe UnifiedPush endpoint validation, and the
// asynchronous notification dispatcher used by the actor engine.
package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	webpushInfoPrefix = "WebPush: info\x00"
	cekInfo           = "Content-Encoding: aes128gcm\x00"
	nonceInfo         = "Content-Encoding: nonce\x00"

	recordSize = 4096 // RFC 8188 aes128gcm record size
	keyIDLen   = 65   // uncompressed P-256 point length
	headerLen  = 86   // 16 salt + 4 rs + 1 idlen + 65 keyid
)

// DecodeP256DH decodes a base64url (raw or padded) uncompressed P-256 public
// key, validating that it decodes to 65 bytes starting with 0x04 and parses as
// a valid point on the P-256 curve.
func DecodeP256DH(s string) ([]byte, error) {
	raw, err := decodeBase64URL(s)
	if err != nil {
		return nil, fmt.Errorf("push: invalid p256dh base64url: %w", err)
	}
	if len(raw) != 65 || raw[0] != 0x04 {
		return nil, errors.New("push: p256dh must decode to 65 bytes starting with 0x04")
	}
	if _, err := ecdh.P256().NewPublicKey(raw); err != nil {
		return nil, fmt.Errorf("push: p256dh is not a valid P-256 point: %w", err)
	}
	return raw, nil
}

// DecodeAuthSecret decodes a base64url (raw or padded) 16-byte authentication
// secret.
func DecodeAuthSecret(s string) ([]byte, error) {
	raw, err := decodeBase64URL(s)
	if err != nil {
		return nil, fmt.Errorf("push: invalid auth base64url: %w", err)
	}
	if len(raw) != 16 {
		return nil, errors.New("push: auth must decode to 16 bytes")
	}
	return raw, nil
}

func decodeBase64URL(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// Encrypt encrypts plaintext for a UnifiedPush device using RFC 8291 + RFC 8188
// aes128gcm, generating a fresh ephemeral P-256 keypair and 16-byte salt.
func Encrypt(plaintext, uaPubBytes, authSecret []byte) ([]byte, error) {
	if err := validateAuthAndUAKey(uaPubBytes, authSecret); err != nil {
		return nil, err
	}
	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("push: generate ephemeral key: %w", err)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("push: generate salt: %w", err)
	}
	return encryptWithParams(plaintext, uaPubBytes, authSecret, asPriv, salt)
}

// encryptWithParams performs the deterministic RFC 8291 encryption with an
// explicit ephemeral key and salt (exposed for RFC 8291 Section 5 test-vector
// verification and internal round-trip tests).
func encryptWithParams(plaintext, uaPubBytes, authSecret []byte, asPriv *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if err := validateAuthAndUAKey(uaPubBytes, authSecret); err != nil {
		return nil, err
	}
	if len(salt) != 16 {
		return nil, errors.New("push: salt must be 16 bytes")
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		return nil, fmt.Errorf("push: invalid ua public key: %w", err)
	}
	asPub := asPriv.PublicKey().Bytes()

	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, fmt.Errorf("push: ecdh: %w", err)
	}

	// RFC 8291 key combining: PRK_key = HKDF-Extract(auth_secret, ecdh_secret).
	prkKey := hkdfExtract(authSecret, ecdhSecret)

	// IKM = HKDF-Expand(PRK_key, "WebPush: info" || 0x00 || ua_public || as_public, 32).
	keyInfo := make([]byte, 0, len(webpushInfoPrefix)+65+65)
	keyInfo = append(keyInfo, webpushInfoPrefix...)
	keyInfo = append(keyInfo, uaPubBytes...)
	keyInfo = append(keyInfo, asPub...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)

	// RFC 8188 content encryption key & nonce.
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte(cekInfo), 16)
	nonce := hkdfExpand(prk, []byte(nonceInfo), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// Single record (sequence number 0): plaintext || 0x02 padding delimiter,
	// with an empty AAD, per RFC 8188.
	record := make([]byte, 0, len(plaintext)+1)
	record = append(record, plaintext...)
	record = append(record, 0x02)
	ciphertext := gcm.Seal(nil, nonce, record, nil)

	// RFC 8188 header: salt (16) || rs (4, big-endian) || idlen (1) || keyid (65).
	header := make([]byte, 0, headerLen)
	header = append(header, salt...)
	header = binary.BigEndian.AppendUint32(header, recordSize)
	header = append(header, keyIDLen)
	header = append(header, asPub...)

	out := make([]byte, 0, len(header)+len(ciphertext))
	out = append(out, header...)
	out = append(out, ciphertext...)
	return out, nil
}

func validateAuthAndUAKey(uaPubBytes, authSecret []byte) error {
	if len(authSecret) != 16 {
		return errors.New("push: auth secret must be 16 bytes")
	}
	if len(uaPubBytes) != 65 || uaPubBytes[0] != 0x04 {
		return errors.New("push: ua public key must be a 65-byte uncompressed point")
	}
	return nil
}

// hkdfExtract is HKDF-Extract: HMAC-SHA-256(salt, IKM).
func hkdfExtract(salt, ikm []byte) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

// hkdfExpand is HKDF-Expand. Every caller requests at most 32 bytes (a single
// SHA-256 block), but the multi-block loop is correct for any length.
func hkdfExpand(prk, info []byte, length int) []byte {
	out := make([]byte, 0, length)
	var t []byte
	counter := byte(1)
	for len(out) < length {
		mac := hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{counter})
		t = mac.Sum(nil)
		out = append(out, t...)
		counter++
	}
	return out[:length]
}
