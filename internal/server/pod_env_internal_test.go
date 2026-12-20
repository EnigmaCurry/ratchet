package server

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestRestorePodArchiveRefusesReservedEnv(t *testing.T) {
	s := &Server{}
	m := podArchiveManifest{Pod: podArchivePodMeta{Env: map[string]string{"LD_PRELOAD": "/workspace/x.so"}}}
	_, err := s.restorePodArchive(context.Background(), model.Pod{ID: "pod-x", Slug: "x"}, m)
	if err == nil || !strings.Contains(err.Error(), "invalid pod archive env") || !strings.Contains(err.Error(), "LD_PRELOAD") {
		t.Fatalf("restore with LD_PRELOAD: err = %v", err)
	}
}
