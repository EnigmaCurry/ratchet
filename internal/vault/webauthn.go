package vault

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// COSE algorithm identifiers supported for WebAuthn hardware keys.
const (
	COSEAlgES256 = -7   // ECDSA w/ SHA-256 on P-256 (YubiKey / FIDO2 default)
	COSEAlgEdDSA = -8   // Ed25519 (modern FIDO2 keys)
	COSEAlgRS256 = -257 // RSASSA-PKCS1-v1_5 w/ SHA-256
)

const (
	authFlagUP = 0x01 // User Present (physical hardware touch)
	authFlagUV = 0x04 // User Verified (FIDO2 PIN or biometric)
	authFlagAT = 0x40 // Attested Credential Data included
)

// NormalizeUserVerification canonicalizes a WebAuthn userVerification policy,
// defaulting to "preferred" so dual-protocol keys (such as YubiKey 5 in Firefox)
// always negotiate CTAP2/FIDO2 (`hmac-secret`) rather than downgrading to legacy U2F.
func NormalizeUserVerification(uv string) string {
	switch strings.ToLower(strings.TrimSpace(uv)) {
	case "required":
		return "required"
	case "discouraged":
		return "discouraged"
	default:
		return "preferred"
	}
}

type collectedClientData struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Origin    string `json:"origin"`
}

// DecodeBase64Loose decodes base64url or standard base64 with or without padding.
func DecodeBase64Loose(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty base64 string")
	}
	s = strings.TrimRight(s, "=")
	s = strings.NewReplacer("+", "-", "/", "_").Replace(s)
	return base64.RawURLEncoding.DecodeString(s)
}

// BuildRegistrationOptions constructs PublicKeyCredentialCreationOptions JSON
// (defaulting to userVerification: "preferred" so CTAP2 `hmac-secret` is negotiated).
func BuildRegistrationOptions(rpID, rpName, user, prfSaltB64 string, excludeCredIDs []string) (string, map[string]any, error) {
	return BuildRegistrationOptionsWithUV(rpID, rpName, user, prfSaltB64, "preferred", excludeCredIDs)
}

// BuildRegistrationOptionsWithUV constructs PublicKeyCredentialCreationOptions JSON
// with an explicit userVerification policy ("discouraged" for touch-only, "required" for PIN).
func BuildRegistrationOptionsWithUV(rpID, rpName, user, prfSaltB64, userVerification string, excludeCredIDs []string) (string, map[string]any, error) {
	chal := make([]byte, 32)
	if _, err := rand.Read(chal); err != nil {
		return "", nil, err
	}
	chalB64 := base64.RawURLEncoding.EncodeToString(chal)
	userHash := sha256.Sum256([]byte("ratchet-webauthn-user:" + user))
	userIDB64 := base64.RawURLEncoding.EncodeToString(userHash[:])

	exclude := make([]map[string]any, 0, len(excludeCredIDs))
	for _, cid := range excludeCredIDs {
		if cid == "" {
			continue
		}
		exclude = append(exclude, map[string]any{
			"type": "public-key",
			"id":   cid,
		})
	}

	opts := map[string]any{
		"rp": map[string]any{
			"id":   rpID,
			"name": rpName,
		},
		"user": map[string]any{
			"id":          userIDB64,
			"name":        user,
			"displayName": user,
		},
		"challenge": chalB64,
		"pubKeyCredParams": []map[string]any{
			{"type": "public-key", "alg": COSEAlgES256},
			{"type": "public-key", "alg": COSEAlgEdDSA},
			{"type": "public-key", "alg": COSEAlgRS256},
		},
		"timeout":     120000,
		"attestation": "none",
		"authenticatorSelection": map[string]any{
			"residentKey":        "discouraged",
			"requireResidentKey": false,
			"userVerification":   NormalizeUserVerification(userVerification),
		},
		"excludeCredentials": exclude,
	}
	if prfSaltB64 != "" {
		opts["extensions"] = map[string]any{
			"prf": map[string]any{
				"eval": map[string]any{
					"first": prfSaltB64,
				},
			},
		}
	}
	return chalB64, opts, nil
}

// SetUserName sets the account name an authenticator shows for the credential
// (user.name and user.displayName), keeping user.id: callers derive user.id from
// the immutable user ID so every passkey of an account shares one opaque user
// handle that survives username changes.
func SetUserName(opts map[string]any, name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	if u, ok := opts["user"].(map[string]any); ok {
		u["name"] = name
		u["displayName"] = name
		opts["user"] = u
	}
}

// PreferDiscoverable asks for a discoverable (resident) credential when the
// authenticator can store one, so the passkey can sign in without a username
// (needed on multi-user instances, where login offers no credential list). It
// still registers on authenticators whose resident slots are full. Per WebAuthn
// L2, requireResidentKey is true only when residentKey is "required".
func PreferDiscoverable(opts map[string]any) {
	if sel, ok := opts["authenticatorSelection"].(map[string]any); ok {
		sel["residentKey"] = "preferred"
		sel["requireResidentKey"] = false
		opts["authenticatorSelection"] = sel
	}
}

// BuildLoginRegistrationOptions constructs PublicKeyCredentialCreationOptions
// for the built-in FIDO2 login passkey: residentKey preferred, userVerification
// required, and a PRF eval extension so PRF support is probed cleanly.
func BuildLoginRegistrationOptions(rpID, rpName, user, prfSaltB64 string, excludeCredIDs []string) (string, map[string]any, error) {
	chalB64, opts, err := BuildRegistrationOptionsWithUV(rpID, rpName, user, prfSaltB64, "required", excludeCredIDs)
	if err != nil {
		return "", nil, err
	}
	PreferDiscoverable(opts)
	if prfSaltB64 != "" {
		opts["extensions"] = map[string]any{
			"prf": map[string]any{
				"eval": map[string]any{
					"first": prfSaltB64,
				},
			},
		}
	}
	return chalB64, opts, nil
}

// BuildAssertionOptions constructs PublicKeyCredentialRequestOptions JSON// requesting the WebAuthn PRF (`hmac-secret`) output for prfSaltB64.
// Defaults to "preferred" (ensuring CTAP2 `hmac-secret` negotiation on YubiKey 5
// in Firefox and Chromium), honoring "required" or "discouraged" only when every
// allowed credential explicitly shares that policy.
func BuildAssertionOptions(rpID, prfSaltB64 string, creds []model.WebAuthnCredential) (string, map[string]any, error) {
	uv := "preferred"
	if len(creds) > 0 {
		first := NormalizeUserVerification(creds[0].UserVerification)
		same := true
		for _, c := range creds[1:] {
			if NormalizeUserVerification(c.UserVerification) != first {
				same = false
				break
			}
		}
		if same {
			uv = first
		}
	}
	return BuildAssertionOptionsWithUV(rpID, prfSaltB64, uv, creds)
}

// BuildAssertionOptionsWithUV constructs PublicKeyCredentialRequestOptions JSON
// with an explicit userVerification policy ("discouraged" | "preferred" | "required").
func BuildAssertionOptionsWithUV(rpID, prfSaltB64, userVerification string, creds []model.WebAuthnCredential) (string, map[string]any, error) {
	if len(creds) == 0 {
		return "", nil, errors.New("webauthn: no security keys enrolled")
	}
	return buildAssertionOptions(rpID, prfSaltB64, userVerification, creds)
}

// BuildLoginAssertionOptions constructs PublicKeyCredentialRequestOptions JSON
// for built-in FIDO2 login. Unlike BuildAssertionOptionsWithUV (for Vault unlock),
// creds may be empty so browsers can use discoverable (resident) passkeys on
// multi-tenant instances without leaking credential IDs across users.
func BuildLoginAssertionOptions(rpID, userVerification string, creds []model.WebAuthnCredential) (string, map[string]any, error) {
	return buildAssertionOptions(rpID, "", userVerification, creds)
}

func buildAssertionOptions(rpID, prfSaltB64, userVerification string, creds []model.WebAuthnCredential) (string, map[string]any, error) {
	chal := make([]byte, 32)
	if _, err := rand.Read(chal); err != nil {
		return "", nil, err
	}
	chalB64 := base64.RawURLEncoding.EncodeToString(chal)

	allow := make([]map[string]any, 0, len(creds))
	for _, c := range creds {
		entry := map[string]any{
			"type": "public-key",
			"id":   c.CredentialIDB64,
		}
		if len(c.Transports) > 0 {
			entry["transports"] = assertionTransports(c.Transports)
		}
		allow = append(allow, entry)
	}

	opts := map[string]any{
		"challenge":        chalB64,
		"rpId":             rpID,
		"timeout":          120000,
		"userVerification": NormalizeUserVerification(userVerification),
		"allowCredentials": allow,
	}
	if prfSaltB64 != "" {
		opts["extensions"] = map[string]any{
			"prf": map[string]any{
				"eval": map[string]any{
					"first": prfSaltB64,
				},
			},
		}
	}
	return chalB64, opts, nil
}

// assertionTransports returns the transport hints to send in allowCredentials.
// A platform passkey whose registering browser only reported ["internal"] is
// also reachable from another device over cross-device "hybrid" (phone QR), so
// "hybrid" is appended to such lists. The input slice is never mutated.
func assertionTransports(transports []string) []string {
	hasInternal, hasHybrid := false, false
	for _, t := range transports {
		switch t {
		case "internal":
			hasInternal = true
		case "hybrid":
			hasHybrid = true
		}
	}
	if !hasInternal || hasHybrid {
		return transports
	}
	out := make([]string, 0, len(transports)+1)
	out = append(out, transports...)
	return append(out, "hybrid")
}

// VerifyRegistration validates a WebAuthn registration ceremony and extracts the
// credential ID and PKIX-encoded COSE public key.
func VerifyRegistration(expectedChallengeB64, expectedRPID string, allowedOrigins []string, payload model.WebAuthnRegistrationPayload) (model.WebAuthnCredential, error) {
	cred, _, err := VerifyRegistrationWithFlags(expectedChallengeB64, expectedRPID, allowedOrigins, payload)
	return cred, err
}

// VerifyRegistrationWithFlags validates a WebAuthn registration ceremony and also
// reports whether the authenticator performed User Verification (authFlagUV, e.g. PIN).
func VerifyRegistrationWithFlags(expectedChallengeB64, expectedRPID string, allowedOrigins []string, payload model.WebAuthnRegistrationPayload) (model.WebAuthnCredential, bool, error) {
	clientBytes, err := DecodeBase64Loose(payload.ClientDataJSON)
	if err != nil {
		return model.WebAuthnCredential{}, false, fmt.Errorf("webauthn: invalid clientDataJSON: %w", err)
	}
	var cd collectedClientData
	if err := json.Unmarshal(clientBytes, &cd); err != nil {
		return model.WebAuthnCredential{}, false, fmt.Errorf("webauthn: parse clientDataJSON: %w", err)
	}
	if cd.Type != "webauthn.create" {
		return model.WebAuthnCredential{}, false, fmt.Errorf("webauthn: unexpected ceremony type %q", cd.Type)
	}
	if !equalChallenge(cd.Challenge, expectedChallengeB64) {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: challenge mismatch")
	}
	if err := checkOrigin(cd.Origin, expectedRPID, allowedOrigins); err != nil {
		return model.WebAuthnCredential{}, false, err
	}

	attBytes, err := DecodeBase64Loose(payload.AttestationObject)
	if err != nil {
		return model.WebAuthnCredential{}, false, fmt.Errorf("webauthn: invalid attestationObject: %w", err)
	}
	decoded, _, err := DecodeCBORFirst(attBytes)
	if err != nil {
		return model.WebAuthnCredential{}, false, fmt.Errorf("webauthn: decode attestation CBOR: %w", err)
	}
	attMap, ok := decoded.(CBORMap)
	if !ok {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: attestationObject is not a CBOR map")
	}
	if attFmt, ok := attMap.Str("fmt"); ok && strings.EqualFold(attFmt, "fido-u2f") {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: security key responded via legacy U2F (fido-u2f), which does not support FIDO2 hmac-secret (WebAuthn PRF). Use a FIDO2 key (e.g. YubiKey 5 firmware 5.2+ or SoloKey) with FIDO2 enabled and Firefox security.webauthn.ctap2 = true")
	}
	authData, ok := attMap.Bytes("authData")
	if !ok || len(authData) < 55 {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: missing or truncated authData")
	}

	wantRPHash := sha256.Sum256([]byte(expectedRPID))
	if subtle.ConstantTimeCompare(authData[:32], wantRPHash[:]) != 1 {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: rpIdHash mismatch")
	}
	flags := authData[32]
	if flags&authFlagUP == 0 {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: physical user presence (touch) flag not set")
	}
	if flags&authFlagAT == 0 {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: attested credential data flag not set")
	}
	userVerified := (flags & authFlagUV) != 0

	signCount := binary.BigEndian.Uint32(authData[33:37])
	credIDLen := int(binary.BigEndian.Uint16(authData[53:55]))
	if credIDLen <= 0 || credIDLen > 1024 || len(authData) < 55+credIDLen+1 {
		return model.WebAuthnCredential{}, false, errors.New("webauthn: invalid credential ID length")
	}
	credID := authData[55 : 55+credIDLen]
	coseRaw := authData[55+credIDLen:]

	alg, pkixBytes, err := parseCOSEPublicKey(coseRaw)
	if err != nil {
		return model.WebAuthnCredential{}, false, err
	}

	return model.WebAuthnCredential{
		CredentialIDB64: base64.RawURLEncoding.EncodeToString(credID),
		PublicKeyAlg:    alg,
		PublicKeyB64:    base64.StdEncoding.EncodeToString(pkixBytes),
		SignCount:       signCount,
		Transports:      payload.Transports,
	}, userVerified, nil
}

// VerifyAssertion validates a WebAuthn assertion (single touch) against a
// previously enrolled hardware key and returns the updated signature counter.
func VerifyAssertion(expectedChallengeB64, expectedRPID string, allowedOrigins []string, stored model.WebAuthnCredential, payload model.WebAuthnAssertionPayload) (uint32, error) {
	count, _, err := VerifyAssertionWithFlags(expectedChallengeB64, expectedRPID, allowedOrigins, stored, payload)
	return count, err
}

// VerifyAssertionWithFlags validates a WebAuthn assertion and also reports whether
// User Verification (authFlagUV, e.g. PIN) was performed during the assertion.
func VerifyAssertionWithFlags(expectedChallengeB64, expectedRPID string, allowedOrigins []string, stored model.WebAuthnCredential, payload model.WebAuthnAssertionPayload) (uint32, bool, error) {
	rawID, err := DecodeBase64Loose(firstNonEmpty(payload.RawID, payload.ID))
	if err != nil {
		return 0, false, fmt.Errorf("webauthn: invalid credential id: %w", err)
	}
	gotCredB64 := base64.RawURLEncoding.EncodeToString(rawID)
	if subtle.ConstantTimeCompare([]byte(gotCredB64), []byte(stored.CredentialIDB64)) != 1 {
		return 0, false, errors.New("webauthn: credential ID mismatch")
	}

	clientBytes, err := DecodeBase64Loose(payload.ClientDataJSON)
	if err != nil {
		return 0, false, fmt.Errorf("webauthn: invalid clientDataJSON: %w", err)
	}
	var cd collectedClientData
	if err := json.Unmarshal(clientBytes, &cd); err != nil {
		return 0, false, fmt.Errorf("webauthn: parse clientDataJSON: %w", err)
	}
	if cd.Type != "webauthn.get" {
		return 0, false, fmt.Errorf("webauthn: unexpected ceremony type %q", cd.Type)
	}
	if !equalChallenge(cd.Challenge, expectedChallengeB64) {
		return 0, false, errors.New("webauthn: challenge mismatch")
	}
	if err := checkOrigin(cd.Origin, expectedRPID, allowedOrigins); err != nil {
		return 0, false, err
	}

	authData, err := DecodeBase64Loose(payload.AuthenticatorData)
	if err != nil || len(authData) < 37 {
		return 0, false, errors.New("webauthn: invalid authenticatorData")
	}
	wantRPHash := sha256.Sum256([]byte(expectedRPID))
	if subtle.ConstantTimeCompare(authData[:32], wantRPHash[:]) != 1 {
		return 0, false, errors.New("webauthn: rpIdHash mismatch")
	}
	if authData[32]&authFlagUP == 0 {
		return 0, false, errors.New("webauthn: physical user presence (touch) flag not set")
	}
	userVerified := (authData[32] & authFlagUV) != 0
	if NormalizeUserVerification(stored.UserVerification) == "required" && !userVerified {
		return 0, false, errors.New("webauthn: security key PIN / user verification is required for this key")
	}

	sigBytes, err := DecodeBase64Loose(payload.Signature)
	if err != nil || len(sigBytes) == 0 {
		return 0, false, errors.New("webauthn: invalid signature encoding")
	}

	pkixBytes, err := base64.StdEncoding.DecodeString(stored.PublicKeyB64)
	if err != nil {
		return 0, false, fmt.Errorf("webauthn: decode stored public key: %w", err)
	}
	pub, err := x509.ParsePKIXPublicKey(pkixBytes)
	if err != nil {
		return 0, false, fmt.Errorf("webauthn: parse stored public key: %w", err)
	}

	clientHash := sha256.Sum256(clientBytes)
	signed := make([]byte, 0, len(authData)+32)
	signed = append(signed, authData...)
	signed = append(signed, clientHash[:]...)

	switch stored.PublicKeyAlg {
	case COSEAlgES256:
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return 0, false, errors.New("webauthn: stored key is not ECDSA")
		}
		digest := sha256.Sum256(signed)
		if !ecdsa.VerifyASN1(ecPub, digest[:], sigBytes) {
			return 0, false, errors.New("webauthn: invalid ES256 signature")
		}
	case COSEAlgEdDSA:
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			return 0, false, errors.New("webauthn: stored key is not Ed25519")
		}
		if !ed25519.Verify(edPub, signed, sigBytes) {
			return 0, false, errors.New("webauthn: invalid Ed25519 signature")
		}
	case COSEAlgRS256:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return 0, false, errors.New("webauthn: stored key is not RSA")
		}
		digest := sha256.Sum256(signed)
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], sigBytes); err != nil {
			return 0, false, errors.New("webauthn: invalid RS256 signature")
		}
	default:
		return 0, false, fmt.Errorf("webauthn: unsupported algorithm %d", stored.PublicKeyAlg)
	}

	newCount := binary.BigEndian.Uint32(authData[33:37])
	if stored.SignCount > 0 && newCount > 0 && newCount <= stored.SignCount {
		return 0, false, errors.New("webauthn: authenticator signature counter did not advance (possible cloned key)")
	}
	if newCount == 0 {
		newCount = stored.SignCount
	}
	return newCount, userVerified, nil
}

func parseCOSEPublicKey(data []byte) (int, []byte, error) {
	item, _, err := DecodeCBORFirst(data)
	if err != nil {
		return 0, nil, fmt.Errorf("webauthn: decode COSE key: %w", err)
	}
	m, ok := item.(CBORMap)
	if !ok {
		return 0, nil, errors.New("webauthn: COSE key is not a map")
	}
	kty, ok := m.Int(1)
	if !ok {
		return 0, nil, errors.New("webauthn: missing COSE kty")
	}
	alg, ok := m.Int(3)
	if !ok {
		return 0, nil, errors.New("webauthn: missing COSE alg")
	}

	switch {
	case kty == 2 && alg == COSEAlgES256:
		crv, _ := m.Int(-1)
		if crv != 1 {
			return 0, nil, fmt.Errorf("webauthn: unsupported EC curve %d (want P-256)", crv)
		}
		x, okX := m.Bytes(-2)
		y, okY := m.Bytes(-3)
		if !okX || !okY || len(x) != 32 || len(y) != 32 {
			return 0, nil, errors.New("webauthn: invalid P-256 coordinate length")
		}
		uncomp := make([]byte, 65)
		uncomp[0] = 0x04
		copy(uncomp[1:33], x)
		copy(uncomp[33:65], y)
		if _, err := ecdh.P256().NewPublicKey(uncomp); err != nil {
			return 0, nil, errors.New("webauthn: P-256 point is not on curve")
		}
		pub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(x),
			Y:     new(big.Int).SetBytes(y),
		}
		pkix, err := x509.MarshalPKIXPublicKey(pub)
		return COSEAlgES256, pkix, err

	case kty == 1 && alg == COSEAlgEdDSA:
		crv, _ := m.Int(-1)
		if crv != 6 {
			return 0, nil, fmt.Errorf("webauthn: unsupported OKP curve %d (want Ed25519)", crv)
		}
		x, ok := m.Bytes(-2)
		if !ok || len(x) != ed25519.PublicKeySize {
			return 0, nil, errors.New("webauthn: invalid Ed25519 key length")
		}
		pkix, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(x))
		return COSEAlgEdDSA, pkix, err

	case kty == 3 && alg == COSEAlgRS256:
		nBytes, okN := m.Bytes(-1)
		eBytes, okE := m.Bytes(-2)
		if !okN || !okE || len(nBytes) < 256 || len(eBytes) == 0 || len(eBytes) > 8 {
			return 0, nil, errors.New("webauthn: invalid RSA key parameters")
		}
		eInt := new(big.Int).SetBytes(eBytes)
		if !eInt.IsInt64() || eInt.Int64() < 3 {
			return 0, nil, errors.New("webauthn: invalid RSA exponent")
		}
		pub := &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: int(eInt.Int64()),
		}
		pkix, err := x509.MarshalPKIXPublicKey(pub)
		return COSEAlgRS256, pkix, err

	default:
		return 0, nil, fmt.Errorf("webauthn: unsupported COSE kty=%d alg=%d", kty, alg)
	}
}

func equalChallenge(got, wantB64URL string) bool {
	b, err := DecodeBase64Loose(got)
	if err != nil {
		return false
	}
	norm := base64.RawURLEncoding.EncodeToString(b)
	return subtle.ConstantTimeCompare([]byte(norm), []byte(wantB64URL)) == 1
}

func checkOrigin(gotOrigin, rpID string, allowedOrigins []string) error {
	gotOrigin = strings.TrimRight(strings.TrimSpace(gotOrigin), "/")
	if gotOrigin == "" {
		return errors.New("webauthn: empty clientData origin")
	}
	for _, ao := range allowedOrigins {
		if ao != "" && strings.EqualFold(strings.TrimRight(ao, "/"), gotOrigin) {
			return nil
		}
	}
	u, err := url.Parse(gotOrigin)
	if err != nil || u.Host == "" {
		return fmt.Errorf("webauthn: invalid origin %q", gotOrigin)
	}
	host := strings.ToLower(u.Hostname())
	rpLower := strings.ToLower(rpID)
	if u.Scheme != "https" && host != "localhost" && host != "127.0.0.1" {
		return fmt.Errorf("webauthn: origin %q must use https", gotOrigin)
	}
	if host == rpLower || strings.HasSuffix(host, "."+rpLower) {
		return nil
	}
	return fmt.Errorf("webauthn: origin %q does not match rpId %q", gotOrigin, rpID)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
