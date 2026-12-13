package sshclient

// Pure-Go CTAPHID transport + CTAP2 `authenticatorClientPin` (getKeyAgreement) +
// `authenticatorGetAssertion` with the `hmac-secret` extension, plus the
// pinUvAuthProtocol 1 & 2 ECDH/AES-CBC/HMAC key derivation.
//
// No CGO: the transport drives a 64-byte HIDDevice (Linux /dev/hidraw* via
// hid_linux.go, or an in-memory fake in tests).

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// CTAPHID framing constants.
const (
	ctapHIDPacketSize      = 64
	ctapHIDInitPayloadLen  = 57
	ctapHIDContPayloadLen  = 59
	ctapHIDInitRespLen     = 17
	ctapHIDBroadcastCID    = 0xFFFFFFFF
	ctapHIDInit            = 0x86
	ctapHIDCBOR            = 0x90
	ctapHIDCancel          = 0x91
	ctapHIDCont            = 0x00
	ctapHIDKeepAlive       = 0xBB
	ctapHIDError           = 0xBF
	ctapHIDKeepAliveUpNeed = 0x02
)

// CTAP2 command & status codes.
const (
	ctap2GetAssertion  = 0x02
	ctap2GetInfo       = 0x04
	ctap2ClientPin     = 0x06
	ctap2StatusOK      = 0x00
	ctap2NoCredentials = 0x2E
)

// CTAP2 clientPin sub-commands.
const (
	pinSubGetKeyAgreement = 0x02
)

// CTAP2 errors.
var (
	ErrNoCredentials = errors.New("ctap2: no credentials for this RP (0x2E)")
	ErrCTAPHIDCancel = errors.New("ctap2: authenticator cancelled the request")
)

// ctapHID is a CTAPHID channel over a single HID device.
type ctapHID struct {
	dev HIDDevice
	cid uint32
}

func newCTAPHID(dev HIDDevice) (*ctapHID, error) {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	pkt := make([]byte, ctapHIDPacketSize)
	binary.BigEndian.PutUint32(pkt[0:4], ctapHIDBroadcastCID)
	pkt[4] = ctapHIDInit
	binary.BigEndian.PutUint16(pkt[5:7], uint16(len(nonce)))
	copy(pkt[7:], nonce)
	if err := dev.Write(pkt); err != nil {
		return nil, fmt.Errorf("ctaphid init write: %w", err)
	}

	resp := make([]byte, ctapHIDPacketSize)
	for {
		if err := dev.Read(resp); err != nil {
			return nil, fmt.Errorf("ctaphid init read: %w", err)
		}
		cid := binary.BigEndian.Uint32(resp[0:4])
		cmd := resp[4]
		if cmd != ctapHIDInit || cid == ctapHIDBroadcastCID || cid == 0 {
			continue // skip keepalive/error/noise during init
		}
		if bcnt := binary.BigEndian.Uint16(resp[5:7]); bcnt < ctapHIDInitRespLen {
			return nil, errors.New("ctaphid: short INIT response")
		}
		if !bytes.Equal(resp[7:15], nonce) {
			return nil, errors.New("ctaphid: INIT nonce mismatch")
		}
		return &ctapHID{dev: dev, cid: cid}, nil
	}
}

func (h *ctapHID) sendCancel() {
	pkt := make([]byte, ctapHIDPacketSize)
	binary.BigEndian.PutUint32(pkt[0:4], h.cid)
	pkt[4] = ctapHIDCancel
	_ = h.dev.Write(pkt)
}

// sendCBOR transmits a CTAPHID_CBOR command and returns the reassembled response.
// onTouch, when non-nil, is invoked at most once when the authenticator reports
// KEEPALIVE status UP_NEEDED.
func (h *ctapHID) sendCBOR(ctx context.Context, payload []byte, onTouch func()) ([]byte, error) {
	if err := h.writePackets(ctapHIDCBOR, payload); err != nil {
		return nil, err
	}
	return h.readResponse(ctx, onTouch)
}

func (h *ctapHID) writePackets(cmd byte, payload []byte) error {
	pkt := make([]byte, ctapHIDPacketSize)
	binary.BigEndian.PutUint32(pkt[0:4], h.cid)
	pkt[4] = cmd

	if len(payload) <= ctapHIDInitPayloadLen {
		binary.BigEndian.PutUint16(pkt[5:7], uint16(len(payload)))
		copy(pkt[7:], payload)
		return h.dev.Write(pkt)
	}

	binary.BigEndian.PutUint16(pkt[5:7], uint16(len(payload)))
	copy(pkt[7:], payload[:ctapHIDInitPayloadLen])
	if err := h.dev.Write(pkt); err != nil {
		return err
	}
	payload = payload[ctapHIDInitPayloadLen:]

	var seq byte
	for len(payload) > 0 {
		cont := make([]byte, ctapHIDPacketSize)
		binary.BigEndian.PutUint32(cont[0:4], h.cid)
		// Continuation frames carry the 7-bit sequence number in the CMD byte
		// position (byte 4), leaving bytes 5..63 (59 bytes) for payload.
		cont[4] = seq
		n := copy(cont[5:], payload)
		payload = payload[n:]
		if err := h.dev.Write(cont); err != nil {
			return err
		}
		seq++
	}
	return nil
}

func (h *ctapHID) readResponse(ctx context.Context, onTouch func()) ([]byte, error) {
	var touchOnce sync.Once
	fire := func() {
		if onTouch != nil {
			touchOnce.Do(onTouch)
		}
	}

	// Unblock a blocking HID read when the context is cancelled.
	stop := make(chan struct{})
	defer close(stop)
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				h.sendCancel()
				h.dev.Close()
			case <-stop:
			}
		}()
	}

	pkt := make([]byte, ctapHIDPacketSize)
	for {
		if err := h.readOne(ctx, pkt, fire); err != nil {
			return nil, err
		}
		cmd := pkt[4]
		switch cmd {
		case ctapHIDCBOR:
			total := int(binary.BigEndian.Uint16(pkt[5:7]))
			buf := make([]byte, 0, total)
			first := total
			if first > ctapHIDInitPayloadLen {
				first = ctapHIDInitPayloadLen
			}
			buf = append(buf, pkt[7:7+first]...)
			if err := h.readContinuation(ctx, &buf, total, pkt, fire); err != nil {
				return nil, err
			}
			return buf[:total], nil
		case ctapHIDKeepAlive:
			continue
		case ctapHIDError:
			code := binary.BigEndian.Uint16(pkt[5:7])
			return nil, fmt.Errorf("ctaphid error 0x%02x", code)
		case ctapHIDCancel:
			return nil, ErrCTAPHIDCancel
		default:
			continue
		}
	}
}

// readOne reads the next packet, handling keepalive (and firing the touch
// callback) inline.
func (h *ctapHID) readOne(ctx context.Context, pkt []byte, fire func()) error {
	for {
		if ctx != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
		}
		if err := h.dev.Read(pkt); err != nil {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if binary.BigEndian.Uint32(pkt[0:4]) != h.cid {
			continue
		}
		if pkt[4] == ctapHIDKeepAlive {
			if keepAliveStatus(pkt) == ctapHIDKeepAliveUpNeed {
				fire()
			}
			continue
		}
		return nil
	}
}

// keepAliveStatus extracts the KEEPALIVE status byte. Per CTAPHID framing the
// status lives in DATA[0] (pkt[7], after CID[0..3] + CMD[4] + BCNTH[5] +
// BCNTL[6]); the BCNT field carries the DATA length (1).
func keepAliveStatus(pkt []byte) byte {
	if len(pkt) < 8 {
		return 0
	}
	return pkt[7]
}

func (h *ctapHID) readContinuation(ctx context.Context, buf *[]byte, total int, pkt []byte, fire func()) error {
	var seq byte
	for len(*buf) < total {
		if err := h.readOne(ctx, pkt, fire); err != nil {
			return err
		}
		cmd := pkt[4]
		switch {
		case cmd < 0x80: // continuation frame: byte 4 is the sequence number
			if pkt[4] != seq {
				return fmt.Errorf("ctaphid: CONT sequence mismatch (got %d want %d)", pkt[4], seq)
			}
			n := total - len(*buf)
			if n > ctapHIDContPayloadLen {
				n = ctapHIDContPayloadLen
			}
			*buf = append(*buf, pkt[5:5+n]...)
			seq++
		case cmd == ctapHIDKeepAlive:
			continue
		case cmd == ctapHIDError:
			return fmt.Errorf("ctaphid error 0x%02x", binary.BigEndian.Uint16(pkt[5:7]))
		case cmd == ctapHIDCancel:
			return ErrCTAPHIDCancel
		default:
			continue
		}
	}
	return nil
}

// CTAP2Device is an authenticated CTAPHID channel exposing the CTAP2 commands
// needed for hmac-secret assertions.
type CTAP2Device struct {
	hid     *ctapHID
	OnTouch func()
}

// NewCTAP2Device performs CTAPHID_INIT and returns a ready CTAP2 client.
func NewCTAP2Device(dev HIDDevice) (*CTAP2Device, error) {
	hid, err := newCTAPHID(dev)
	if err != nil {
		return nil, err
	}
	return &CTAP2Device{hid: hid}, nil
}

// Close releases the underlying HID device.
func (d *CTAP2Device) Close() error { return d.hid.dev.Close() }

// GetInfo is the parsed authenticatorGetInfo response.
type GetInfo struct {
	Versions           []string
	Extensions         []string
	PinUvAuthProtocols []int64
	MaxMsgSize         int64
	Options            map[string]bool
}

// SupportsHMACSecret reports whether the authenticator advertises hmac-secret.
func (g *GetInfo) SupportsHMACSecret() bool {
	for _, e := range g.Extensions {
		if e == "hmac-secret" {
			return true
		}
	}
	return false
}

// PickPinProtocol returns the preferred pinUvAuthProtocol (1 if advertised,
// else 2), or an error if neither is supported.
func (g *GetInfo) PickPinProtocol() (int64, error) {
	has1, has2 := false, false
	for _, p := range g.PinUvAuthProtocols {
		if p == 1 {
			has1 = true
		}
		if p == 2 {
			has2 = true
		}
	}
	if has1 {
		return 1, nil
	}
	if has2 {
		return 2, nil
	}
	return 0, errors.New("ctap2: authenticator supports neither pinUvAuthProtocol 1 nor 2")
}

// GetInfo issues authenticatorGetInfo (0x04).
func (d *CTAP2Device) GetInfo(ctx context.Context) (*GetInfo, error) {
	payload := append([]byte{ctap2GetInfo}, cborEncode(CBORMap{})...)
	resp, err := d.hid.sendCBOR(ctx, payload, d.OnTouch)
	if err != nil {
		return nil, err
	}
	m, err := decodeCBORMap(resp)
	if err != nil {
		return nil, err
	}
	info := &GetInfo{Options: map[string]bool{}}
	if arr, ok := m.Array(1); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				info.Versions = append(info.Versions, s)
			}
		}
	}
	if arr, ok := m.Array(2); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				info.Extensions = append(info.Extensions, s)
			}
		}
	}
	if arr, ok := m.Array(6); ok {
		for _, v := range arr {
			if n, ok := asInt64(v); ok {
				info.PinUvAuthProtocols = append(info.PinUvAuthProtocols, n)
			}
		}
	}
	if n, ok := m.Int(5); ok {
		info.MaxMsgSize = n
	}
	if om, ok := m.Map(4); ok {
		for _, kv := range om {
			if ks, ok := kv.Key.(string); ok {
				if b, ok := kv.Val.(bool); ok {
					info.Options[ks] = b
				}
			}
		}
	}
	return info, nil
}

// ClientPinKeyAgreement issues authenticatorClientPin with subCommand
// getKeyAgreement (0x02) and returns the authenticator's ephemeral P-256 COSE
// EC2 public key.
func (d *CTAP2Device) ClientPinKeyAgreement(ctx context.Context, protocol int64) (*ecdh.PublicKey, error) {
	req := CBORMap{
		{int64(1), protocol},
		{int64(2), int64(pinSubGetKeyAgreement)},
	}
	payload := append([]byte{ctap2ClientPin}, cborEncode(req)...)
	resp, err := d.hid.sendCBOR(ctx, payload, d.OnTouch)
	if err != nil {
		return nil, err
	}
	m, err := decodeCBORMap(resp)
	if err != nil {
		return nil, err
	}
	keyAgreement, ok := m.Map(1)
	if !ok {
		return nil, errors.New("ctap2: missing keyAgreement COSE key")
	}
	return parseCOSEEC2Key(keyAgreement)
}

// GetAssertion issues authenticatorGetAssertion (0x02) and returns the raw
// parsed response.
func (d *CTAP2Device) GetAssertion(ctx context.Context, req AssertionRequest) (*AssertionResponse, error) {
	payload := append([]byte{ctap2GetAssertion}, buildGetAssertionCBOR(req)...)
	resp, err := d.hid.sendCBOR(ctx, payload, d.OnTouch)
	if err != nil {
		return nil, err
	}
	m, err := decodeCBORMap(resp)
	if err != nil {
		return nil, err
	}

	// CTAP2 error responses are CBOR maps {1: error_code}; success responses
	// carry a credential map under key 1 (or omit it for a single allowList
	// entry). An integer under key 1 is therefore always an error status.
	if code, ok := m.Int(1); ok && code != ctap2StatusOK {
		if code == ctap2NoCredentials {
			return nil, ErrNoCredentials
		}
		return nil, fmt.Errorf("ctap2 error 0x%02x", code)
	}

	out := &AssertionResponse{}
	if credMap, ok := m.Map(1); ok {
		if id, ok := credMap.Bytes("id"); ok {
			out.CredentialID = id
		}
	}
	if out.CredentialID == nil && len(req.AllowList) == 1 {
		out.CredentialID = req.AllowList[0].ID
	}
	authData, ok := m.Bytes(2)
	if !ok {
		return nil, errors.New("ctap2: getAssertion missing authData")
	}
	sig, ok := m.Bytes(3)
	if !ok {
		return nil, errors.New("ctap2: getAssertion missing signature")
	}
	out.AuthData = authData
	out.Signature = sig
	return out, nil
}

// CredentialDescriptor is a public-key credential ID entry.
type CredentialDescriptor struct {
	ID []byte
}

// AssertionRequest carries everything needed to build a getAssertion message.
type AssertionRequest struct {
	RPID           string
	ClientDataHash []byte
	AllowList      []CredentialDescriptor
	PinProtocol    int64
	PlatformKey    *ecdh.PublicKey
	SaltEnc        []byte
	SaltAuth       []byte
	Up             bool
	UV             bool
}

// AssertionResponse is the parsed authenticatorGetAssertion response.
type AssertionResponse struct {
	CredentialID []byte
	AuthData     []byte
	Signature    []byte
}

func buildGetAssertionCBOR(req AssertionRequest) []byte {
	allow := make(CBORArray, 0, len(req.AllowList))
	for _, c := range req.AllowList {
		allow = append(allow, CBORMap{
			{"type", "public-key"},
			{"id", c.ID},
		})
	}

	ext := CBORMap{
		{"hmac-secret", CBORMap{
			{int64(1), coseEC2PublicKey(req.PlatformKey)},
			{int64(2), req.SaltEnc},
			{int64(3), req.SaltAuth},
			{int64(4), req.PinProtocol},
		}},
	}

	options := CBORMap{{"up", req.Up}}
	if req.UV {
		options = append(options, CBORPair{"uv", true})
	}

	top := CBORMap{
		{int64(1), req.RPID},
		{int64(2), req.ClientDataHash},
		{int64(3), allow},
		{int64(4), ext},
		{int64(5), options},
	}
	return cborEncode(top)
}

func coseEC2PublicKey(pub *ecdh.PublicKey) CBORMap {
	b := pub.Bytes() // 65-byte uncompressed: 0x04 || X || Y
	return CBORMap{
		{int64(1), int64(2)},   // kty: EC2
		{int64(3), int64(-25)}, // alg: ECDH-ES + HKDF-256
		{int64(-1), int64(1)},  // crv: P-256
		{int64(-2), b[1:33]},   // x
		{int64(-3), b[33:65]},  // y
	}
}

func parseCOSEEC2Key(m CBORMap) (*ecdh.PublicKey, error) {
	kty, ok := m.Int(1)
	if !ok || kty != 2 {
		return nil, errors.New("ctap2: COSE key is not EC2 (kty=2)")
	}
	crv, ok := m.Int(-1)
	if !ok || crv != 1 {
		return nil, fmt.Errorf("ctap2: unsupported EC curve %d (want P-256)", crv)
	}
	x, okX := m.Bytes(-2)
	y, okY := m.Bytes(-3)
	if !okX || !okY || len(x) != 32 || len(y) != 32 {
		return nil, errors.New("ctap2: invalid P-256 coordinate length")
	}
	uncomp := make([]byte, 65)
	uncomp[0] = 0x04
	copy(uncomp[1:33], x)
	copy(uncomp[33:65], y)
	return ecdh.P256().NewPublicKey(uncomp)
}

// --- pinUvAuthProtocol 1 & 2 key derivation & AEAD primitives ---

func derivePinKeys(protocol int64, ecdhX []byte) (aesKey, hmacKey []byte, err error) {
	if len(ecdhX) != 32 {
		return nil, nil, errors.New("ctap2: ECDH shared secret must be 32 bytes")
	}
	switch protocol {
	case 1:
		s := sha256.Sum256(ecdhX)
		return append([]byte(nil), s[:]...), append([]byte(nil), s[:]...), nil
	case 2:
		hmacKey = hkdfSHA256(ecdhX, make([]byte, 32), []byte("CTAP2 HMAC key"))
		aesKey = hkdfSHA256(ecdhX, make([]byte, 32), []byte("CTAP2 AES key"))
		return aesKey, hmacKey, nil
	default:
		return nil, nil, fmt.Errorf("ctap2: unsupported pinUvAuthProtocol %d", protocol)
	}
}

func pinEncrypt(protocol int64, aesKey, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)

	var iv []byte
	var out []byte
	if protocol == 1 {
		iv = make([]byte, aes.BlockSize) // IV = 0^16
	} else {
		iv = make([]byte, aes.BlockSize)
		if _, err := rand.Read(iv); err != nil {
			return nil, err
		}
		out = append(out, iv...) // IV is prepended for protocol 2
	}

	cbc := cipher.NewCBCEncrypter(block, iv)
	ct := make([]byte, len(padded))
	cbc.CryptBlocks(ct, padded)
	return append(out, ct...), nil
}

func pinDecrypt(protocol int64, aesKey, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	var iv, ct []byte
	if protocol == 1 {
		iv = make([]byte, aes.BlockSize)
		ct = ciphertext
	} else {
		if len(ciphertext) < aes.BlockSize {
			return nil, errors.New("ctap2: protocol 2 ciphertext shorter than IV")
		}
		iv = ciphertext[:aes.BlockSize]
		ct = ciphertext[aes.BlockSize:]
	}
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("ctap2: ciphertext not block-aligned")
	}
	cbc := cipher.NewCBCDecrypter(block, iv)
	pt := make([]byte, len(ct))
	cbc.CryptBlocks(pt, ct)
	return pkcs7Unpad(pt, aes.BlockSize)
}

func pinAuth(protocol int64, hmacKey, saltEnc []byte) []byte {
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write(saltEnc)
	sum := mac.Sum(nil)
	if protocol == 1 {
		return sum[:16]
	}
	return sum
}

func pkcs7Pad(b []byte, blockSize int) []byte {
	pad := blockSize - len(b)%blockSize
	out := make([]byte, len(b)+pad)
	copy(out, b)
	for i := len(b); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func pkcs7Unpad(b []byte, blockSize int) ([]byte, error) {
	if len(b) == 0 || len(b)%blockSize != 0 {
		return nil, errors.New("ctap2: invalid PKCS7 length")
	}
	pad := int(b[len(b)-1])
	if pad == 0 || pad > blockSize || pad > len(b) {
		return nil, errors.New("ctap2: invalid PKCS7 padding")
	}
	for _, v := range b[len(b)-pad:] {
		if int(v) != pad {
			return nil, errors.New("ctap2: invalid PKCS7 padding")
		}
	}
	return b[:len(b)-pad], nil
}

func hkdfSHA256(ikm, salt, info []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	extract := hmac.New(sha256.New, salt)
	extract.Write(ikm)
	prk := extract.Sum(nil)

	expand := hmac.New(sha256.New, prk)
	expand.Write(info)
	expand.Write([]byte{0x01})
	return expand.Sum(nil)
}

// --- CBOR decode helpers ---

func decodeCBORMap(data []byte) (CBORMap, error) {
	v, rest, err := cborDecode(data)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, errors.New("ctap2: trailing bytes after CBOR map")
	}
	m, ok := v.(CBORMap)
	if !ok {
		return nil, errors.New("ctap2: response is not a CBOR map")
	}
	return m, nil
}

// verifyNoCreds reports whether the raw error is a CTAP2_ERR_NO_CREDENTIALS.
func isNoCredentialsErr(err error) bool {
	return errors.Is(err, ErrNoCredentials)
}
