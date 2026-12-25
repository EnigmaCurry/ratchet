package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestPodArchiveRestoreTaskModelsValidationAndEncryptedFlagClear(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner, err := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateUser(ctx, model.User{ID: "u-other", Username: "other", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "EP", BaseURL: "http://127.0.0.1:8001/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mTool, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "tool-m", DisplayName: "Tool M", Enabled: true, SupportsTools: true})
	if err != nil {
		t.Fatal(err)
	}
	mNoTool, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "notool-m", DisplayName: "NoTool M", Enabled: true, SupportsTools: false})
	if err != nil {
		t.Fatal(err)
	}
	epOther, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: other.ID, Name: "OtherEP", BaseURL: "http://127.0.0.1:8002/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mForeign, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epOther.ID, OwnerUserID: other.ID, ModelID: "foreign-m", DisplayName: "Foreign M", Enabled: true, SupportsTools: true})
	if err != nil {
		t.Fatal(err)
	}

	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-plain", Slug: "plain", DisplayName: "Plain", OwnerUserID: owner.ID, CreatedBy: owner.ID})
	if err != nil {
		t.Fatal(err)
	}

	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src",
		Bots: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:                     "old-b1",
					Name:                   "coder",
					LLMModelID:             mTool.ID,
					TaskLLMModelID:         mTool.ID,
					TaskShareParentContext: true,
				},
			},
			{
				Bot: model.Bot{
					ID:             "old-b2",
					Name:           "badref",
					TaskLLMModelID: mNoTool.ID,
				},
			},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:          "old-t-valid",
					ParentBotID: "old-b1",
					LLMModelID:  mTool.ID,
					TaskTitle:   "Valid task",
					TaskStatus:  model.TaskStatusOpen,
					TaskSeq:     1,
					TaskOrigin:  model.TaskOriginUser,
					TaskMode:    model.TaskModeOpenEnded,
				},
			},
			{
				Bot: model.Bot{
					ID:          "old-t-foreign",
					ParentBotID: "old-b1",
					LLMModelID:  mForeign.ID,
					TaskTitle:   "Foreign task",
					TaskStatus:  model.TaskStatusOpen,
					TaskSeq:     2,
					TaskOrigin:  model.TaskOriginUser,
					TaskMode:    model.TaskModeOpenEnded,
				},
			},
		},
	}

	_, warnings, err := s.restorePodArchive(ctx, pod, manifest, nil)
	if err != nil {
		t.Fatalf("restorePodArchive plain: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("expected 2 warnings (badref task model + foreign task model), got %v", warnings)
	}

	coder, err := st.GetBotByPodAndName(ctx, pod.ID, "coder")
	if err != nil {
		t.Fatal(err)
	}
	if coder.TaskLLMModelID != mTool.ID || !coder.TaskShareParentContext {
		t.Fatalf("coder restored mismatch: %+v", coder)
	}
	badref, err := st.GetBotByPodAndName(ctx, pod.ID, "badref")
	if err != nil {
		t.Fatal(err)
	}
	if badref.TaskLLMModelID != "" {
		t.Fatalf("badref.TaskLLMModelID = %q, want cleared (non-tool model)", badref.TaskLLMModelID)
	}
	tasks, err := st.ListTasksByParent(ctx, coder.ID)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d err=%v", len(tasks), err)
	}
	for _, tk := range tasks {
		switch tk.TaskTitle {
		case "Valid task":
			if tk.LLMModelID != mTool.ID {
				t.Fatalf("Valid task LLMModelID = %q, want %q", tk.LLMModelID, mTool.ID)
			}
		case "Foreign task":
			if tk.LLMModelID != "" {
				t.Fatalf("Foreign task LLMModelID = %q, want cleared", tk.LLMModelID)
			}
		default:
			t.Fatalf("unexpected task %+v", tk)
		}
	}
}
