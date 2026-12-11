package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

// RFIDO7Z v1 is the binary archive format shared by the browser WebCrypto
// implementation, this Go reference, and the offline Python CLI decryptor.
// Layout:
//
//	[0:8]    magic ("RFIDO7Z\x01")
//	[8:12]   headerLen (uint32 big-endian; 1 <= headerLen <= 65536)
//	[12:12+headerLen] header JSON (UTF-8)
//	[12+headerLen:]   chunked AES-256-GCM ciphertext (each chunk = ciphertext||tag,
//	                  the 12-byte nonce is derived, never stored)
const (
	// FIDOArchiveMagic is the 8-byte file magic for the RFIDO7Z v1 format.
	FIDOArchiveMagic = "RFIDO7Z\x01"

	// FIDOArchiveDefaultChunkSize is the default plaintext chunk size (1 MiB).
	FIDOArchiveDefaultChunkSize = 1 << 20

	fidoArchiveMinChunkSize = 1024
	fidoArchiveMaxChunkSize = 16 << 20 // 16777216
	fidoArchiveMaxHeaderLen = 65536
)

// FIDOArchiveHeader is the JSON header of a RFIDO7Z v1 archive.
type FIDOArchiveHeader struct {
	Version          int      `json:"v"`
	KDF              string   `json:"kdf"`        // "hkdf-sha256"
	AEAD             string   `json:"aead"`       // "aes-256-gcm-chunked"
	ChunkSize        int      `json:"chunk_size"` // default 1048576 (1024..16777216)
	RPID             string   `json:"rp_id"`
	CredentialID     string   `json:"credential_id"` // base64url no padding
	Transports       []string `json:"transports,omitempty"`
	UserVerification string   `json:"user_verification"` // "preferred" | "required" | "discouraged"
	UV               bool     `json:"uv"`                // authenticatorData flag 0x04
	PRFSalt          string   `json:"prf_salt"`          // base64url 32 bytes
	HKDFSalt         string   `json:"hkdf_salt"`         // base64url 32 bytes
	NoncePrefix      string   `json:"nonce_prefix"`      // base64url 7 bytes
	Filename         string   `json:"filename"`
	CreatedAt        string   `json:"created_at"`
}

// WebAuthnPRFSaltToCTAP converts a WebAuthn PRF salt into the CTAP2
// `hmac-secret` salt: sha256("WebAuthn PRF\x00" || prfSalt).
func WebAuthnPRFSaltToCTAP(prfSalt []byte) [32]byte {
	return sha256.Sum256(append([]byte("WebAuthn PRF\x00"), prfSalt...))
}

// fidoNonce builds the deterministic 12-byte GCM nonce:
// noncePrefix (7 bytes) || chunkIndex (4 bytes BE) || finalFlag (1 byte).
func fidoNonce(noncePrefix []byte, chunkIndex uint32, finalFlag byte) []byte {
	nonce := make([]byte, 12)
	copy(nonce[:7], noncePrefix)
	binary.BigEndian.PutUint32(nonce[7:11], chunkIndex)
	nonce[11] = finalFlag
	return nonce
}

// fidoChunkAAD returns the GCM additional authenticated data for a chunk:
// the magic+header prefix for chunk 0, empty for every later chunk.
func fidoChunkAAD(chunkIndex uint32, prefixAndHeader []byte) []byte {
	if chunkIndex == 0 {
		return prefixAndHeader
	}
	return nil
}

// deriveFIDOArchiveKey derives the 32-byte AES-256 key from the hardware PRF
// output and the header's HKDF salt, bound to rpId + credential ID.
func deriveFIDOArchiveKey(header FIDOArchiveHeader, prfOutput []byte) ([]byte, error) {
	if len(prfOutput) < 32 {
		return nil, errors.New("fido archive: WebAuthn PRF output must be >= 32 bytes")
	}
	hkdfSalt, err := base64.RawURLEncoding.DecodeString(header.HKDFSalt)
	if err != nil || len(hkdfSalt) != 32 {
		return nil, errors.New("fido archive: invalid hkdf_salt (expected 32 bytes)")
	}
	info := []byte("ratchet-fido-7z-v1:" + header.RPID + ":" + header.CredentialID)
	return hkdfSHA256(prfOutput[:32], hkdfSalt, info), nil
}

func resolveFIDOArchiveChunkSize(header *FIDOArchiveHeader) (int, error) {
	cs := header.ChunkSize
	if cs == 0 {
		cs = FIDOArchiveDefaultChunkSize
	}
	if cs < fidoArchiveMinChunkSize || cs > fidoArchiveMaxChunkSize {
		return 0, fmt.Errorf("fido archive: chunk_size %d out of range (%d..%d)", cs, fidoArchiveMinChunkSize, fidoArchiveMaxChunkSize)
	}
	return cs, nil
}

func fidoGCM(key []byte) (cipher.AEAD, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(blk)
}

// SealFIDOArchive encrypts plaintext into a complete RFIDO7Z v1 archive using
// the chunked AES-256-GCM framing shared with the browser and Python CLI.
func SealFIDOArchive(header FIDOArchiveHeader, prfOutput []byte, plaintext []byte) ([]byte, error) {
	if header.KDF == "" {
		header.KDF = "hkdf-sha256"
	}
	if header.AEAD == "" {
		header.AEAD = "aes-256-gcm-chunked"
	}
	if header.Version == 0 {
		header.Version = 1
	}
	chunkSize, err := resolveFIDOArchiveChunkSize(&header)
	if err != nil {
		return nil, err
	}
	header.ChunkSize = chunkSize

	noncePrefix, err := base64.RawURLEncoding.DecodeString(header.NoncePrefix)
	if err != nil || len(noncePrefix) != 7 {
		return nil, errors.New("fido archive: invalid nonce_prefix (expected 7 bytes)")
	}

	key, err := deriveFIDOArchiveKey(header, prfOutput)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(key)

	gcm, err := fidoGCM(key)
	if err != nil {
		return nil, err
	}

	headerJSON, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(headerJSON) < 1 || len(headerJSON) > fidoArchiveMaxHeaderLen {
		return nil, fmt.Errorf("fido archive: header length %d out of range", len(headerJSON))
	}

	out := make([]byte, 0, 12+len(headerJSON)+len(plaintext)+16)
	out = append(out, FIDOArchiveMagic...)
	var hlen [4]byte
	binary.BigEndian.PutUint32(hlen[:], uint32(len(headerJSON)))
	out = append(out, hlen[:]...)
	out = append(out, headerJSON...)
	prefixAndHeader := out[:12+len(headerJSON)]

	pos := 0
	rem := len(plaintext)
	var chunkIndex uint32
	for {
		if rem > chunkSize {
			nonce := fidoNonce(noncePrefix, chunkIndex, 0x00)
			ct := gcm.Seal(nil, nonce, plaintext[pos:pos+chunkSize], fidoChunkAAD(chunkIndex, prefixAndHeader))
			out = append(out, ct...)
			pos += chunkSize
			rem -= chunkSize
			chunkIndex++
			continue
		}
		nonce := fidoNonce(noncePrefix, chunkIndex, 0x01)
		ct := gcm.Seal(nil, nonce, plaintext[pos:], fidoChunkAAD(chunkIndex, prefixAndHeader))
		out = append(out, ct...)
		break
	}
	return out, nil
}

// OpenFIDOArchive decrypts a RFIDO7Z v1 archive, returning the parsed header
// and the recovered plaintext bytes.
func OpenFIDOArchive(archive []byte, prfOutput []byte) (FIDOArchiveHeader, []byte, error) {
	var header FIDOArchiveHeader
	if len(archive) < 12 {
		return header, nil, errors.New("fido archive: truncated (missing magic/header length)")
	}
	if string(archive[:8]) != FIDOArchiveMagic {
		return header, nil, errors.New("fido archive: bad magic")
	}
	headerLen := int(binary.BigEndian.Uint32(archive[8:12]))
	if headerLen < 1 || headerLen > fidoArchiveMaxHeaderLen {
		return header, nil, errors.New("fido archive: invalid header length")
	}
	if len(archive) < 12+headerLen+16 {
		return header, nil, errors.New("fido archive: truncated (no ciphertext)")
	}
	prefixAndHeader := archive[:12+headerLen]
	if err := json.Unmarshal(archive[12:12+headerLen], &header); err != nil {
		return header, nil, fmt.Errorf("fido archive: parse header: %w", err)
	}

	chunkSize, err := resolveFIDOArchiveChunkSize(&header)
	if err != nil {
		return header, nil, err
	}

	noncePrefix, err := base64.RawURLEncoding.DecodeString(header.NoncePrefix)
	if err != nil || len(noncePrefix) != 7 {
		return header, nil, errors.New("fido archive: invalid nonce_prefix (expected 7 bytes)")
	}

	key, err := deriveFIDOArchiveKey(header, prfOutput)
	if err != nil {
		return header, nil, err
	}
	defer ZeroBytes(key)

	gcm, err := fidoGCM(key)
	if err != nil {
		return header, nil, err
	}

	remaining := archive[12+headerLen:]
	var plaintext []byte
	var chunkIndex uint32
	for len(remaining) > 0 {
		if len(remaining) < 16 {
			return header, nil, errors.New("fido archive: truncated chunk")
		}
		var chunk []byte
		var finalFlag byte
		if len(remaining) > chunkSize+16 {
			chunk = remaining[:chunkSize+16]
			finalFlag = 0x00
		} else {
			chunk = remaining
			finalFlag = 0x01
		}
		nonce := fidoNonce(noncePrefix, chunkIndex, finalFlag)
		pt, err := gcm.Open(nil, nonce, chunk, fidoChunkAAD(chunkIndex, prefixAndHeader))
		if err != nil {
			return header, nil, fmt.Errorf("fido archive: decrypt chunk %d: %w", chunkIndex, err)
		}
		plaintext = append(plaintext, pt...)
		remaining = remaining[len(chunk):]
		chunkIndex++
		if chunkIndex > 1<<20 {
			return header, nil, errors.New("fido archive: too many chunks")
		}
	}
	return header, plaintext, nil
}
