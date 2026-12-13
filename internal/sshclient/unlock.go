package sshclient

// Native FIDO2 CTAP2 `hmac-secret` unlock: begin -> getAssertion (touch-only)
// -> decrypt PRF output -> finish. Credentials are grouped by ctap_salt and each
// group is tried against every attached HID device until one succeeds (a
// 0x2E NO_CREDENTIALS response simply moves on to the next device).

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// UnlockBeginResponse is POST /api/ssh/pods/{podRef}/unlock/begin.
type UnlockBeginResponse struct {
	ChallengeID string             `json:"challenge_id"`
	Challenge   string             `json:"challenge"`
	RPID        string             `json:"rp_id"`
	Origin      string             `json:"origin"`
	Credentials []UnlockCredential `json:"credentials"`
}

// UnlockCredential is one enrolled credential offered for unlock.
type UnlockCredential struct {
	CredentialID     string `json:"credential_id"`
	PRFSalt          string `json:"prf_salt"`
	CTAPSalt         string `json:"ctap_salt"`
	UserVerification string `json:"user_verification"`
}

// salt1 returns the 32-byte CTAP2 hmac-secret salt for this credential,
// deriving it from the WebAuthn PRF salt when the server did not precompute it.
func (c UnlockCredential) salt1() ([]byte, error) {
	if c.CTAPSalt != "" {
		return b64urlDecodeLoose(c.CTAPSalt)
	}
	prf, err := b64urlDecodeLoose(c.PRFSalt)
	if err != nil {
		return nil, err
	}
	s := sha256.Sum256(append([]byte("WebAuthn PRF\x00"), prf...))
	return s[:], nil
}

// UnlockFinishRequest is POST /api/ssh/pods/{podRef}/unlock/finish.
type UnlockFinishRequest struct {
	ChallengeID string            `json:"challenge_id"`
	Credential  WebAuthnAssertion `json:"credential"`
	PRFOutput   string            `json:"prf_output"`
}

// WebAuthnAssertion is a PublicKeyCredential assertion (base64url fields).
type WebAuthnAssertion struct {
	ID                string `json:"id"`
	RawID             string `json:"raw_id"`
	Type              string `json:"type"`
	ClientDataJSON    string `json:"client_data_json"`
	AuthenticatorData string `json:"authenticator_data"`
	Signature         string `json:"signature"`
}

// AssertionResult is a completed CTAP2 assertion plus its PRF output.
type AssertionResult struct {
	CredentialID   []byte
	ClientDataJSON []byte
	AuthData       []byte
	Signature      []byte
	PRFOutput      []byte
}

func (a *AssertionResult) finishRequest(challengeID string) UnlockFinishRequest {
	id := base64.RawURLEncoding.EncodeToString(a.CredentialID)
	return UnlockFinishRequest{
		ChallengeID: challengeID,
		Credential: WebAuthnAssertion{
			ID:                id,
			RawID:             id,
			Type:              "public-key",
			ClientDataJSON:    base64.RawURLEncoding.EncodeToString(a.ClientDataJSON),
			AuthenticatorData: base64.RawURLEncoding.EncodeToString(a.AuthData),
			Signature:         base64.RawURLEncoding.EncodeToString(a.Signature),
		},
		PRFOutput: base64.RawURLEncoding.EncodeToString(a.PRFOutput),
	}
}

// PodStatus is GET /api/ssh/pods/{podRef}/status.
type PodStatus struct {
	ID         string `json:"pod_id"`
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	SSHEnabled bool   `json:"ssh_enabled"`
	Encrypted  bool   `json:"encrypted"`
	Locked     bool   `json:"locked"`
	UnlockURL  string `json:"unlock_url"`
}

func buildClientDataJSON(challenge, origin string) []byte {
	b, _ := json.Marshal(struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}{"webauthn.get", challenge, origin, false})
	return b
}

// groupCredentialsBySalt groups credentials by ctap_salt (falling back to the
// prf_salt) while preserving first-appearance order.
func groupCredentialsBySalt(creds []UnlockCredential) [][]UnlockCredential {
	index := map[string]int{}
	var groups [][]UnlockCredential
	for _, c := range creds {
		k := c.CTAPSalt
		if k == "" {
			k = "prf:" + c.PRFSalt
		}
		i, ok := index[k]
		if !ok {
			i = len(groups)
			index[k] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], c)
	}
	return groups
}

// nativeHIDAssertion performs the assertion against attached HID devices,
// iterating credential groups x devices until one succeeds.
func nativeHIDAssertion(ctx context.Context, challenge, rpID, origin string, groups [][]UnlockCredential, onTouch func()) (*AssertionResult, error) {
	devices, err := enumerateHID()
	if err != nil {
		return nil, err
	}
	if len(devices) == 0 {
		return nil, ErrNoHIDDevices{}
	}
	return assertWithDevices(ctx, challenge, rpID, origin, groups, devices, onTouch)
}

// assertWithDevices tries each credential group against each device in order.
func assertWithDevices(ctx context.Context, challenge, rpID, origin string, groups [][]UnlockCredential, devices []HIDDevice, onTouch func()) (*AssertionResult, error) {
	defer func() {
		for _, d := range devices {
			_ = d.Close()
		}
	}()

	var lastErr error
	for _, group := range groups {
		for _, dev := range devices {
			res, err := assertOnDevice(ctx, dev, challenge, rpID, origin, group, onTouch)
			if err == nil {
				return res, nil
			}
			lastErr = err
			// NO_CREDENTIALS: this device does not hold any credential in the
			// group, so try the next device (and eventually the next group).
		}
	}
	if lastErr == nil {
		lastErr = errors.New("ctap2: assertion failed on all HID devices")
	}
	return nil, lastErr
}

// enumerateHID is overridable in tests to inject fake HID devices.
var enumerateHID = EnumerateHIDDevices

func assertOnDevice(ctx context.Context, dev HIDDevice, challenge, rpID, origin string, group []UnlockCredential, onTouch func()) (*AssertionResult, error) {
	ctap, err := NewCTAP2Device(dev)
	if err != nil {
		return nil, err
	}
	ctap.OnTouch = onTouch

	info, err := ctap.GetInfo(ctx)
	if err != nil {
		return nil, err
	}
	if !info.SupportsHMACSecret() {
		return nil, errors.New("ctap2: authenticator does not support hmac-secret")
	}
	protocol, err := info.PickPinProtocol()
	if err != nil {
		return nil, err
	}

	authPub, err := ctap.ClientPinKeyAgreement(ctx, protocol)
	if err != nil {
		return nil, err
	}

	platformPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	ecdhX, err := platformPriv.ECDH(authPub)
	if err != nil {
		return nil, err
	}
	aesKey, hmacKey, err := derivePinKeys(protocol, ecdhX)
	if err != nil {
		return nil, err
	}

	salt1, err := group[0].salt1()
	if err != nil {
		return nil, fmt.Errorf("ctap2: decode ctap_salt: %w", err)
	}
	saltEnc, err := pinEncrypt(protocol, aesKey, salt1)
	if err != nil {
		return nil, err
	}
	saltAuth := pinAuth(protocol, hmacKey, saltEnc)

	clientDataJSON := buildClientDataJSON(challenge, origin)
	clientDataHash := sha256.Sum256(clientDataJSON)

	allow := make([]CredentialDescriptor, 0, len(group))
	for _, c := range group {
		id, err := b64urlDecodeLoose(c.CredentialID)
		if err != nil {
			continue
		}
		allow = append(allow, CredentialDescriptor{ID: id})
	}
	if len(allow) == 0 {
		return nil, errors.New("ctap2: no decodable credential IDs in group")
	}

	resp, err := ctap.GetAssertion(ctx, AssertionRequest{
		RPID:           rpID,
		ClientDataHash: clientDataHash[:],
		AllowList:      allow,
		PinProtocol:    protocol,
		PlatformKey:    platformPriv.PublicKey(),
		SaltEnc:        saltEnc,
		SaltAuth:       saltAuth,
		Up:             true,
		UV:             false,
	})
	if err != nil {
		return nil, err
	}

	prf, err := extractPRFOutput(protocol, aesKey, resp.AuthData)
	if err != nil {
		return nil, err
	}

	return &AssertionResult{
		CredentialID:   resp.CredentialID,
		ClientDataJSON: clientDataJSON,
		AuthData:       resp.AuthData,
		Signature:      resp.Signature,
		PRFOutput:      prf,
	}, nil
}

func extractPRFOutput(protocol int64, aesKey, authData []byte) ([]byte, error) {
	if len(authData) < 37 {
		return nil, errors.New("ctap2: authData too short")
	}
	if authData[32]&0x80 == 0 {
		return nil, errors.New("ctap2: authData has no extension data (ED flag not set)")
	}
	extRaw := authData[37:]
	m, _, err := cborDecode(extRaw)
	if err != nil {
		return nil, fmt.Errorf("ctap2: decode authData extensions: %w", err)
	}
	em, ok := m.(CBORMap)
	if !ok {
		return nil, errors.New("ctap2: authData extensions not a CBOR map")
	}
	// Per CTAP 2.0/2.1 §12.5, the authenticatorData "hmac-secret" extension
	// output is a CBOR byte string carrying the AES-CBC-encrypted PRF ciphertext
	// (encrypted under the ephemeral ECDH-derived key for the selected
	// pinUvAuthProtocol). pinDecrypt below reverses that to recover the 32-byte
	// PRF output.
	encOut, ok := em.Bytes("hmac-secret")
	if !ok {
		return nil, errors.New("ctap2: hmac-secret output missing from extensions")
	}
	prf, err := pinDecrypt(protocol, aesKey, encOut)
	if err != nil {
		return nil, fmt.Errorf("ctap2: decrypt PRF output: %w", err)
	}
	if len(prf) != 32 {
		return nil, fmt.Errorf("ctap2: PRF output is %d bytes, want 32", len(prf))
	}
	return prf, nil
}

// --- HTTP orchestration ---

func (c *Config) beginUnlock(ctx context.Context, podRef string) (*UnlockBeginResponse, error) {
	var out UnlockBeginResponse
	status, body, err := c.doJSON(ctx, http.MethodPost, "/api/ssh/pods/"+podRef+"/unlock/begin", nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("unlock/begin: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	if out.Origin == "" {
		out.Origin = c.Origin
	}
	return &out, nil
}

func (c *Config) finishUnlock(ctx context.Context, podRef string, result *AssertionResult, challengeID string) error {
	status, body, err := c.doJSON(ctx, http.MethodPost, "/api/ssh/pods/"+podRef+"/unlock/finish", result.finishRequest(challengeID), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("unlock/finish: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *Config) podStatus(ctx context.Context, podRef string) (*PodStatus, error) {
	var out PodStatus
	status, body, err := c.doJSON(ctx, http.MethodGet, "/api/ssh/pods/"+podRef+"/status", nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("pod status: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	return &out, nil
}

// hidUnlock performs the native /dev/hidraw* CTAP2 unlock.
func (c *Config) hidUnlock(ctx context.Context, podRef string, onTouch func(), stderr io.Writer) error {
	begin, err := c.beginUnlock(ctx, podRef)
	if err != nil {
		return err
	}
	groups := groupCredentialsBySalt(begin.Credentials)
	result, err := nativeHIDAssertion(ctx, begin.Challenge, begin.RPID, begin.Origin, groups, onTouch)
	if err != nil {
		return err
	}
	return c.finishUnlock(ctx, podRef, result, begin.ChallengeID)
}

func b64urlDecodeLoose(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty base64url string")
	}
	s = strings.TrimRight(s, "=")
	s = strings.NewReplacer("+", "-", "/", "_").Replace(s)
	return base64.RawURLEncoding.DecodeString(s)
}
