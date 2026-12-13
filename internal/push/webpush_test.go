package push

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func mustB64URL(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode base64url %q: %v", s, err)
	}
	return b
}

// TestRFC8291Section5Vector verifies the exact official RFC 8291 Section 5 test
// vector (applied through our deterministic encryptWithParams).
func TestRFC8291Section5Vector(t *testing.T) {
	plaintext := []byte("When I grow up, I want to be a watermelon")

	asPrivBytes := mustB64URL(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	uaPub := mustB64URL(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	authSecret := mustB64URL(t, "BTBZMqHH6r4Tts7J_aSIgg")
	salt := mustB64URL(t, "DGv6ra1nlYgDCS1FRnbzlw")

	asPriv, err := ecdh.P256().NewPrivateKey(asPrivBytes)
	if err != nil {
		t.Fatalf("parse as_private: %v", err)
	}

	got, err := encryptWithParams(plaintext, uaPub, authSecret, asPriv, salt)
	if err != nil {
		t.Fatalf("encryptWithParams: %v", err)
	}

	// The complete RFC 8291 Section 5 body (header || ciphertext), base64url.
	wantB64 := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	want := mustB64URL(t, wantB64)

	if !bytes.Equal(got, want) {
		t.Fatalf("RFC 8291 vector mismatch\n got: %s\nwant: %s",
			base64.RawURLEncoding.EncodeToString(got), wantB64)
	}
}

// decryptRFC8291 is the receiver-side counterpart used only in tests.
func decryptRFC8291(t *testing.T, ciphertext, uaPrivBytes, authSecret []byte) []byte {
	t.Helper()
	if len(ciphertext) < headerLen+16 {
		t.Fatalf("ciphertext too short: %d", len(ciphertext))
	}
	salt := ciphertext[:16]
	// rs at [16:20], idlen at [20], keyid at [21:21+idlen].
	idlen := int(ciphertext[20])
	if idlen != keyIDLen {
		t.Fatalf("unexpected idlen %d", idlen)
	}
	asPub := ciphertext[21 : 21+idlen]
	body := ciphertext[21+idlen:]

	uaPriv, err := ecdh.P256().NewPrivateKey(uaPrivBytes)
	if err != nil {
		t.Fatalf("parse ua_private: %v", err)
	}
	asPubKey, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		t.Fatalf("parse as_public: %v", err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPubKey)
	if err != nil {
		t.Fatalf("ecdh: %v", err)
	}
	prkKey := hkdfExtract(authSecret, ecdhSecret)
	keyInfo := append([]byte(webpushInfoPrefix), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPub...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte(cekInfo), 16)
	nonce := hkdfExpand(prk, []byte(nonceInfo), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("gcm: %v", err)
	}
	plaintext, err := gcm.Open(nil, nonce, body, nil)
	if err != nil {
		t.Fatalf("gcm open: %v", err)
	}
	if len(plaintext) == 0 || plaintext[len(plaintext)-1] != 0x02 {
		t.Fatalf("missing 0x02 padding delimiter")
	}
	return plaintext[:len(plaintext)-1]
}

// TestRoundTripEncryptDecrypt encrypts an arbitrary payload with a random
// device keypair and decrypts it back, asserting the plaintext matches.
func TestRoundTripEncryptDecrypt(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ua key: %v", err)
	}
	uaPub := uaPriv.PublicKey().Bytes()
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}

	for _, plaintext := range [][]byte{
		[]byte("hello"),
		[]byte(`{"v":1,"kind":"reply","body":"Deployment finished cleanly."}`),
		make([]byte, 3000), // large (but single-record) payload
	} {
		ct, err := Encrypt(plaintext, uaPub, authSecret)
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		got := decryptRFC8291(t, ct, uaPriv.Bytes(), authSecret)
		if !bytes.Equal(got, plaintext) {
			t.Fatalf("round-trip mismatch: got %q want %q", got, plaintext)
		}
	}
}

// TestInvalidKeyRejection verifies malformed keys are rejected before encrypting.
func TestInvalidKeyRejection(t *testing.T) {
	goodAuth := mustB64URL(t, "BTBZMqHH6r4Tts7J_aSIgg")
	goodPub := mustB64URL(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")

	if _, err := DecodeP256DH("not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64 p256dh")
	}
	if _, err := DecodeP256DH(base64.RawURLEncoding.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatal("expected error for 32-byte p256dh")
	}
	// 65 bytes but first byte not 0x04.
	bad := append([]byte{0x05}, make([]byte, 64)...)
	if _, err := DecodeP256DH(base64.RawURLEncoding.EncodeToString(bad)); err == nil {
		t.Fatal("expected error for non-0x04 prefix")
	}
	// 65 bytes, 0x04 prefix, but not on the P-256 curve.
	offCurve := append([]byte{0x04}, make([]byte, 64)...)
	if _, err := DecodeP256DH(base64.RawURLEncoding.EncodeToString(offCurve)); err == nil {
		t.Fatal("expected error for off-curve point")
	}

	if _, err := DecodeAuthSecret(base64.RawURLEncoding.EncodeToString(make([]byte, 8))); err == nil {
		t.Fatal("expected error for 8-byte auth secret")
	}
	if _, err := Encrypt([]byte("x"), goodPub, make([]byte, 8)); err == nil {
		t.Fatal("expected error for 8-byte auth secret in Encrypt")
	}
	if _, err := Encrypt([]byte("x"), make([]byte, 65), goodAuth); err == nil {
		t.Fatal("expected error for zeroed ua public key")
	}
}

// TestPaddedBase64URLAccepted ensures padded base64url decodes too.
func TestPaddedBase64URLAccepted(t *testing.T) {
	raw := make([]byte, 16)
	raw[0] = 0xAA
	padded := base64.URLEncoding.EncodeToString(raw) // includes padding
	got, err := decodeBase64URL(padded)
	if err != nil {
		t.Fatalf("padded decode: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("padded decode mismatch")
	}
}
