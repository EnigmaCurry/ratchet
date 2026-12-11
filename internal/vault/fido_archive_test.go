package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex %q: %v", s, err)
	}
	return b
}

func fidoTestHeader(chunkSize int) FIDOArchiveHeader {
	return FIDOArchiveHeader{
		Version:          1,
		KDF:              "hkdf-sha256",
		AEAD:             "aes-256-gcm-chunked",
		ChunkSize:        chunkSize,
		RPID:             "example.com",
		CredentialID:     base64.RawURLEncoding.EncodeToString([]byte("cred-1234")),
		Transports:       []string{"usb"},
		UserVerification: "preferred",
		UV:               true,
		PRFSalt:          base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x01}, 32)),
		HKDFSalt:         base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x02}, 32)),
		NoncePrefix:      base64.RawURLEncoding.EncodeToString([]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77}),
		Filename:         "workspace.7z",
		CreatedAt:        "2024-01-01T00:00:00Z",
	}
}

func fidoTestPRF() []byte {
	return bytes.Repeat([]byte{0xab}, 32)
}

// fidoHeaderLen extracts the header length from a sealed archive.
func fidoHeaderLen(t *testing.T, archive []byte) int {
	t.Helper()
	if len(archive) < 12 {
		t.Fatalf("archive too short: %d", len(archive))
	}
	return int(binary.BigEndian.Uint32(archive[8:12]))
}

func TestWebAuthnPRFSaltToCTAP(t *testing.T) {
	zero := WebAuthnPRFSaltToCTAP(make([]byte, 32))
	wantZero := mustDecodeHex(t, "4f24c9221e0ed3b764b4558a0d880ecea08117d62f2bdc13ae2c6c3ea662e3a1")
	if !bytes.Equal(zero[:], wantZero) {
		t.Fatalf("zero salt CTAP = %x, want %x", zero, wantZero)
	}

	seq := make([]byte, 32)
	for i := range seq {
		seq[i] = byte(i)
	}
	gotSeq := WebAuthnPRFSaltToCTAP(seq)
	wantSeq := mustDecodeHex(t, "dc1f4f3b3d759586245d5de7e2e115d2a056a2df27109db7cef9b4b3a89bb106")
	if !bytes.Equal(gotSeq[:], wantSeq) {
		t.Fatalf("seq salt CTAP = %x, want %x", gotSeq, wantSeq)
	}
}

func fidoRoundTrip(t *testing.T, chunkSize int, plaintext []byte) []byte {
	t.Helper()
	archive, err := SealFIDOArchive(fidoTestHeader(chunkSize), fidoTestPRF(), plaintext)
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}
	gotHeader, gotPlain, err := OpenFIDOArchive(archive, fidoTestPRF())
	if err != nil {
		t.Fatalf("OpenFIDOArchive: %v", err)
	}
	if !bytes.Equal(gotPlain, plaintext) {
		t.Fatalf("roundtrip plaintext mismatch: got %d bytes, want %d", len(gotPlain), len(plaintext))
	}
	if gotHeader.RPID != "example.com" || gotHeader.CredentialID == "" {
		t.Fatalf("unexpected header after roundtrip: %+v", gotHeader)
	}
	return archive
}

func TestFIDOArchiveRoundTrips(t *testing.T) {
	const cs = 1024

	t.Run("empty", func(t *testing.T) {
		archive := fidoRoundTrip(t, cs, []byte{})
		hlen := fidoHeaderLen(t, archive)
		if ctLen := len(archive) - (12 + hlen); ctLen != 16 {
			t.Fatalf("empty plaintext must yield one 16-byte final chunk, got ciphertext len %d", ctLen)
		}
	})

	t.Run("17-bytes", func(t *testing.T) {
		fidoRoundTrip(t, cs, bytes.Repeat([]byte{0x5a}, 17))
	})

	t.Run("exact-chunk-size", func(t *testing.T) {
		archive := fidoRoundTrip(t, cs, bytes.Repeat([]byte{0x5a}, cs))
		hlen := fidoHeaderLen(t, archive)
		if ctLen := len(archive) - (12 + hlen); ctLen != cs+16 {
			t.Fatalf("exact chunk_size must yield a single final chunk (%d), got %d", cs+16, ctLen)
		}
	})

	t.Run("chunk-size-plus-one", func(t *testing.T) {
		archive := fidoRoundTrip(t, cs, bytes.Repeat([]byte{0x5a}, cs+1))
		hlen := fidoHeaderLen(t, archive)
		// One non-final chunk (cs+16) plus one 1-byte final chunk (1+16).
		if ctLen := len(archive) - (12 + hlen); ctLen != (cs+16)+(1+16) {
			t.Fatalf("chunk_size+1 framing = %d, want %d", ctLen, (cs+16)+(1+16))
		}
	})

	t.Run("three-chunks-plus-500", func(t *testing.T) {
		fidoRoundTrip(t, cs, bytes.Repeat([]byte{0x5a}, 3*cs+500))
	})

	t.Run("large-17-bytes", func(t *testing.T) {
		// Default (1 MiB) chunk size must still round-trip small payloads.
		fidoRoundTrip(t, 0, bytes.Repeat([]byte{0x7e}, 17))
	})
}

func TestFIDOArchiveHeaderAADTamperingFails(t *testing.T) {
	const cs = 1024
	archive, err := SealFIDOArchive(fidoTestHeader(cs), fidoTestPRF(), bytes.Repeat([]byte{0x5a}, 2000))
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}

	// Flip `"v":1` -> `"v":2` inside the header JSON (valid JSON, same length):
	// this changes the chunk-0 AAD, so authentication must fail.
	tampered := bytes.Replace(archive, []byte(`"v":1`), []byte(`"v":2`), 1)
	if bytes.Equal(tampered, archive) {
		t.Fatal("tamper did not modify the archive")
	}
	if _, _, err := OpenFIDOArchive(tampered, fidoTestPRF()); err == nil {
		t.Fatal("expected header AAD tampering to fail decryption")
	}
}

func TestFIDOArchiveWrongPRFFails(t *testing.T) {
	const cs = 1024
	archive, err := SealFIDOArchive(fidoTestHeader(cs), fidoTestPRF(), []byte("hello world"))
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}
	wrongPRF := bytes.Repeat([]byte{0xcd}, 32)
	if _, _, err := OpenFIDOArchive(archive, wrongPRF); err == nil {
		t.Fatal("expected wrong PRF output to fail decryption")
	}
}

func TestFIDOArchiveTruncatedMultiChunkFails(t *testing.T) {
	const cs = 1024
	archive, err := SealFIDOArchive(fidoTestHeader(cs), fidoTestPRF(), bytes.Repeat([]byte{0x5a}, 3*cs+500))
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}

	// Drop the last 10 bytes of the final chunk's tag/ciphertext.
	truncated := archive[:len(archive)-10]
	if _, _, err := OpenFIDOArchive(truncated, fidoTestPRF()); err == nil {
		t.Fatal("expected truncated multi-chunk archive to fail decryption")
	}
}

func TestFIDOArchiveBadMagicAndShortHeader(t *testing.T) {
	archive, err := SealFIDOArchive(fidoTestHeader(1024), fidoTestPRF(), []byte("x"))
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}

	badMagic := append([]byte(nil), archive...)
	badMagic[0] = 'X'
	if _, _, err := OpenFIDOArchive(badMagic, fidoTestPRF()); err == nil {
		t.Fatal("expected bad magic to fail")
	}

	if _, _, err := OpenFIDOArchive(archive[:10], fidoTestPRF()); err == nil {
		t.Fatal("expected short archive to fail")
	}
}

func fidoB64URL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestFIDOArchiveVaultEnvelopeMultiKeyAndRecovery(t *testing.T) {
	const cs = 1024
	const user = "offline-test-user"
	const rpID = "example.com"

	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	defer ZeroBytes(vaultPriv)

	recoveryKey, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey: %v", err)
	}
	recSaltB64, recWrappedB64, err := WrapVaultKeyWithRecovery(vaultPriv, user, recoveryKey)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithRecovery: %v", err)
	}

	vaultPRFSaltB64, err := GeneratePRFSalt()
	if err != nil {
		t.Fatalf("GeneratePRFSalt: %v", err)
	}

	// Key A (original archive key).
	credAB64 := fidoB64URL([]byte("cred-a"))
	prfA := bytes.Repeat([]byte{0xa1}, 32)
	prfAB64 := fidoB64URL(prfA)
	wrappedA, err := WrapVaultKeyWithPRF(vaultPriv, user, credAB64, prfAB64)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF A: %v", err)
	}
	slotA := FIDOArchiveVaultCredSlot{
		CredentialID:     credAB64,
		Name:             "Key A",
		PRFSaltB64:       vaultPRFSaltB64,
		WrappedKey:       wrappedA,
		UserVerification: "required",
		Transports:       []string{"usb"},
	}

	// Key B (backup).
	credBB64 := fidoB64URL([]byte("cred-b"))
	prfB := bytes.Repeat([]byte{0xb2}, 32)
	prfBB64 := fidoB64URL(prfB)
	wrappedB, err := WrapVaultKeyWithPRF(vaultPriv, user, credBB64, prfBB64)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF B: %v", err)
	}
	slotB := FIDOArchiveVaultCredSlot{
		CredentialID:     credBB64,
		Name:             "Key B",
		PRFSaltB64:       vaultPRFSaltB64,
		WrappedKey:       wrappedB,
		UserVerification: "discouraged",
		Transports:       []string{"nfc"},
	}

	env := &FIDOArchiveVaultEnvelope{
		User:               user,
		PublicKeyB64:       vaultPubB64,
		PRFSaltB64:         vaultPRFSaltB64,
		RecoverySaltB64:    recSaltB64,
		RecoveryWrappedKey: recWrappedB64,
		PBKDF2Iter:         100000,
		Credentials:        []FIDOArchiveVaultCredSlot{slotA, slotB},
	}

	header := fidoTestHeader(cs)
	header.RPID = rpID
	header.CredentialID = credAB64
	header.PRFSalt = vaultPRFSaltB64
	header.VaultEnvelope = env

	plaintext := bytes.Repeat([]byte{0x5a}, 2500)
	archive, err := SealFIDOArchive(header, prfA, plaintext)
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}

	if strings.TrimSpace(env.SealedKeyB64) == "" {
		t.Fatal("SealFIDOArchive did not auto-seal vault_envelope.sealed_key_b64")
	}

	// 1. Decrypt with original Key A: legacy direct AND credential-PRF path.
	if _, got, err := OpenFIDOArchive(archive, prfA); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("legacy OpenFIDOArchive with Key A: err=%v", err)
	}
	if _, got, err := OpenFIDOArchiveWithCredentialPRF(archive, credAB64, prfAB64); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("OpenFIDOArchiveWithCredentialPRF Key A: err=%v", err)
	}

	// 2. Decrypt with Backup Key B.
	if _, got, err := OpenFIDOArchiveWithCredentialPRF(archive, credBB64, prfBB64); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("OpenFIDOArchiveWithCredentialPRF Key B: err=%v", err)
	}

	// 3. Decrypt with the Offline Recovery Key.
	if _, got, err := OpenFIDOArchiveWithRecoveryKey(archive, recoveryKey); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("OpenFIDOArchiveWithRecoveryKey: err=%v", err)
	}

	// 4. After-the-fact: enroll a brand-new Key C AFTER the archive was sealed and
	// decrypt the already-sealed archive with it.
	credCB64 := fidoB64URL([]byte("cred-c"))
	prfC := bytes.Repeat([]byte{0xc3}, 32)
	prfCB64 := fidoB64URL(prfC)
	wrappedC, err := WrapVaultKeyWithPRF(vaultPriv, user, credCB64, prfCB64)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF C: %v", err)
	}
	slotC := FIDOArchiveVaultCredSlot{CredentialID: credCB64, Name: "Key C", WrappedKey: wrappedC}
	if _, got, err := OpenFIDOArchiveWithCredentialPRF(archive, credCB64, prfCB64, slotC); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("OpenFIDOArchiveWithCredentialPRF after-the-fact Key C: err=%v", err)
	}

	// 5. Failures: wrong recovery key, wrong PRF output, and tampered envelope.
	wrongRK, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey wrong: %v", err)
	}
	if wrongRK == recoveryKey {
		t.Fatal("wrong recovery key unexpectedly equal")
	}
	if _, _, err := OpenFIDOArchiveWithRecoveryKey(archive, wrongRK); err == nil {
		t.Fatal("expected wrong recovery key to fail")
	}

	wrongPRF := bytes.Repeat([]byte{0xdd}, 32)
	if _, _, err := OpenFIDOArchive(archive, wrongPRF); err == nil {
		t.Fatal("expected wrong PRF output to fail legacy decryption")
	}
	if _, _, err := OpenFIDOArchiveWithCredentialPRF(archive, credAB64, fidoB64URL(wrongPRF)); err == nil {
		t.Fatal("expected wrong PRF output to fail credential decryption")
	}

	tampered := bytes.Replace(archive, []byte(`"offline-test-user"`), []byte(`"offline-test-usEr"`), 1)
	if bytes.Equal(tampered, archive) {
		t.Fatal("tamper did not modify the archive")
	}
	if _, _, err := OpenFIDOArchive(tampered, prfA); err == nil {
		t.Fatal("expected tampered vault_envelope JSON to fail chunk-0 AAD")
	}
}

// TestFIDOArchivePythonCLIInterop runs the offline Python CLI against a Go-sealed
// archive to prove the two implementations are byte-for-byte compatible across
// `--inspect`, `--recovery-key`, and `--prf-output-b64 --credential-id`.
func TestFIDOArchivePythonCLIInterop(t *testing.T) {
	python := os.Getenv("RATCHET_TEST_PYTHON")
	if python == "" {
		python = "python3"
	}
	if out, err := exec.Command(python, "-c", "import cryptography").CombinedOutput(); err != nil {
		t.Skipf("cryptography not available for %q: %v: %s", python, err, out)
	}

	const user = "offline-test-user"
	const rpID = "example.com"

	vaultPriv, vaultPubB64, err := GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	defer ZeroBytes(vaultPriv)

	recoveryKey, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey: %v", err)
	}
	recSaltB64, recWrappedB64, err := WrapVaultKeyWithRecovery(vaultPriv, user, recoveryKey)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithRecovery: %v", err)
	}
	vaultPRFSaltB64, err := GeneratePRFSalt()
	if err != nil {
		t.Fatalf("GeneratePRFSalt: %v", err)
	}

	credAB64 := fidoB64URL([]byte("cred-a"))
	prfA := bytes.Repeat([]byte{0xa1}, 32)
	wrappedA, err := WrapVaultKeyWithPRF(vaultPriv, user, credAB64, fidoB64URL(prfA))
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF A: %v", err)
	}
	credBB64 := fidoB64URL([]byte("cred-b"))
	prfB := bytes.Repeat([]byte{0xb2}, 32)
	wrappedB, err := WrapVaultKeyWithPRF(vaultPriv, user, credBB64, fidoB64URL(prfB))
	if err != nil {
		t.Fatalf("WrapVaultKeyWithPRF B: %v", err)
	}

	env := &FIDOArchiveVaultEnvelope{
		User:               user,
		PublicKeyB64:       vaultPubB64,
		PRFSaltB64:         vaultPRFSaltB64,
		RecoverySaltB64:    recSaltB64,
		RecoveryWrappedKey: recWrappedB64,
		PBKDF2Iter:         100000,
		Credentials: []FIDOArchiveVaultCredSlot{
			{CredentialID: credAB64, Name: "Key A", PRFSaltB64: vaultPRFSaltB64, WrappedKey: wrappedA},
			{CredentialID: credBB64, Name: "Key B", PRFSaltB64: vaultPRFSaltB64, WrappedKey: wrappedB},
		},
	}
	header := fidoTestHeader(1024)
	header.RPID = rpID
	header.CredentialID = credAB64
	header.PRFSalt = vaultPRFSaltB64
	header.VaultEnvelope = env

	plaintext := []byte("offline interop plaintext \x00\x01\x02\x03\n")
	archive, err := SealFIDOArchive(header, prfA, plaintext)
	if err != nil {
		t.Fatalf("SealFIDOArchive: %v", err)
	}

	dir := t.TempDir()
	archivePath := filepath.Join(dir, "interop.7z.fido")
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	script := os.Getenv("RATCHET_FIDO_CLI")
	if script == "" {
		script = filepath.Join("..", "..", "scripts", "decrypt-fido-archive.py")
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("cannot locate scripts/decrypt-fido-archive.py: %v", err)
	}

	run := func(args ...string) ([]byte, int) {
		t.Helper()
		cmd := exec.Command(python, append([]string{script}, args...)...)
		cmd.Env = append(os.Environ(), "PYTHONPYCACHEPREFIX="+os.TempDir()+"/ratchet-pycache")
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("run python CLI: %v", err)
			}
		}
		return out, code
	}

	// --inspect must print the public header (including the vault_envelope).
	if out, code := run(archivePath, "--inspect"); code != 0 || !bytes.Contains(out, []byte(`"vault_envelope"`)) {
		t.Fatalf("--inspect: code=%d out=%s", code, out)
	}

	// --recovery-key.
	recOut := filepath.Join(dir, "recovery.7z")
	if out, code := run(archivePath, "-o", recOut, "--recovery-key", recoveryKey); code != 0 {
		t.Fatalf("--recovery-key: code=%d out=%s", code, out)
	}
	recBytes, err := os.ReadFile(recOut)
	if err != nil || !bytes.Equal(recBytes, plaintext) {
		t.Fatalf("--recovery-key plaintext mismatch: err=%v", err)
	}

	// --prf-output-b64 --credential-id (Key B).
	prfOut := filepath.Join(dir, "prf.7z")
	if out, code := run(archivePath, "-o", prfOut, "--prf-output-b64", fidoB64URL(prfB), "--credential-id", credBB64); code != 0 {
		t.Fatalf("--prf-output-b64: code=%d out=%s", code, out)
	}
	prfBytes, err := os.ReadFile(prfOut)
	if err != nil || !bytes.Equal(prfBytes, plaintext) {
		t.Fatalf("--prf-output-b64 plaintext mismatch: err=%v", err)
	}
}
