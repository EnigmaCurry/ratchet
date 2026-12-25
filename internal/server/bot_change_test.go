package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

type hookedBotStore struct {
	*store.SQLiteStore
	hook func()
}

func (s *hookedBotStore) EditBot(ctx context.Context, id string, edit func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.SQLiteStore.EditBot(ctx, id, edit)
}

// TestBotModelsJudgedByWhatIsStored: whether an editor may choose a task model at another
// endpoint depends on settings that the owner can change at the same time.
func TestBotModelsJudgedByWhatIsStored(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, admin, editor, doReq := setupTaskModelsServerFixture(t)
	hooked := &hookedBotStore{SQLiteStore: st}
	srv.deps.Store = hooked
	models := map[string]string{}
	for _, name := range []string{"a", "b"} {
		ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: name, BaseURL: "http://" + name + ".invalid/v1", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		m, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: name, SupportsTools: true, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.GrantLLMModel(ctx, editor.ID, admin.ID, m.ID); err != nil {
			t.Fatal(err)
		}
		models[name] = m.ID
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "shared", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "one", LLMModelID: models["a"]})
	if err != nil {
		t.Fatal(err)
	}
	meanwhile := func(c model.BotChange) func() {
		return func() {
			if _, _, err := st.EditBot(ctx, bot.ID, func(model.Bot) (model.BotChange, error) { return c, nil }); err != nil {
				t.Error(err)
			}
		}
	}
	ask := func() (int, model.Bot) {
		rec := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": models["b"]})
		got, err := st.GetBot(ctx, bot.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Code, got
	}
	hooked.hook = meanwhile(model.BotChange{TaskShareParentContext: new(true)})
	if code, got := ask(); code != http.StatusForbidden || got.TaskLLMModelID != "" || !got.TaskShareParentContext {
		t.Errorf("shared meanwhile: %d; task model %q, shares %v", code, got.TaskLLMModelID, got.TaskShareParentContext)
	}
	// One that is allowed is stored on top of the other change.
	meanwhile(model.BotChange{TaskShareParentContext: new(false)})()
	hooked.hook = meanwhile(model.BotChange{LLMModelID: new(models["b"])})
	if code, got := ask(); code != http.StatusOK || got.LLMModelID != models["b"] || got.TaskLLMModelID != models["b"] {
		t.Errorf("same endpoint meanwhile: %d; chat model %q, task model %q", code, got.LLMModelID, got.TaskLLMModelID)
	}
}
