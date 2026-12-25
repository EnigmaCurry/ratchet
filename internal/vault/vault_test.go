package vault

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestZeroKnowledgeECIESAndPRFAndRecoveryKeySlots(t *testing.T) {
	const user = "ryan@rymcg.tech"

	// 1. Initialize zero-knowledge Vault P-256 keypair.
	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}

	// 2. Wrap Vault private key under YubiKey #1's 32-byte PRF output.
	prf1 := make([]byte, 32)
	_, _ = rand.Read(prf1)
	prf1B64 := base64.RawURLEncoding.EncodeToString(prf1)
	wrappedPRF1, err := WrapVaultKeyWithPRF(vaultPriv, user, "cred-yubikey-1", prf1B64)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF #1: %v", err)
	}

	// 3. Wrap Vault private key under a 256-bit Offline Recovery Key.
	rk, err := GenerateRecoveryKey()
	if err != nil || !strings.HasPrefix(rk, "RATCHET-RK-") {
		t.Fatalf("GenerateRecoveryKey: rk=%q err=%v", rk, err)
	}
	recSalt, wrappedRec, err := WrapVaultKeyWithRecovery(vaultPriv, user, rk)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithRecovery: %v", err)
	}

	// 4. Wipe vaultPriv from RAM completely!
	ZeroBytes(vaultPriv)

	// 5. Create two encrypted Pods using ONLY vaultPubB64 (no private key on server!).
	dekAlpha, _ := GenerateDEK()
	sealedAlpha, err := SealPodDEKToPublicKey(vaultPubB64, "pod-alpha", dekAlpha)
	if err != nil {
		t.Fatalf("SealPodDEKToPublicKey alpha: %v", err)
	}
	dekBeta, _ := GenerateDEK()
	sealedBeta, err := SealPodDEKToPublicKey(vaultPubB64, "pod-beta", dekBeta)
	if err != nil {
		t.Fatalf("SealPodDEKToPublicKey beta: %v", err)
	}

	// 6. Unlock pod-alpha via YubiKey #1 PRF output.
	unwrapped1, err := UnwrapVaultKeyWithPRF(user, "cred-yubikey-1", prf1B64, wrappedPRF1)
	if err != nil {
		t.Fatalf("UnwrapVaultKeyWithPRF: %v", err)
	}
	gotAlpha, err := UnsealPodDEKWithPrivateKey(unwrapped1, "pod-alpha", sealedAlpha)
	if err != nil || !bytes.Equal(gotAlpha, dekAlpha) {
		t.Fatalf("UnsealPodDEKWithPrivateKey alpha mismatch: err=%v", err)
	}
	// Cross-pod AAD binding must reject using pod-alpha's ECIES envelope for pod-beta.
	if _, err := UnsealPodDEKWithPrivateKey(unwrapped1, "pod-beta", sealedAlpha); err == nil {
		t.Fatal("expected cross-pod ECIES AAD failure")
	}

	// 7. Enroll a Backup YubiKey #2 using unwrapped1, then wipe unwrapped1.
	prf2 := make([]byte, 32)
	_, _ = rand.Read(prf2)
	prf2B64 := base64.RawURLEncoding.EncodeToString(prf2)
	wrappedPRF2, err := WrapVaultKeyWithPRF(unwrapped1, user, "cred-yubikey-2", prf2B64)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF #2: %v", err)
	}
	ZeroBytes(unwrapped1)

	// Wrong PRF output must fail.
	if _, err := UnwrapVaultKeyWithPRF(user, "cred-yubikey-2", prf1B64, wrappedPRF2); err == nil {
		t.Fatal("expected wrong PRF output to fail unwrapping")
	}

	// Backup YubiKey #2 unlocks pod-beta!
	unwrapped2, err := UnwrapVaultKeyWithPRF(user, "cred-yubikey-2", prf2B64, wrappedPRF2)
	if err != nil {
		t.Fatalf("UnwrapVaultKeyWithPRF #2: %v", err)
	}
	gotBeta, err := UnsealPodDEKWithPrivateKey(unwrapped2, "pod-beta", sealedBeta)
	if err != nil || !bytes.Equal(gotBeta, dekBeta) {
		t.Fatalf("Backup YubiKey failed to unseal pod-beta: err=%v", err)
	}
	ZeroBytes(unwrapped2)

	// 8. Offline Recovery Key (even formatted without hyphens/case) unlocks both Pods!
	lowerNoDashes := strings.ToLower(strings.ReplaceAll(rk, "-", " "))
	unwrappedRec, err := UnwrapVaultKeyWithRecovery(user, lowerNoDashes, recSalt, wrappedRec)
	if err != nil {
		t.Fatalf("UnwrapVaultKeyWithRecovery: %v", err)
	}
	gotAlphaRec, err := UnsealPodDEKWithPrivateKey(unwrappedRec, "pod-alpha", sealedAlpha)
	if err != nil || !bytes.Equal(gotAlphaRec, dekAlpha) {
		t.Fatalf("Offline Recovery Key failed to unseal pod-alpha: err=%v", err)
	}
	ZeroBytes(unwrappedRec)

	// Tampered recovery key must fail.
	if _, err := UnwrapVaultKeyWithRecovery(user, rk[:len(rk)-1]+"A", recSalt, wrappedRec); err == nil && !strings.HasSuffix(rk, "A") {
		t.Fatal("expected tampered recovery key to fail")
	}
}

func TestKeyringUnlockFIDOAuthAutoLockAndRestartLock(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	dek, _ := GenerateDEK()
	sealed, err := SealPodDEKToPublicKey(vaultPubB64, "pod-1", dek)
	if err != nil {
		t.Fatalf("SealPodDEKToPublicKey: %v", err)
	}
	pod := model.Pod{
		ID:              "pod-1",
		Slug:            "infra",
		Encrypted:       true,
		EncryptedDEK:    sealed,
		AutoLockSeconds: 12 * 3600, // 12 hours default
	}

	// Fresh Vault (simulating Ratchet startup/restart) -> Pod starts locked.
	if locked, until := v.PodLockState(pod); !locked || until != nil {
		t.Fatalf("expected locked on fresh startup, got locked=%v until=%v", locked, until)
	}
	if _, ok := v.GetPodDEK(pod.ID); ok {
		t.Fatal("expected no DEK in RAM while locked")
	}

	// Unlock into RAM using transiently unwrapped vaultPriv.
	initialUnlock := cur
	until, err := v.UnlockPodWithVaultKey(pod, vaultPriv)
	if err != nil {
		t.Fatalf("UnlockPodWithVaultKey: %v", err)
	}
	ZeroBytes(vaultPriv)
	if !until.Equal(initialUnlock.Add(12 * time.Hour)) {
		t.Fatalf("unlockedUntil = %v, want +12h", until)
	}
	if gotS := v.PodAutoLockSeconds(pod); gotS != 12*3600 {
		t.Fatalf("PodAutoLockSeconds = %d, want %d", gotS, 12*3600)
	}

	// Advance 8 hours and access actively via both GetPodDEK and TouchPod ->
	// activity MUST NOT slide or extend the FIDO auth lockout window!
	cur = cur.Add(8 * time.Hour)
	if got, ok := v.GetPodDEK(pod.ID); !ok || !bytes.Equal(got, dek) {
		t.Fatal("expected DEK available at hour 8")
	}
	v.TouchPod(pod.ID)
	if locked, lsUntil := v.PodLockState(pod); locked || lsUntil == nil || !lsUntil.Equal(initialUnlock.Add(12*time.Hour)) {
		t.Fatalf("expected fixed FIDO auth expiry +12h after activity, got locked=%v until=%v", locked, lsUntil)
	}

	// Advance 2 more hours (hour 10, 2h remaining = <20% of 12h) -> still unlocked.
	cur = cur.Add(2 * time.Hour)
	if locked, _ := v.PodLockState(pod); locked {
		t.Fatal("expected still unlocked 10 hours after FIDO auth")
	}

	// Advance 2 hours + 1s (12h+1s since initial FIDO unlock, despite hour-8 activity) -> SweepExpired auto-locks!
	cur = cur.Add(2*time.Hour + time.Second)
	expired := v.SweepExpired()
	if len(expired) != 1 || expired[0] != "pod-1" {
		t.Fatalf("SweepExpired = %v, want [pod-1]", expired)
	}
	if locked, _ := v.PodLockState(pod); !locked {
		t.Fatal("expected locked 12 hours after FIDO auth regardless of activity")
	}
}

// Minimal CBOR encoder helpers for building synthetic WebAuthn hardware ceremonies in tests.
func cborUint(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{(major << 5) | byte(n)}
	case n <= 0xff:
		return []byte{(major << 5) | 24, byte(n)}
	case n <= 0xffff:
		return []byte{(major << 5) | 25, byte(n >> 8), byte(n)}
	default:
		b := make([]byte, 5)
		b[0] = (major << 5) | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	}
}

func cborNeg(n int) []byte     { return cborUint(1, uint64(-1-n)) }
func cborBstr(b []byte) []byte { return append(cborUint(2, uint64(len(b))), b...) }
func cborTstr(s string) []byte { return append(cborUint(3, uint64(len(s))), s...) }

func TestWebAuthnES256AndEdDSAPRFOptionsAndCeremonies(t *testing.T) {
	const rpID = "ratchet.d.rymcg.tech"
	const origin = "https://ratchet.d.rymcg.tech"

	prfSalt, err := GeneratePRFSalt()
	if err != nil {
		t.Fatalf("GeneratePRFSalt: %v", err)
	}

	// --- 1. ES256 (P-256) hardware key registration + PRF assertion ---
	privEC, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	chalReg, regOpts, err := BuildRegistrationOptions(rpID, "Ratchet", "ryan@rymcg.tech", prfSalt, nil)
	if err != nil {
		t.Fatalf("BuildRegistrationOptions: %v", err)
	}
	if regOpts["extensions"] == nil {
		t.Fatal("expected extensions.prf on registration options")
	}

	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	privEC.PublicKey.X.FillBytes(xBytes)
	privEC.PublicKey.Y.FillBytes(yBytes)

	// COSE_Key map {1:2, 3:-7, -1:1, -2:x, -3:y} + trailing extension CBOR map {"hmac-secret": true}
	var cose bytes.Buffer
	cose.Write(cborUint(5, 5))
	cose.Write(cborUint(0, 1))
	cose.Write(cborUint(0, 2))
	cose.Write(cborUint(0, 3))
	cose.Write(cborNeg(-7))
	cose.Write(cborNeg(-1))
	cose.Write(cborUint(0, 1))
	cose.Write(cborNeg(-2))
	cose.Write(cborBstr(xBytes))
	cose.Write(cborNeg(-3))
	cose.Write(cborBstr(yBytes))
	cose.Write(cborUint(5, 1))
	cose.Write(cborTstr("hmac-secret"))
	cose.Write([]byte{0xf5})

	credID := []byte("yubikey-5c-nfc-cred-001")
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(authFlagUP | authFlagAT | 0x80)
	_ = binary.Write(&authData, binary.BigEndian, uint32(1))
	authData.Write(make([]byte, 16))
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(credID)))
	authData.Write(credID)
	authData.Write(cose.Bytes())

	var attObj bytes.Buffer
	attObj.Write(cborUint(5, 2))
	attObj.Write(cborTstr("fmt"))
	attObj.Write(cborTstr("none"))
	attObj.Write(cborTstr("authData"))
	attObj.Write(cborBstr(authData.Bytes()))

	clientCreate, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": chalReg,
		"origin":    origin,
	})
	enrolled, err := VerifyRegistration(chalReg, rpID, nil, model.WebAuthnRegistrationPayload{
		ID:                base64.RawURLEncoding.EncodeToString(credID),
		RawID:             base64.RawURLEncoding.EncodeToString(credID),
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientCreate),
		AttestationObject: base64.RawURLEncoding.EncodeToString(attObj.Bytes()),
		Transports:        []string{"usb", "nfc"},
	})
	if err != nil {
		t.Fatalf("VerifyRegistration ES256: %v", err)
	}

	chalAuth, authOpts, err := BuildAssertionOptions(rpID, prfSalt, []model.WebAuthnCredential{enrolled})
	if err != nil {
		t.Fatalf("BuildAssertionOptions: %v", err)
	}
	if authOpts["extensions"] == nil {
		t.Fatal("expected extensions.prf on assertion options")
	}
	clientGet, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": chalAuth,
		"origin":    origin,
	})
	var getAuthData bytes.Buffer
	getAuthData.Write(rpHash[:])
	getAuthData.WriteByte(authFlagUP)
	_ = binary.Write(&getAuthData, binary.BigEndian, uint32(2))

	clientHash := sha256.Sum256(clientGet)
	signed := append(append([]byte(nil), getAuthData.Bytes()...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	sigASN1, err := ecdsa.SignASN1(rand.Reader, privEC, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.SignASN1: %v", err)
	}

	newCount, err := VerifyAssertion(chalAuth, rpID, nil, enrolled, model.WebAuthnAssertionPayload{
		ID:                enrolled.CredentialIDB64,
		RawID:             enrolled.CredentialIDB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientGet),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(getAuthData.Bytes()),
		Signature:         base64.RawURLEncoding.EncodeToString(sigASN1),
	})
	if err != nil || newCount != 2 {
		t.Fatalf("VerifyAssertion ES256: count=%d err=%v", newCount, err)
	}

	// Missing UP (no physical touch) MUST be rejected.
	noTouchAuth := append([]byte(nil), getAuthData.Bytes()...)
	noTouchAuth[32] = 0x00
	signedNoTouch := append(append([]byte(nil), noTouchAuth...), clientHash[:]...)
	dNoTouch := sha256.Sum256(signedNoTouch)
	sigNoTouch, _ := ecdsa.SignASN1(rand.Reader, privEC, dNoTouch[:])
	if _, err := VerifyAssertion(chalAuth, rpID, nil, enrolled, model.WebAuthnAssertionPayload{
		ID:                enrolled.CredentialIDB64,
		RawID:             enrolled.CredentialIDB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientGet),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(noTouchAuth),
		Signature:         base64.RawURLEncoding.EncodeToString(sigNoTouch),
	}); err == nil {
		t.Fatal("expected assertion without UP touch flag to be rejected")
	}

	// --- 2. Ed25519 (EdDSA) hardware key registration + assertion ---
	pubEd, privEd, _ := ed25519.GenerateKey(rand.Reader)
	var coseEd bytes.Buffer
	coseEd.Write(cborUint(5, 4))
	coseEd.Write(cborUint(0, 1))
	coseEd.Write(cborUint(0, 1))
	coseEd.Write(cborUint(0, 3))
	coseEd.Write(cborNeg(-8))
	coseEd.Write(cborNeg(-1))
	coseEd.Write(cborUint(0, 6))
	coseEd.Write(cborNeg(-2))
	coseEd.Write(cborBstr(pubEd))

	credEd := []byte("ed25519-key-02")
	var authEd bytes.Buffer
	authEd.Write(rpHash[:])
	authEd.WriteByte(authFlagUP | authFlagAT)
	_ = binary.Write(&authEd, binary.BigEndian, uint32(0))
	authEd.Write(make([]byte, 16))
	_ = binary.Write(&authEd, binary.BigEndian, uint16(len(credEd)))
	authEd.Write(credEd)
	authEd.Write(coseEd.Bytes())

	var attEd bytes.Buffer
	attEd.Write(cborUint(5, 2))
	attEd.Write(cborTstr("fmt"))
	attEd.Write(cborTstr("none"))
	attEd.Write(cborTstr("authData"))
	attEd.Write(cborBstr(authEd.Bytes()))

	enrolledEd, err := VerifyRegistration(chalReg, rpID, nil, model.WebAuthnRegistrationPayload{
		ID:                base64.RawURLEncoding.EncodeToString(credEd),
		RawID:             base64.RawURLEncoding.EncodeToString(credEd),
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientCreate),
		AttestationObject: base64.RawURLEncoding.EncodeToString(attEd.Bytes()),
	})
	if err != nil {
		t.Fatalf("VerifyRegistration EdDSA: %v", err)
	}
	sigEd := ed25519.Sign(privEd, signed)
	if _, err := VerifyAssertion(chalAuth, rpID, nil, enrolledEd, model.WebAuthnAssertionPayload{
		ID:                enrolledEd.CredentialIDB64,
		RawID:             enrolledEd.CredentialIDB64,
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientGet),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(getAuthData.Bytes()),
		Signature:         base64.RawURLEncoding.EncodeToString(sigEd),
	}); err != nil {
		t.Fatalf("VerifyAssertion EdDSA: %v", err)
	}
}

func TestReupPodUnlockAndHardExpiry(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	pod := model.Pod{
		ID:              "pod-reup",
		Slug:            "secret",
		Encrypted:       true,
		AutoLockSeconds: 12 * 3600,
	}
	dek := bytes.Repeat([]byte{0x5a}, 32)
	until := v.UnlockPodWithDEK(pod, dek)
	if !until.Equal(cur.Add(12 * time.Hour)) {
		t.Fatalf("initial until = %v, want +12h", until)
	}

	// 1. Default reset (hours=0) refreshes the sliding window to now + 12h.
	cur = cur.Add(6 * time.Hour)
	until, err := v.ReupPodUnlock(pod, 0)
	if err != nil {
		t.Fatalf("ReupPodUnlock(0): %v", err)
	}
	if !until.Equal(cur.Add(12 * time.Hour)) {
		t.Fatalf("default reset until = %v, want +12h from now", until)
	}

	// 2. +24h extension raises the timeout to 24h and PodLockState preserves it.
	cur = cur.Add(time.Minute)
	until, err = v.ReupPodUnlock(pod, 24*time.Hour)
	if err != nil {
		t.Fatalf("ReupPodUnlock(24h): %v", err)
	}
	if !until.Equal(cur.Add(24 * time.Hour)) {
		t.Fatalf("24h extension until = %v, want +24h", until)
	}
	// PodLockState must NOT overwrite the extended autoLockSeconds back to
	// pod.AutoLockSeconds (12h).
	locked, lsUntil := v.PodLockState(pod)
	if locked {
		t.Fatal("expected unlocked after 24h extension")
	}
	if lsUntil == nil || !lsUntil.Equal(cur.Add(24*time.Hour)) {
		t.Fatalf("PodLockState until = %v, want +24h (preserved extension)", lsUntil)
	}

	// 3. Hard expiry: advance past the 24h window -> ReupPodUnlock returns ErrPodLocked.
	cur = cur.Add(24*time.Hour + time.Second)
	if _, err := v.ReupPodUnlock(pod, 0); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked after hard expiry, got %v", err)
	}
	if _, ok := v.GetPodDEK(pod.ID); ok {
		t.Fatal("expected DEK wiped after hard expiry")
	}

	// 4. Locked (never-unlocked) Pod returns ErrPodLocked immediately.
	fresh := model.Pod{ID: "pod-never", Slug: "x", Encrypted: true, AutoLockSeconds: 12 * 3600}
	if _, err := v.ReupPodUnlock(fresh, 0); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked for never-unlocked pod, got %v", err)
	}
}

func TestPodUnlockOriginAndSetPodUnlockOrigin(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	defer ZeroBytes(vaultPriv)
	dek, _ := GenerateDEK()
	sealed, err := SealPodDEKToPublicKey(vaultPubB64, "pod-origin", dek)
	if err != nil {
		t.Fatalf("SealPodDEKToPublicKey: %v", err)
	}
	pod := model.Pod{
		ID:              "pod-origin",
		Slug:            "secret",
		Encrypted:       true,
		EncryptedDEK:    sealed,
		AutoLockSeconds: 12 * 3600,
	}

	// Fresh Vault -> locked, no origin.
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); unlocked || m != "" || c != "" {
		t.Fatalf("expected locked with empty origin, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}

	// 1. Unlock with origin "webauthn" + cred-a.
	if _, err := v.UnlockPodWithVaultKeyOrigin(t.Context(), pod, vaultPriv, "webauthn", "cred-a"); err != nil {
		t.Fatalf("UnlockPodWithVaultKeyOrigin webauthn: %v", err)
	}
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); !unlocked || m != "webauthn" || c != "cred-a" {
		t.Fatalf("expected webauthn/cred-a unlocked, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}

	// 2. Re-unlock with origin "recovery" (empty cred) overwrites the origin.
	if _, err := v.UnlockPodWithVaultKeyOrigin(t.Context(), pod, vaultPriv, "recovery", ""); err != nil {
		t.Fatalf("UnlockPodWithVaultKeyOrigin recovery: %v", err)
	}
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); !unlocked || m != "recovery" || c != "" {
		t.Fatalf("expected recovery/empty unlocked, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}

	// 3. LockPod wipes the origin.
	if !v.LockPod(pod.ID) {
		t.Fatal("expected LockPod to report true")
	}
	if _, _, unlocked := v.PodUnlockOrigin(pod.ID); unlocked {
		t.Fatal("expected locked after LockPod")
	}

	// 4. DEK-direct unlock (newly created Pod) reports empty origin, then
	//    SetPodUnlockOrigin latches the first verified FIDO2 token.
	v.UnlockPodWithDEK(pod, dek)
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); !unlocked || m != "" || c != "" {
		t.Fatalf("expected empty origin after DEK unlock, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}
	v.SetPodUnlockOrigin(pod.ID, "webauthn", "cred-b")
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); !unlocked || m != "webauthn" || c != "cred-b" {
		t.Fatalf("expected webauthn/cred-b after SetPodUnlockOrigin, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}

	// 5. Expiry wipes the entry (and its origin) from RAM.
	cur = cur.Add(12*time.Hour + time.Second)
	if m, c, unlocked := v.PodUnlockOrigin(pod.ID); unlocked || m != "" || c != "" {
		t.Fatalf("expected expired entry wiped, got method=%q cred=%q unlocked=%v", m, c, unlocked)
	}
	if _, ok := v.GetPodDEK(pod.ID); ok {
		t.Fatal("expected DEK wiped after expiry")
	}
}

func TestLazyExpiryStillSweptAndClearedByLockOrUnlock(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	defer ZeroBytes(vaultPriv)
	dek, _ := GenerateDEK()
	sealed, err := SealPodDEKToPublicKey(vaultPubB64, "pod-lazy", dek)
	if err != nil {
		t.Fatalf("SealPodDEKToPublicKey: %v", err)
	}
	pod := model.Pod{
		ID:              "pod-lazy",
		Slug:            "lazy",
		Encrypted:       true,
		EncryptedDEK:    sealed,
		AutoLockSeconds: 60,
	}

	// 1. Every lazy-expiry touchpoint (PodLockState, GetPodDEK, PeekPodDEK,
	//    TouchPod, PodUnlockOrigin, ReupPodUnlock) must record the Pod for
	//    SweepExpired() rather than starving StartAutoLocker's onLock callback.
	lazyChecks := []struct {
		name  string
		touch func()
	}{
		{
			name: "PodLockState",
			touch: func() {
				if locked, _ := v.PodLockState(pod); !locked {
					t.Fatal("PodLockState: expected locked after TTL")
				}
			},
		},
		{
			name: "GetPodDEK",
			touch: func() {
				if _, ok := v.GetPodDEK(pod.ID); ok {
					t.Fatal("GetPodDEK: expected locked after TTL")
				}
			},
		},
		{
			name: "PeekPodDEK",
			touch: func() {
				if _, ok := v.PeekPodDEK(pod.ID); ok {
					t.Fatal("PeekPodDEK: expected locked after TTL")
				}
			},
		},
		{
			name:  "TouchPod",
			touch: func() { v.TouchPod(pod.ID) },
		},
		{
			name: "PodUnlockOrigin",
			touch: func() {
				if _, _, unlocked := v.PodUnlockOrigin(pod.ID); unlocked {
					t.Fatal("PodUnlockOrigin: expected locked after TTL")
				}
			},
		},
		{
			name: "ReupPodUnlock",
			touch: func() {
				if _, rerr := v.ReupPodUnlock(pod, 0); rerr != model.ErrPodLocked {
					t.Fatalf("ReupPodUnlock: expected ErrPodLocked, got %v", rerr)
				}
			},
		},
	}

	for _, tc := range lazyChecks {
		v.UnlockPodWithDEK(pod, dek)
		cur = cur.Add(61 * time.Second)
		tc.touch()
		// Touch multiple times after expiry to verify SweepExpired deduplicates.
		_, _ = v.PodLockState(pod)
		_, _ = v.GetPodDEK(pod.ID)

		swept := v.SweepExpired()
		if len(swept) != 1 || swept[0] != pod.ID {
			t.Fatalf("%s: SweepExpired = %v, want [%s]", tc.name, swept, pod.ID)
		}
		if again := v.SweepExpired(); len(again) != 1 {
			t.Fatalf("%s: second SweepExpired = %v, want [%s] until its lock is finished", tc.name, again, pod.ID)
		}
		v.lockExpired(t.Context()).Wait()
		if again := v.SweepExpired(); len(again) != 0 {
			t.Fatalf("%s: SweepExpired after the lock = %v, want empty", tc.name, again)
		}
	}

	// 2. Concurrent expiry of a lazily-expired pod and an untouched expired pod
	//    returns both deduplicated in a single SweepExpired call.
	pod2 := model.Pod{ID: "pod-untouched", Slug: "untouched", Encrypted: true, AutoLockSeconds: 60}
	v.UnlockPodWithDEK(pod, dek)
	v.UnlockPodWithDEK(pod2, dek)
	cur = cur.Add(61 * time.Second)
	_, _ = v.PodLockState(pod) // lazy-expires pod only
	sweptBoth := v.SweepExpired()
	if len(sweptBoth) != 2 {
		t.Fatalf("SweepExpired both = %v, want 2 pods", sweptBoth)
	}
	v.lockExpired(t.Context()).Wait()

	// 3. Explicit LockPod leaves the rest of the lock to be done, whether called
	//    before or after a lazy-expiry check, and ForgetPod does not.
	v.UnlockPodWithDEK(pod, dek)
	if !v.LockPod(pod.ID) {
		t.Fatal("expected LockPod true while unlocked")
	}
	cur = cur.Add(61 * time.Second)
	if swept := v.SweepExpired(); len(swept) != 1 {
		t.Fatalf("SweepExpired after explicit LockPod = %v, want [%s]", swept, pod.ID)
	}
	v.ForgetPod(pod.ID)
	if swept := v.SweepExpired(); len(swept) != 0 {
		t.Fatalf("SweepExpired after ForgetPod = %v, want empty", swept)
	}

	v.UnlockPodWithDEK(pod, dek)
	cur = cur.Add(61 * time.Second)
	_, _ = v.PodLockState(pod) // moves pod.ID to v.due
	if v.LockPod(pod.ID) {
		t.Fatal("expected LockPod false after lazy expiry")
	}
	if swept := v.SweepExpired(); len(swept) != 1 {
		t.Fatalf("SweepExpired after lazy expiry + explicit LockPod = %v, want [%s]", swept, pod.ID)
	}
	v.ForgetPod(pod.ID)
	if swept := v.SweepExpired(); len(swept) != 0 {
		t.Fatalf("SweepExpired after lazy expiry + ForgetPod = %v, want empty", swept)
	}

	// 4. Re-unlocking (via UnlockPodWithDEK or UnlockPodWithVaultKey) after lazy
	//    expiry clears pending v.due so SweepExpired does not falsely sweep
	//    a freshly re-unlocked Pod.
	v.UnlockPodWithDEK(pod, dek)
	cur = cur.Add(61 * time.Second)
	_, _ = v.GetPodDEK(pod.ID) // moves pod.ID to v.due
	v.UnlockPodWithDEK(pod, dek)
	if swept := v.SweepExpired(); len(swept) != 0 {
		t.Fatalf("SweepExpired after UnlockPodWithDEK = %v, want empty", swept)
	}
	if locked, _ := v.PodLockState(pod); locked {
		t.Fatal("expected Pod still unlocked after SweepExpired")
	}

	cur = cur.Add(61 * time.Second)
	_, _ = v.PodLockState(pod) // moves pod.ID to v.due again
	if _, err := v.UnlockPodWithVaultKey(pod, vaultPriv); err != nil {
		t.Fatalf("UnlockPodWithVaultKey: %v", err)
	}
	if swept := v.SweepExpired(); len(swept) != 0 {
		t.Fatalf("SweepExpired after UnlockPodWithVaultKey = %v, want empty", swept)
	}
	if locked, _ := v.PodLockState(pod); locked {
		t.Fatal("expected Pod still unlocked after VaultKey unlock + SweepExpired")
	}
}

func TestVaultChallengePruneCapAndFairness(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	// Single-user abandoned flood (e.g. SSH unlock/begin) stays capped at
	// maxChallengesPerUser even without StartAutoLocker, evicting oldest first.
	ids := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		id, err := v.IssueWebAuthnChallenge("alice", "authenticate", "chal", "salt", "rp")
		if err != nil {
			t.Fatalf("IssueWebAuthnChallenge %d: %v", i, err)
		}
		ids = append(ids, id)
		if got := len(v.challenges); got > maxChallengesPerUser {
			t.Fatalf("after %d inserts: len(challenges)=%d, want <= %d", i+1, got, maxChallengesPerUser)
		}
	}
	if len(v.challenges) != maxChallengesPerUser {
		t.Fatalf("len(challenges)=%d, want %d", len(v.challenges), maxChallengesPerUser)
	}
	// Oldest evicted challenge cannot be consumed; newest survives.
	if _, err := v.ConsumeWebAuthnChallenge(ids[0], "alice", "authenticate"); err == nil {
		t.Fatal("expected oldest evicted challenge to fail consume")
	}
	if _, err := v.ConsumeWebAuthnChallenge(ids[len(ids)-1], "alice", "authenticate"); err != nil {
		t.Fatalf("expected newest challenge to succeed: %v", err)
	}

	// Advancing past TTL prunes all expired entries on the next insert.
	cur = cur.Add(challengeTTL + time.Second)
	freshID, err := v.IssueWebAuthnChallenge("bob", "authenticate", "chal", "salt", "rp")
	if err != nil {
		t.Fatalf("post-expiry IssueWebAuthnChallenge: %v", err)
	}
	if len(v.challenges) != 1 {
		t.Fatalf("len(challenges) after expiry sweep = %d, want 1", len(v.challenges))
	}

	// Single-use under concurrent ConsumeWebAuthnChallenge.
	const workers = 16
	var okCount int
	var mu sync.Mutex
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, cerr := v.ConsumeWebAuthnChallenge(freshID, "bob", "authenticate"); cerr == nil {
				mu.Lock()
				okCount++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount != 1 {
		t.Fatalf("concurrent consume succeeded %d times, want 1", okCount)
	}

	// Global cap fairness: heavy flooding users absorb global eviction so an
	// honest single-challenge user is preserved and new users are not locked out.
	v.chalPerUserCap = 4
	v.chalGlobalCap = 10
	honest1, err := v.IssueWebAuthnChallenge("honest-1", "authenticate", "c1", "s", "rp")
	if err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Second)
	for round := 0; round < 4; round++ {
		for u := 1; u <= 3; u++ {
			if _, err := v.IssueWebAuthnChallenge(fmt.Sprintf("flood-%d", u), "authenticate", "cf", "s", "rp"); err != nil {
				t.Fatal(err)
			}
			cur = cur.Add(time.Second)
		}
	}
	if len(v.challenges) != 10 {
		t.Fatalf("saturated len(challenges) = %d, want 10", len(v.challenges))
	}
	honest2, err := v.IssueWebAuthnChallenge("honest-2", "authenticate", "c2", "s", "rp")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.challenges) != 10 {
		t.Fatalf("len(challenges) after honest-2 = %d, want 10", len(v.challenges))
	}
	if _, err := v.ConsumeWebAuthnChallenge(honest1, "honest-1", "authenticate"); err != nil {
		t.Fatalf("honest-1 challenge was evicted by flooders: %v", err)
	}
	if _, err := v.ConsumeWebAuthnChallenge(honest2, "honest-2", "authenticate"); err != nil {
		t.Fatalf("honest-2 challenge failed: %v", err)
	}
}

func TestVaultEphemeralPendingStepUpAndFailedAttemptBounds(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	// Pending registrations capped per user and swept on expiry.
	for i := 0; i < maxPendingRegsPerUser+8; i++ {
		if _, err := v.IssuePendingRegistration("alice", "salt", model.WebAuthnCredential{ID: fmt.Sprintf("c-%d", i)}); err != nil {
			t.Fatalf("IssuePendingRegistration %d: %v", i, err)
		}
	}
	if len(v.pendingRegs) != maxPendingRegsPerUser {
		t.Fatalf("len(pendingRegs) = %d, want %d", len(v.pendingRegs), maxPendingRegsPerUser)
	}

	// Slot migrations capped per user and swept on expiry.
	validPRF := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	for i := 0; i < maxSlotMigrationsPerUser+8; i++ {
		if _, err := v.IssuePendingSlotMigration("alice", "dbid", "credid", validPRF); err != nil {
			t.Fatalf("IssuePendingSlotMigration %d: %v", i, err)
		}
	}
	if len(v.slotMigrations) != maxSlotMigrationsPerUser {
		t.Fatalf("len(slotMigrations) = %d, want %d", len(v.slotMigrations), maxSlotMigrationsPerUser)
	}

	// Step-up tokens capped per user, and evicted grant zeroes its VaultPriv in RAM.
	firstTok, _, err := v.IssueStepUpToken("alice", bytes.Repeat([]byte{0xAB}, 32))
	if err != nil {
		t.Fatal(err)
	}
	firstGrant := v.stepUpTokens[firstTok]
	for i := 0; i < maxStepUpTokensPerUser; i++ {
		if _, _, err := v.IssueStepUpToken("alice", bytes.Repeat([]byte{0xCD}, 32)); err != nil {
			t.Fatalf("IssueStepUpToken %d: %v", i, err)
		}
	}
	if len(v.stepUpTokens) != maxStepUpTokensPerUser {
		t.Fatalf("len(stepUpTokens) = %d, want %d", len(v.stepUpTokens), maxStepUpTokensPerUser)
	}
	if v.ValidStepUpToken("alice", firstTok) {
		t.Fatal("expected oldest evicted step-up token to be rejected")
	}
	for i, b := range firstGrant.VaultPriv {
		if b != 0 {
			t.Fatalf("evicted step-up VaultPriv[%d] = 0x%x, want 0 (must be zeroed)", i, b)
		}
	}

	// Expiry sweep on insert drains expired pendingRegs, slotMigrations, stepUpTokens.
	cur = cur.Add(stepUpTTL + time.Second)
	if _, err := v.IssuePendingRegistration("bob", "salt", model.WebAuthnCredential{ID: "fresh"}); err != nil {
		t.Fatal(err)
	}
	if len(v.pendingRegs) != 1 {
		t.Fatalf("len(pendingRegs) after expiry = %d, want 1", len(v.pendingRegs))
	}
	if _, err := v.IssuePendingSlotMigration("bob", "dbid", "credid", validPRF); err != nil {
		t.Fatal(err)
	}
	if len(v.slotMigrations) != 1 {
		t.Fatalf("len(slotMigrations) after expiry = %d, want 1", len(v.slotMigrations))
	}
	if _, _, err := v.IssueStepUpToken("bob", nil); err != nil {
		t.Fatal(err)
	}
	if len(v.stepUpTokens) != 1 {
		t.Fatalf("len(stepUpTokens) after expiry = %d, want 1", len(v.stepUpTokens))
	}

	// failedAttempts deletes stale/empty user entries in CheckRateLimit and SweepExpired.
	v.RecordFailure("charlie")
	v.RecordFailure("dana")
	cur = cur.Add(rateWindow + time.Second)
	if err := v.CheckRateLimit("charlie"); err != nil {
		t.Fatalf("CheckRateLimit after window: %v", err)
	}
	if _, exists := v.failedAttempts["charlie"]; exists {
		t.Fatal("expected empty failedAttempts key deleted by CheckRateLimit")
	}
	v.SweepExpired()
	if _, exists := v.failedAttempts["dana"]; exists {
		t.Fatal("expected stale failedAttempts key deleted by SweepExpired")
	}
}

func TestBeforeUnlock(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }
	pod, dek := model.Pod{ID: "p", Encrypted: true, AutoLockSeconds: 60}, bytes.Repeat([]byte{1}, 32)
	calls := 0
	var fail error
	v.BeforeUnlock(func(_ context.Context, podID string) error {
		calls++
		if _, ok := v.GetPodDEK(podID); ok {
			t.Error("the key can be used already")
		}
		return fail
	})
	unlock := func(what string, want int) {
		t.Helper()
		v.UnlockPodWithDEK(pod, dek)
		if _, ok := v.GetPodDEK("p"); !ok || calls != want {
			t.Errorf("%s: unlocked %v after %d calls, want %d", what, ok, calls, want)
		}
	}
	unlock("first unlock", 1)
	unlock("unlocked already", 1)
	v.LockPod("p")
	unlock("locked", 2)
	cur = cur.Add(time.Minute)
	unlock("time is over, not noticed yet", 3)
	cur = cur.Add(time.Minute)
	v.TouchPod("p")
	unlock("time is over", 4)
	v.LockPod("p")
	fail = errors.New("disk I/O error")
	until, err := v.unlockPodWithDEKAndOrigin(t.Context(), pod, dek, "", "", nil)
	if _, ok := v.GetPodDEK("p"); ok || !until.IsZero() || !errors.Is(err, ErrStaysLocked) || !errors.Is(err, fail) {
		t.Errorf("until %v, %v, unlocked %v; want the Pod to stay locked", until, err, ok)
	}
}
