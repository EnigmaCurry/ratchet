package vault

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Platform / synced passkey compatibility: RS256 (Windows Hello), signCount 0
// (iCloud Keychain, Google Password Manager), BE|BS flags, and non-"none"
// attestation formats.

const (
	pkRPID   = "ratchet.example.com"
	pkOrigin = "https://ratchet.example.com"

	flagBE = 0x08 // backup eligible
	flagBS = 0x10 // backed up (synced)
)

type testAuthenticator struct {
	credID []byte
	cose   []byte
	sign   func(digestInput []byte) []byte
}

func newES256Authenticator(t *testing.T, credID string) *testAuthenticator {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	x, y := make([]byte, 32), make([]byte, 32)
	priv.PublicKey.X.FillBytes(x)
	priv.PublicKey.Y.FillBytes(y)
	var cose bytes.Buffer
	cose.Write(cborUint(5, 5))
	cose.Write(cborUint(0, 1))
	cose.Write(cborUint(0, 2))
	cose.Write(cborUint(0, 3))
	cose.Write(cborNeg(-7))
	cose.Write(cborNeg(-1))
	cose.Write(cborUint(0, 1))
	cose.Write(cborNeg(-2))
	cose.Write(cborBstr(x))
	cose.Write(cborNeg(-3))
	cose.Write(cborBstr(y))
	return &testAuthenticator{
		credID: []byte(credID),
		cose:   cose.Bytes(),
		sign: func(in []byte) []byte {
			d := sha256.Sum256(in)
			sig, err := ecdsa.SignASN1(rand.Reader, priv, d[:])
			if err != nil {
				t.Fatal(err)
			}
			return sig
		},
	}
}

func newRS256Authenticator(t *testing.T, credID string) *testAuthenticator {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	e := big2bytes(priv.PublicKey.E)
	var cose bytes.Buffer
	cose.Write(cborUint(5, 4))
	cose.Write(cborUint(0, 1))
	cose.Write(cborUint(0, 3)) // kty RSA
	cose.Write(cborUint(0, 3))
	cose.Write(cborNeg(-257)) // alg RS256
	cose.Write(cborNeg(-1))
	cose.Write(cborBstr(priv.PublicKey.N.Bytes()))
	cose.Write(cborNeg(-2))
	cose.Write(cborBstr(e))
	return &testAuthenticator{
		credID: []byte(credID),
		cose:   cose.Bytes(),
		sign: func(in []byte) []byte {
			d := sha256.Sum256(in)
			sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, d[:])
			if err != nil {
				t.Fatal(err)
			}
			return sig
		},
	}
}

func big2bytes(n int) []byte {
	var out []byte
	for n > 0 {
		out = append([]byte{byte(n)}, out...)
		n >>= 8
	}
	return out
}

func (a *testAuthenticator) credIDB64() string { return base64.RawURLEncoding.EncodeToString(a.credID) }

// register builds a registration payload with the given flags, sign count and
// attestation format.
func (a *testAuthenticator) register(t *testing.T, chal string, flags byte, signCount uint32, attFmt string) model.WebAuthnRegistrationPayload {
	t.Helper()
	rpHash := sha256.Sum256([]byte(pkRPID))
	var ad bytes.Buffer
	ad.Write(rpHash[:])
	ad.WriteByte(flags | authFlagAT)
	_ = binary.Write(&ad, binary.BigEndian, signCount)
	ad.Write(make([]byte, 16))
	_ = binary.Write(&ad, binary.BigEndian, uint16(len(a.credID)))
	ad.Write(a.credID)
	ad.Write(a.cose)

	var att bytes.Buffer
	att.Write(cborUint(5, 3))
	att.Write(cborTstr("fmt"))
	att.Write(cborTstr(attFmt))
	att.Write(cborTstr("attStmt"))
	if attFmt == "none" {
		att.Write(cborUint(5, 0))
	} else {
		// A plausible non-empty attStmt; Ratchet requests "none" and ignores it.
		att.Write(cborUint(5, 2))
		att.Write(cborTstr("alg"))
		att.Write(cborNeg(-7))
		att.Write(cborTstr("sig"))
		att.Write(cborBstr([]byte("ignored-attestation-signature")))
	}
	att.Write(cborTstr("authData"))
	att.Write(cborBstr(ad.Bytes()))

	cd, _ := json.Marshal(map[string]string{"type": "webauthn.create", "challenge": chal, "origin": pkOrigin})
	return model.WebAuthnRegistrationPayload{
		ID:                a.credIDB64(),
		RawID:             a.credIDB64(),
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AttestationObject: base64.RawURLEncoding.EncodeToString(att.Bytes()),
		Transports:        []string{"internal", "hybrid"},
	}
}

func (a *testAuthenticator) assert(t *testing.T, chal string, flags byte, signCount uint32) model.WebAuthnAssertionPayload {
	t.Helper()
	rpHash := sha256.Sum256([]byte(pkRPID))
	var ad bytes.Buffer
	ad.Write(rpHash[:])
	ad.WriteByte(flags)
	_ = binary.Write(&ad, binary.BigEndian, signCount)
	cd, _ := json.Marshal(map[string]string{"type": "webauthn.get", "challenge": chal, "origin": pkOrigin})
	ch := sha256.Sum256(cd)
	signed := append(append([]byte(nil), ad.Bytes()...), ch[:]...)
	return model.WebAuthnAssertionPayload{
		ID:                a.credIDB64(),
		RawID:             a.credIDB64(),
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(ad.Bytes()),
		Signature:         base64.RawURLEncoding.EncodeToString(a.sign(signed)),
	}
}

func newChallenge(t *testing.T) string {
	t.Helper()
	chal, _, err := BuildLoginRegistrationOptions(pkRPID, "Ratchet", "u", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return chal
}

func TestWebAuthnRS256RegistrationAndAssertion(t *testing.T) {
	a := newRS256Authenticator(t, "windows-hello-rs256")
	chal := newChallenge(t)
	cred, uv, err := VerifyRegistrationWithFlags(chal, pkRPID, nil, a.register(t, chal, authFlagUP|authFlagUV, 0, "none"))
	if err != nil || !uv || cred.PublicKeyAlg != COSEAlgRS256 {
		t.Fatalf("RS256 registration: alg=%d uv=%v err=%v", cred.PublicKeyAlg, uv, err)
	}
	achal, _, err := BuildLoginAssertionOptions(pkRPID, "required", []model.WebAuthnCredential{cred})
	if err != nil {
		t.Fatal(err)
	}
	if _, gotUV, err := VerifyAssertionWithFlags(achal, pkRPID, nil, cred, a.assert(t, achal, authFlagUP|authFlagUV, 0)); err != nil || !gotUV {
		t.Fatalf("RS256 assertion: uv=%v err=%v", gotUV, err)
	}
	// A tampered signature is rejected.
	bad := a.assert(t, achal, authFlagUP|authFlagUV, 0)
	bad.Signature = base64.RawURLEncoding.EncodeToString(make([]byte, 256))
	if _, _, err := VerifyAssertionWithFlags(achal, pkRPID, nil, cred, bad); err == nil {
		t.Fatal("invalid RS256 signature accepted")
	}
}

func TestWebAuthnZeroSignCountAcrossAssertions(t *testing.T) {
	a := newES256Authenticator(t, "icloud-keychain-passkey")
	chal := newChallenge(t)
	cred, err := VerifyRegistration(chal, pkRPID, nil, a.register(t, chal, authFlagUP|authFlagUV, 0, "none"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		achal, _, _ := BuildLoginAssertionOptions(pkRPID, "required", nil)
		n, err := VerifyAssertion(achal, pkRPID, nil, cred, a.assert(t, achal, authFlagUP|authFlagUV, 0))
		if err != nil || n != 0 {
			t.Fatalf("assertion %d with signCount 0: n=%d err=%v", i, n, err)
		}
		cred.SignCount = n
	}
	// A real counter that regresses is still rejected.
	cred.SignCount = 5
	achal, _, _ := BuildLoginAssertionOptions(pkRPID, "required", nil)
	if _, err := VerifyAssertion(achal, pkRPID, nil, cred, a.assert(t, achal, authFlagUP|authFlagUV, 4)); err == nil {
		t.Fatal("regressing non-zero counter accepted")
	}
}

func TestWebAuthnSyncedPasskeyBackupFlagsAccepted(t *testing.T) {
	a := newES256Authenticator(t, "gpm-synced-passkey")
	flags := byte(authFlagUP | authFlagUV | flagBE | flagBS)
	chal := newChallenge(t)
	cred, uv, err := VerifyRegistrationWithFlags(chal, pkRPID, nil, a.register(t, chal, flags, 0, "none"))
	if err != nil || !uv {
		t.Fatalf("BE|BS registration: uv=%v err=%v", uv, err)
	}
	achal, _, _ := BuildLoginAssertionOptions(pkRPID, "required", nil)
	if _, gotUV, err := VerifyAssertionWithFlags(achal, pkRPID, nil, cred, a.assert(t, achal, flags, 0)); err != nil || !gotUV {
		t.Fatalf("BE|BS assertion: uv=%v err=%v", gotUV, err)
	}
	// Backup-eligible but not yet backed up.
	achal, _, _ = BuildLoginAssertionOptions(pkRPID, "required", nil)
	if _, _, err := VerifyAssertionWithFlags(achal, pkRPID, nil, cred, a.assert(t, achal, authFlagUP|authFlagUV|flagBE, 0)); err != nil {
		t.Fatalf("BE-only assertion: %v", err)
	}
}

func TestWebAuthnAttestationFormats(t *testing.T) {
	for _, f := range []string{"none", "packed", "apple", "android-key", "tpm"} {
		a := newES256Authenticator(t, "att-"+f)
		chal := newChallenge(t)
		if _, err := VerifyRegistration(chal, pkRPID, nil, a.register(t, chal, authFlagUP|authFlagUV, 0, f)); err != nil {
			t.Fatalf("attestation fmt %q rejected: %v", f, err)
		}
	}
	a := newES256Authenticator(t, "att-u2f")
	chal := newChallenge(t)
	_, err := VerifyRegistration(chal, pkRPID, nil, a.register(t, chal, authFlagUP, 0, "fido-u2f"))
	if err == nil || !strings.Contains(err.Error(), "fido-u2f") {
		t.Fatalf("fido-u2f attestation: err=%v, want rejection", err)
	}
}

func allowTransports(t *testing.T, opts map[string]any) map[string][]string {
	t.Helper()
	allow, ok := opts["allowCredentials"].([]map[string]any)
	if !ok {
		t.Fatalf("allowCredentials type %T", opts["allowCredentials"])
	}
	out := map[string][]string{}
	for _, e := range allow {
		id, _ := e["id"].(string)
		tr, _ := e["transports"].([]string)
		out[id] = tr
	}
	return out
}

func TestAssertionOptionsAugmentInternalTransportWithHybrid(t *testing.T) {
	internalOnly := []string{"internal"}
	usbNFC := []string{"usb", "nfc"}
	both := []string{"internal", "hybrid"}
	creds := []model.WebAuthnCredential{
		{CredentialIDB64: "platform", Transports: internalOnly},
		{CredentialIDB64: "yubikey", Transports: usbNFC},
		{CredentialIDB64: "synced", Transports: both},
		{CredentialIDB64: "unknown"},
	}
	want := map[string][]string{
		"platform": {"internal", "hybrid"},
		"yubikey":  {"usb", "nfc"},
		"synced":   {"internal", "hybrid"},
		"unknown":  nil,
	}

	_, vaultOpts, err := BuildAssertionOptions(pkRPID, "c2FsdA", creds)
	if err != nil {
		t.Fatal(err)
	}
	_, loginOpts, err := BuildLoginAssertionOptions(pkRPID, "required", creds)
	if err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]map[string]any{"vault": vaultOpts, "login": loginOpts} {
		if got := allowTransports(t, opts); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s allowCredentials transports = %v, want %v", name, got, want)
		}
	}
	// Inputs are never mutated.
	if !reflect.DeepEqual(internalOnly, []string{"internal"}) || !reflect.DeepEqual(creds[0].Transports, []string{"internal"}) ||
		!reflect.DeepEqual(creds[1].Transports, []string{"usb", "nfc"}) {
		t.Fatalf("input transports mutated: %v %v", creds[0].Transports, creds[1].Transports)
	}
}
