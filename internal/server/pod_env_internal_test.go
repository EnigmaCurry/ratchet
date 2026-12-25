package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestRestorePodArchiveRefusesReservedEnv(t *testing.T) {
	s := &Server{}
	m := podArchiveManifest{Pod: podArchivePodMeta{Env: map[string]string{"LD_PRELOAD": "/workspace/x.so"}}}
	_, _, err := s.restorePodArchive(context.Background(), model.Pod{ID: "pod-x", Slug: "x"}, m, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid pod archive env") || !strings.Contains(err.Error(), "LD_PRELOAD") {
		t.Fatalf("restore with LD_PRELOAD: err = %v", err)
	}
}

// An archive of a Pod stored before env names were validated leaves the
// refused names out, so it imports again.
func TestPodArchiveExportDropsReservedEnv(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	pod := model.Pod{ID: "pod-legacy", Slug: "legacy", Env: map[string]string{"GOOD_VAR": "1", "PATH": "/w/bin", "LD_PRELOAD": "/workspace/x.so", "RATCHET_CMD": "id"}}
	raw, err := s.buildPodArchiveManifest(context.Background(), pod)
	if err != nil {
		t.Fatalf("buildPodArchiveManifest: %v", err)
	}
	var m podArchiveManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Pod.Env) != 2 || m.Pod.Env["GOOD_VAR"] != "1" || m.Pod.Env["PATH"] != "/w/bin" {
		t.Fatalf("exported env = %v", m.Pod.Env)
	}
	if err := model.ValidatePodEnv(m.Pod.Env); err != nil {
		t.Fatalf("exported env would not re-import: %v", err)
	}
	if len(pod.Env) != 4 {
		t.Fatal("export modified the Pod's env")
	}
}
