package vault

import (
	"bytes"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPeekPodDEKDoesNotBumpLastAccessedAt(t *testing.T) {
	v := New()
	cur := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	v.nowFn = func() time.Time { return cur }

	dek, err := GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK: %v", err)
	}
	pod := model.Pod{ID: "pod-1", Slug: "infra", Encrypted: true, AutoLockSeconds: 12 * 3600}
	v.UnlockPodWithDEK(pod, dek)

	// Advance 8 hours. PeekPodDEK must return the key without extending the
	// FIDO authentication auto-lockout window.
	cur = cur.Add(8 * time.Hour)
	got, ok := v.PeekPodDEK("pod-1")
	if !ok || !bytes.Equal(got, dek) {
		t.Fatalf("PeekPodDEK at hour 8 = %v, %v", got, ok)
	}
	ZeroBytes(got)

	// Advance 4h+1s more (12h+1s since unlock) -> the auto-lock must still fire
	// because PeekPodDEK did NOT extend the FIDO auth window.
	cur = cur.Add(4*time.Hour + time.Second)
	expired := v.SweepExpired()
	if len(expired) != 1 || expired[0] != "pod-1" {
		t.Fatalf("SweepExpired = %v, want [pod-1] (PeekPodDEK must not extend auto-lock)", expired)
	}
	if _, ok := v.PeekPodDEK("pod-1"); ok {
		t.Fatal("expected DEK wiped after FIDO auth auto-lock")
	}
}

func TestSealOpenPodTextRoundTrip(t *testing.T) {
	dek, _ := GenerateDEK()
	podID := "pod-1"

	sealed, err := SealPodText(dek, podID, "messages.content", "top secret message")
	if err != nil {
		t.Fatalf("SealPodText: %v", err)
	}
	if !IsEncryptedPodText(sealed) {
		t.Fatalf("expected %q prefix, got %q", EncryptedTextPrefix, sealed)
	}
	if bytes.Contains([]byte(sealed), []byte("top secret message")) {
		t.Fatal("ciphertext must not contain plaintext")
	}
	opened, err := OpenPodText(dek, podID, "messages.content", sealed)
	if err != nil {
		t.Fatalf("OpenPodText: %v", err)
	}
	if opened != "top secret message" {
		t.Fatalf("opened = %q", opened)
	}

	// Empty string round-trips to empty.
	if got, err := SealPodText(dek, podID, "messages.content", ""); err != nil || got != "" {
		t.Fatalf("empty seal = %q, %v", got, err)
	}
	if got, err := OpenPodText(dek, podID, "messages.content", ""); err != nil || got != "" {
		t.Fatalf("empty open = %q, %v", got, err)
	}

	// Legacy plaintext passes through unchanged.
	if got, err := OpenPodText(dek, podID, "messages.content", "legacy plaintext"); err != nil || got != "legacy plaintext" {
		t.Fatalf("legacy pass-through = %q, %v", got, err)
	}

	// Wrong DEK rejection.
	wrongDEK, _ := GenerateDEK()
	if _, err := OpenPodText(wrongDEK, podID, "messages.content", sealed); err == nil {
		t.Fatal("expected wrong DEK to fail")
	}

	// Wrong podID (AAD binding) rejection.
	if _, err := OpenPodText(dek, "pod-2", "messages.content", sealed); err == nil {
		t.Fatal("expected wrong podID AAD tamper rejection")
	}

	// Wrong scope (AAD binding) rejection.
	if _, err := OpenPodText(dek, podID, "messages.reasoning", sealed); err == nil {
		t.Fatal("expected wrong scope AAD tamper rejection")
	}
}

func TestSealOpenPodBytesRoundTrip(t *testing.T) {
	dek, _ := GenerateDEK()
	podID := "pod-1"
	plain := []byte("binary blob \x00\x01\x02 content")

	sealed, err := SealPodBytes(dek, podID, "blob:abc", plain)
	if err != nil {
		t.Fatalf("SealPodBytes: %v", err)
	}
	if !IsEncryptedPodBytes(sealed) {
		t.Fatalf("expected RPODENC magic prefix")
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("ciphertext must not contain plaintext")
	}
	opened, err := OpenPodBytes(dek, podID, "blob:abc", sealed)
	if err != nil {
		t.Fatalf("OpenPodBytes: %v", err)
	}
	if !bytes.Equal(opened, plain) {
		t.Fatalf("opened = %q, want %q", opened, plain)
	}

	// Legacy plaintext passes through unchanged.
	if got, err := OpenPodBytes(dek, podID, "blob:abc", plain); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("legacy pass-through = %q, %v", got, err)
	}

	// Wrong DEK.
	wrongDEK, _ := GenerateDEK()
	if _, err := OpenPodBytes(wrongDEK, podID, "blob:abc", sealed); err == nil {
		t.Fatal("expected wrong DEK to fail")
	}

	// Wrong scope (AAD binding).
	if _, err := OpenPodBytes(dek, podID, "blob:def", sealed); err == nil {
		t.Fatal("expected wrong scope AAD tamper rejection")
	}

	// Wrong podID (AAD binding).
	if _, err := OpenPodBytes(dek, "pod-2", "blob:abc", sealed); err == nil {
		t.Fatal("expected wrong podID AAD tamper rejection")
	}
}

func TestDerivePodDataKeyValidation(t *testing.T) {
	if _, err := DerivePodDataKey(make([]byte, 16), "pod"); err == nil {
		t.Fatal("expected error for short DEK")
	}
	dek, _ := GenerateDEK()
	if _, err := DerivePodDataKey(dek, ""); err == nil {
		t.Fatal("expected error for empty podID")
	}
}
