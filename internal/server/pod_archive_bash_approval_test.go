package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestPodArchiveBashApprovalPolicyRoundTripAndValidation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}

	hours := 12
	pol := &model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeRules,
		TimeoutHours: &hours,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *", Comment: "destructive"},
			{Action: model.BashApprovalActionAllow, Pattern: "git status"},
		},
	}

	srcPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:        "u1",
		Slug:               "src",
		DisplayName:        "Src",
		BashApprovalPolicy: pol,
	})
	if err != nil {
		t.Fatalf("CreatePod src: %v", err)
	}
	raw, err := s.buildPodArchiveManifest(ctx, srcPod)
	if err != nil {
		t.Fatalf("buildPodArchiveManifest: %v", err)
	}
	var m podArchiveManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if !reflect.DeepEqual(m.Pod.BashApprovalPolicy, pol) {
		t.Fatalf("exported policy = %#v, want %#v", m.Pod.BashApprovalPolicy, pol)
	}

	dstPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: "u1",
		Slug:        "dst",
		DisplayName: "Dst",
	})
	if err != nil {
		t.Fatalf("CreatePod dst: %v", err)
	}
	if _, _, err := s.restorePodArchive(ctx, dstPod, m); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}
	got, err := st.GetPod(ctx, dstPod.ID)
	if err != nil {
		t.Fatalf("GetPod dst: %v", err)
	}
	if !reflect.DeepEqual(got.BashApprovalPolicy, pol) {
		t.Fatalf("restored policy = %#v, want %#v", got.BashApprovalPolicy, pol)
	}

	// Invalid policy in archive is rejected cleanly.
	bad := podArchiveManifest{
		Pod: podArchivePodMeta{
			BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "bogus"},
		},
	}
	if _, _, err := s.restorePodArchive(ctx, dstPod, bad); err == nil || !strings.Contains(err.Error(), "invalid pod archive bash_approval_policy") {
		t.Fatalf("restore with invalid policy: err = %v, want invalid pod archive bash_approval_policy", err)
	}
}

// TestPodArchiveKeepsWhatWasSetDuringTheUpload: the Pod as it was before the
// upload must not be written back.
func TestPodArchiveKeepsWhatWasSetDuringTheUpload(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	archive := podArchiveManifest{Pod: podArchivePodMeta{
		Env: map[string]string{"FROM": "archive"}, CPULimit: 2,
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff},
	}}
	for _, before := range []*model.PodBashApprovalPolicy{nil, {Mode: model.BashApprovalModeRules}} {
		slug := "empty"
		if before != nil {
			slug = "rules"
		}
		stale, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "u1", Slug: slug, DisplayName: "Old", BashApprovalPolicy: before})
		if err != nil {
			t.Fatal(err)
		}
		now := stale
		now.DisplayName, now.Env = "New", map[string]string{"SET": "meanwhile"}
		now.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
		if _, err := st.UpdatePod(ctx, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.restorePodArchive(ctx, stale, archive); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetPod(ctx, stale.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !gatesBoot(got.BashApprovalPolicy) || got.DisplayName != "New" || got.Env["SET"] != "meanwhile" || got.Env["FROM"] != "" || got.CPULimit != 2 {
			t.Errorf("%s: policy %+v, name %q, env %v, cpu %v", slug, got.BashApprovalPolicy, got.DisplayName, got.Env, got.CPULimit)
		}
	}
}
