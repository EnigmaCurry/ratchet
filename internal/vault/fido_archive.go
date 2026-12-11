package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

	// VaultEnvelope (optional) is the multi-key + offline-recovery-key envelope.
	// When present, the archive key is additionally ECIES-sealed to the Vault
	// public key so any enrolled FIDO2 key or the Offline Recovery Key can decrypt
	// the archive without the original key's PRF output. Because it lives inside
	// the JSON header, chunk 0's AAD authenticates it in full. Legacy v1 archives
	// without this field remain 100% compatible.
	VaultEnvelope *FIDOArchiveVaultEnvelope `json:"vault_envelope,omitempty"`
}

// FIDOArchiveVaultCredSlot records one enrolled FIDO2 key's PRF-wrapped Vault
// private-key slot, embedded in an exported archive's `vault_envelope`.
type FIDOArchiveVaultCredSlot struct {
	CredentialID     string   `json:"credential_id"` // base64url no padding
	Name             string   `json:"name,omitempty"`
	PRFSaltB64       string   `json:"prf_salt_b64"`                // base64url 32 bytes
	WrappedKey       string   `json:"wrapped_key"`                 // base64 StdEncoding (WrapVaultKeyWithPRF output)
	UserVerification string   `json:"user_verification,omitempty"` // "discouraged" | "required" | "preferred"
	Transports       []string `json:"transports,omitempty"`
}

// FIDOArchiveVaultEnvelope is the multi-key / offline-recovery-key decryption
// envelope carried inside a RFIDO7Z v1 archive header.
type FIDOArchiveVaultEnvelope struct {
	User               string                     `json:"user"`
	PublicKeyB64       string                     `json:"public_key_b64"`                 // base64 StdEncoding (65-byte uncompressed P-256 0x04||X||Y)
	PRFSaltB64         string                     `json:"prf_salt_b64"`                   // base64url 32-byte Vault PRF salt
	SealedKeyB64       string                     `json:"sealed_key_b64"`                 // base64 StdEncoding of 65B ephPub || 12B nonce || 48B GCM(archiveKey32)
	RecoverySaltB64    string                     `json:"recovery_salt_b64,omitempty"`    // base64 StdEncoding 16-byte PBKDF2 salt
	RecoveryWrappedKey string                     `json:"recovery_wrapped_key,omitempty"` // base64 StdEncoding (WrapVaultKeyWithRecovery output)
	PBKDF2Iter         int                        `json:"pbkdf2_iter,omitempty"`          // 100000 (recoveryPBKDF2Iter)
	Credentials        []FIDOArchiveVaultCredSlot `json:"credentials,omitempty"`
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

// SealFIDOArchiveKeyToPublicKey ECIES-seals a 32-byte archive key to the Vault's
// P-256 public key, returning base64.StdEncoding(ephPub65 || nonce12 || ct48).
func SealFIDOArchiveKeyToPublicKey(vaultPubB64, rpID string, archiveKey []byte) (string, error) {
	if strings.TrimSpace(rpID) == "" {
		return "", errors.New("fido archive: rpID must not be empty")
	}
	if len(archiveKey) != 32 {
		return "", errors.New("fido archive: archive key must be 32 bytes")
	}
	pubRaw, err := DecodeBase64Loose(vaultPubB64)
	if err != nil || len(pubRaw) != p256UncompPubLen {
		return "", errors.New("fido archive: invalid vault public key (expected 65-byte uncompressed P-256)")
	}
	recipientPub, err := ecdh.P256().NewPublicKey(pubRaw)
	if err != nil {
		return "", fmt.Errorf("fido archive: parse vault public key: %w", err)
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

	aesKey := hkdfSHA256(shared, ephPubBytes, []byte("ratchet-fido-7z-ecies-v1:"+rpID))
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
	ct := gcm.Seal(nil, nonce, archiveKey, []byte("fido7z-archive-key-v1:"+rpID))

	envelope := make([]byte, 0, len(ephPubBytes)+len(nonce)+len(ct))
	envelope = append(envelope, ephPubBytes...)
	envelope = append(envelope, nonce...)
	envelope = append(envelope, ct...)
	return base64.StdEncoding.EncodeToString(envelope), nil
}

// UnsealFIDOArchiveKeyWithPrivateKey decrypts an ECIES-sealed 32-byte archive
// key using the transiently unwrapped 32-byte P-256 Vault private key.
func UnsealFIDOArchiveKeyWithPrivateKey(vaultPrivBytes []byte, rpID, sealedB64 string) ([]byte, error) {
	if strings.TrimSpace(rpID) == "" || strings.TrimSpace(sealedB64) == "" {
		return nil, errors.New("fido archive: missing rpID or sealed archive key")
	}
	priv, err := ecdh.P256().NewPrivateKey(vaultPrivBytes)
	if err != nil {
		return nil, fmt.Errorf("fido archive: invalid vault private key: %w", err)
	}
	raw, err := DecodeBase64Loose(sealedB64)
	if err != nil {
		return nil, fmt.Errorf("fido archive: decode ECIES envelope: %w", err)
	}
	if len(raw) < p256UncompPubLen+12+16+32 {
		return nil, errors.New("fido archive: ECIES envelope too short")
	}
	ephPubBytes := raw[:p256UncompPubLen]
	ephPub, err := ecdh.P256().NewPublicKey(ephPubBytes)
	if err != nil {
		return nil, fmt.Errorf("fido archive: invalid ephemeral public key: %w", err)
	}
	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(shared)

	aesKey := hkdfSHA256(shared, ephPubBytes, []byte("ratchet-fido-7z-ecies-v1:"+rpID))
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
	archiveKey, err := gcm.Open(nil, nonce, ct, []byte("fido7z-archive-key-v1:"+rpID))
	if err != nil {
		return nil, errors.New("fido archive: failed to unseal archive key")
	}
	if len(archiveKey) != 32 {
		ZeroBytes(archiveKey)
		return nil, errors.New("fido archive: invalid unsealed archive key length")
	}
	return archiveKey, nil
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

	// When a Vault envelope is attached, seal the derived 32-byte archive key to
	// the Vault public key (ECIES) so any enrolled FIDO2 key or the Offline
	// Recovery Key can decrypt the archive later — all before marshaling the
	// header JSON so chunk 0's AAD authenticates the whole envelope.
	if header.VaultEnvelope != nil &&
		strings.TrimSpace(header.VaultEnvelope.PublicKeyB64) != "" &&
		strings.TrimSpace(header.VaultEnvelope.SealedKeyB64) == "" {
		sealed, err := SealFIDOArchiveKeyToPublicKey(header.VaultEnvelope.PublicKeyB64, header.RPID, key)
		if err != nil {
			return nil, err
		}
		header.VaultEnvelope.SealedKeyB64 = sealed
	}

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

// ParseFIDOArchiveHeader validates magic + header length and returns the parsed
// JSON header plus the byte offset at which the chunked ciphertext begins.
func ParseFIDOArchiveHeader(archive []byte) (FIDOArchiveHeader, int, error) {
	var header FIDOArchiveHeader
	if len(archive) < 12 {
		return header, 0, errors.New("fido archive: truncated (missing magic/header length)")
	}
	if string(archive[:8]) != FIDOArchiveMagic {
		return header, 0, errors.New("fido archive: bad magic")
	}
	headerLen := int(binary.BigEndian.Uint32(archive[8:12]))
	if headerLen < 1 || headerLen > fidoArchiveMaxHeaderLen {
		return header, 0, errors.New("fido archive: invalid header length")
	}
	if len(archive) < 12+headerLen+16 {
		return header, 0, errors.New("fido archive: truncated (no ciphertext)")
	}
	if err := json.Unmarshal(archive[12:12+headerLen], &header); err != nil {
		return header, 0, fmt.Errorf("fido archive: parse header: %w", err)
	}
	return header, 12 + headerLen, nil
}

// OpenFIDOArchiveWithKey is the shared chunk-decryption core: it decrypts a
// RFIDO7Z v1 archive using an already-derived 32-byte archive key.
func OpenFIDOArchiveWithKey(archive []byte, archiveKey []byte) (FIDOArchiveHeader, []byte, error) {
	header, offset, err := ParseFIDOArchiveHeader(archive)
	if err != nil {
		return header, nil, err
	}
	if len(archiveKey) != 32 {
		return header, nil, errors.New("fido archive: archive key must be 32 bytes")
	}

	chunkSize, err := resolveFIDOArchiveChunkSize(&header)
	if err != nil {
		return header, nil, err
	}

	noncePrefix, err := base64.RawURLEncoding.DecodeString(header.NoncePrefix)
	if err != nil || len(noncePrefix) != 7 {
		return header, nil, errors.New("fido archive: invalid nonce_prefix (expected 7 bytes)")
	}

	gcm, err := fidoGCM(archiveKey)
	if err != nil {
		return header, nil, err
	}

	prefixAndHeader := archive[:offset]
	remaining := archive[offset:]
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

// OpenFIDOArchive decrypts a legacy RFIDO7Z v1 archive using the hardware key's
// WebAuthn PRF output, returning the parsed header and recovered plaintext bytes.
func OpenFIDOArchive(archive []byte, prfOutput []byte) (FIDOArchiveHeader, []byte, error) {
	header, _, err := ParseFIDOArchiveHeader(archive)
	if err != nil {
		return header, nil, err
	}
	key, err := deriveFIDOArchiveKey(header, prfOutput)
	if err != nil {
		return header, nil, err
	}
	defer ZeroBytes(key)
	return OpenFIDOArchiveWithKey(archive, key)
}

// OpenFIDOArchiveWithVaultKey unseals the archive key from the header's
// `vault_envelope.sealed_key_b64` using the unwrapped 32-byte Vault private key,
// then decrypts the chunks. This proves "after-the-fact" decryption with any
// newly enrolled FIDO2 key or a rotated Offline Recovery Key.
func OpenFIDOArchiveWithVaultKey(archive []byte, vaultPrivBytes []byte) (FIDOArchiveHeader, []byte, error) {
	header, _, err := ParseFIDOArchiveHeader(archive)
	if err != nil {
		return header, nil, err
	}
	if header.VaultEnvelope == nil || strings.TrimSpace(header.VaultEnvelope.SealedKeyB64) == "" {
		return header, nil, errors.New("fido archive: archive has no vault_envelope.sealed_key_b64")
	}
	archiveKey, err := UnsealFIDOArchiveKeyWithPrivateKey(vaultPrivBytes, header.RPID, header.VaultEnvelope.SealedKeyB64)
	if err != nil {
		return header, nil, err
	}
	defer ZeroBytes(archiveKey)
	return OpenFIDOArchiveWithKey(archive, archiveKey)
}

// findFIDOArchiveCredSlot returns the credential slot matching credIDB64,
// checking extraSlots first (after-the-fact enrollments) then the envelope's
// embedded credentials.
func findFIDOArchiveCredSlot(extraSlots, embedded []FIDOArchiveVaultCredSlot, credIDB64 string) (FIDOArchiveVaultCredSlot, bool) {
	credIDB64 = strings.TrimSpace(credIDB64)
	for _, s := range extraSlots {
		if strings.TrimSpace(s.CredentialID) == credIDB64 {
			return s, true
		}
	}
	for _, s := range embedded {
		if strings.TrimSpace(s.CredentialID) == credIDB64 {
			return s, true
		}
	}
	return FIDOArchiveVaultCredSlot{}, false
}

// OpenFIDOArchiveWithCredentialPRF decrypts an archive using a FIDO2 key's
// WebAuthn PRF output. It unwraps the Vault private key from the matching
// credential slot (extraSlots first, then the header's `vault_envelope.credentials`),
// then unseals the archive key. When the archive has no `vault_envelope` and the
// credential matches the legacy `header.credential_id`, it falls back to the
// legacy direct PRF-derived key path.
func OpenFIDOArchiveWithCredentialPRF(archive []byte, credIDB64, prfOutputB64 string, extraSlots ...FIDOArchiveVaultCredSlot) (FIDOArchiveHeader, []byte, error) {
	header, _, err := ParseFIDOArchiveHeader(archive)
	if err != nil {
		return header, nil, err
	}
	if header.VaultEnvelope == nil {
		if strings.TrimSpace(credIDB64) != strings.TrimSpace(header.CredentialID) {
			return header, nil, errors.New("fido archive: credential does not match archived credential_id and archive has no vault_envelope")
		}
		prfBytes, err := DecodeBase64Loose(prfOutputB64)
		if err != nil || len(prfBytes) < 32 {
			return header, nil, errors.New("fido archive: invalid WebAuthn PRF output (expected >= 32 bytes)")
		}
		defer ZeroBytes(prfBytes)
		return OpenFIDOArchive(archive, prfBytes)
	}

	slot, ok := findFIDOArchiveCredSlot(extraSlots, header.VaultEnvelope.Credentials, credIDB64)
	if !ok {
		return header, nil, errors.New("fido archive: credential not found in vault_envelope credentials")
	}
	vaultPriv, err := UnwrapVaultKeyWithPRF(header.VaultEnvelope.User, credIDB64, prfOutputB64, slot.WrappedKey)
	if err != nil {
		return header, nil, err
	}
	defer ZeroBytes(vaultPriv)
	return OpenFIDOArchiveWithVaultKey(archive, vaultPriv)
}

// OpenFIDOArchiveWithRecoveryKey decrypts an archive using the user's 256-bit
// Offline Recovery Key: unwrap the Vault private key from the recovery slot,
// then unseal the archive key and decrypt the chunks.
func OpenFIDOArchiveWithRecoveryKey(archive []byte, recoveryKey string) (FIDOArchiveHeader, []byte, error) {
	header, _, err := ParseFIDOArchiveHeader(archive)
	if err != nil {
		return header, nil, err
	}
	if header.VaultEnvelope == nil {
		return header, nil, errors.New("fido archive: archive has no vault_envelope")
	}
	iter := header.VaultEnvelope.PBKDF2Iter
	if iter <= 0 {
		iter = recoveryPBKDF2Iter
	}
	vaultPriv, err := UnwrapVaultKeyWithRecoveryIter(header.VaultEnvelope.User, recoveryKey, header.VaultEnvelope.RecoverySaltB64, header.VaultEnvelope.RecoveryWrappedKey, iter)
	if err != nil {
		return header, nil, err
	}
	defer ZeroBytes(vaultPriv)
	return OpenFIDOArchiveWithVaultKey(archive, vaultPriv)
}
