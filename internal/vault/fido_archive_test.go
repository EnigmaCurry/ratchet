package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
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
