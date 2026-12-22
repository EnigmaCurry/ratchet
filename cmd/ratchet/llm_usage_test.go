package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestRatchetLLMCLIUsageTextAndJSON(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", dbPath)
	t.Setenv("RATCHET_AUTH_MODE", "fido")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, model.User{ID: "u-alice", Username: "alice", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID: "ep-1", OwnerUserID: alice.ID, Name: "PrivateGPU", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-1", EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "qwen", DisplayName: "Qwen 35B", Enabled: true,
	})
	mRevoked, _ := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-revoked", EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "hidden-wire-id", DisplayName: "Hidden Model Name", Enabled: true,
	})
	mDisabledShared, _ := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-disabled-shared", EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "disabled-shared-wire", DisplayName: "Disabled Shared Name", Enabled: false,
	})
	_, _ = st.GrantLLMModel(ctx, bob.ID, alice.ID, m.ID)
	_, _ = st.GrantLLMModel(ctx, bob.ID, alice.ID, mRevoked.ID)
	_, _ = st.GrantLLMModel(ctx, bob.ID, alice.ID, mDisabledShared.ID)
	_ = st.RevokeLLMModelGrant(ctx, alice.ID, mRevoked.ID, bob.ID)

	pod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-bob", OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "dev"})
	bot, _ := st.CreateBot(ctx, model.Bot{ID: "bot-bob", PodID: pod.ID, Name: "coder", DisplayName: "Coder"})
	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc", OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "secret-pod", Encrypted: true})
	encBot, _ := st.CreateBot(ctx, model.Bot{ID: "bot-enc", PodID: encPod.ID, Name: "secret-bot"})

	now := time.Now().UTC()
	cached := int64(400)
	if err := st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID: bob.ID, EndpointOwnerUserID: alice.ID, EndpointID: ep.ID,
			LLMModelID: m.ID, BotID: bot.ID, Purpose: model.UsagePurposeTurn,
			PromptTokens: 1000, CompletionTokens: 200, CachedPromptTokens: &cached,
			DurationMS: 1500, CreatedAt: now,
		},
		{
			SpenderUserID: bob.ID, EndpointOwnerUserID: alice.ID, EndpointID: ep.ID,
			LLMModelID: mRevoked.ID, BotID: bot.ID, Purpose: model.UsagePurposeTaskTitle,
			PromptTokens: 100, CompletionTokens: 20,
			DurationMS: 200, CreatedAt: now,
		},
		{
			SpenderUserID: bob.ID, EndpointOwnerUserID: alice.ID, EndpointID: ep.ID,
			LLMModelID: mDisabledShared.ID, BotID: bot.ID, Purpose: model.UsagePurposeTaskTitle,
			PromptTokens: 50, CompletionTokens: 10,
			DurationMS: 100, CreatedAt: now,
		},
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: alice.ID, EndpointID: ep.ID,
			LLMModelID: mDisabledShared.ID, BotID: "", Purpose: model.UsagePurposeTurn,
			PromptTokens: 75, CompletionTokens: 25,
			DurationMS: 100, CreatedAt: now,
		},
		{
			SpenderUserID: bob.ID, EndpointOwnerUserID: alice.ID, EndpointID: ep.ID,
			LLMModelID: "m-gone", BotID: encBot.ID, Purpose: model.UsagePurposeCompaction,
			PromptTokens: 300, CompletionTokens: 50, Estimated: true,
			DurationMS: 300, CreatedAt: now,
		},
	}); err != nil {
		t.Fatalf("InsertLLMUsageBatch: %v", err)
	}
	_ = st.Close()

	// 1. Human-readable text output.
	var out, errOut bytes.Buffer
	if code := executeLLM([]string{"usage", "--user", "bob", "--range", "30d"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("ratchet llm usage failed (%d): %s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{"Qwen 35B", "unavailable model", "deleted model", "dev/Coder", "encrypted bot (locked)", "turn", "compaction", "est.", "~1730"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in CLI usage output:\n%s", want, text)
		}
	}
	// Never leak revoked/disabled shared model names, encrypted Pod/bot name, or grantor endpoint name.
	for _, forbidden := range []string{"Hidden Model Name", "hidden-wire-id", "Disabled Shared Name", "disabled-shared-wire", "secret-pod", "secret-bot", "PrivateGPU"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("CLI usage output leaked %q:\n%s", forbidden, text)
		}
	}

	// 2. JSON output: unavailable rows must have shared=false.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"usage", "--user", "bob", "--range", "30d", "--json"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("ratchet llm usage --json failed (%d): %s", code, errOut.String())
	}
	var resp model.AccountLLMUsageResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal CLI JSON: %v\n%s", err, out.String())
	}
	if resp.Totals.Calls != 4 || resp.Totals.TotalTokens != 1730 || resp.Totals.EstimatedCalls != 1 {
		t.Fatalf("unexpected CLI JSON totals: %+v", resp.Totals)
	}
	for _, mv := range resp.ByModel {
		if mv.LLMModelID == mRevoked.ID || mv.LLMModelID == mDisabledShared.ID {
			if !mv.Unavailable || mv.Shared || mv.Deleted || mv.ModelLabel != "unavailable model" {
				t.Fatalf("unavailable model %s had wrong flags/label: %+v", mv.LLMModelID, mv)
			}
		}
	}

	// 3. Owner's own disabled model keeps its live name.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"usage", "--user", "alice", "--range", "30d"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("ratchet llm usage alice failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Disabled Shared Name") {
		t.Fatalf("owner's own disabled model should keep its name in CLI output:\n%s", out.String())
	}

	// 4. --from without --to formats cleanly (no dangling "..  UTC").
	out.Reset()
	errOut.Reset()
	fromStr := now.Format("2006-01-02")
	if code := executeLLM([]string{"usage", "--user", "bob", "--from", fromStr}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("ratchet llm usage --from failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "(from "+fromStr+" UTC)") || strings.Contains(out.String(), "..  UTC") {
		t.Fatalf("malformed --from header:\n%s", out.String())
	}

	// 5. Unexpected positional args return exit 2.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"usage", "--user", "bob", "extra-arg"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on unexpected positional arg, got %d (stderr=%s)", code, errOut.String())
	}
}
