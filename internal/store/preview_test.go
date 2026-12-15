package store

import (
	"context"
	"errors"
	"regexp"
	"testing"
)

func TestEnsurePodPreviewKeyIsStableAndUnique(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := mustCreatePod(t, s, "alpha")
	b := mustCreatePod(t, s, "beta")

	keyA, err := s.EnsurePodPreviewKey(ctx, a.ID)
	if err != nil {
		t.Fatalf("ensure a: %v", err)
	}
	if !regexp.MustCompile(`^[a-z2-7]{16}$`).MatchString(keyA) {
		t.Fatalf("key %q is not 16 lowercase base32 characters", keyA)
	}
	again, err := s.EnsurePodPreviewKey(ctx, a.ID)
	if err != nil || again != keyA {
		t.Fatalf("second ensure = %q, %v; want %q", again, err, keyA)
	}
	keyB, err := s.EnsurePodPreviewKey(ctx, b.ID)
	if err != nil {
		t.Fatalf("ensure b: %v", err)
	}
	if keyB == keyA {
		t.Fatalf("two Pods share preview key %q", keyA)
	}

	got, err := s.GetPodByPreviewKey(ctx, keyA)
	if err != nil || got.ID != a.ID {
		t.Fatalf("lookup a = %q, %v; want %q", got.ID, err, a.ID)
	}
	got, err = s.GetPodByPreviewKey(ctx, keyB)
	if err != nil || got.ID != b.ID {
		t.Fatalf("lookup b = %q, %v; want %q", got.ID, err, b.ID)
	}
}

func TestPreviewKeyLookupMisses(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// A Pod that has never been previewed holds the empty key; neither the
	// empty key nor a wrong-length one may ever resolve to it.
	mustCreatePod(t, s, "alpha")
	for _, key := range []string{"", "short", "aaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaa"} {
		if _, err := s.GetPodByPreviewKey(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetPodByPreviewKey(%q) err = %v, want ErrNotFound", key, err)
		}
	}
	if _, err := s.EnsurePodPreviewKey(ctx, "no-such-pod"); !errors.Is(err, ErrNotFound) {
		t.Errorf("EnsurePodPreviewKey(missing) err = %v, want ErrNotFound", err)
	}
}
