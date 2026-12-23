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

func TestCLILLMGrantBudgetAndSharedUsage(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cli-budget.db")
	keyPath := filepath.Join(dir, "secrets.key")
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", dbPath)
	t.Setenv("RATCHET_SECRETS_KEY_FILE", keyPath)

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	owner, _ := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", DisplayName: "Owner", Role: model.UserRoleAdmin})
	alice, _ := st.CreateUser(ctx, model.User{ID: "u-alice", Username: "alice", DisplayName: "Alice", Role: model.UserRoleUser})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "Shared EP", BaseURL: "https://api.example.com/v1", Enabled: true})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "qwen-72b", DisplayName: "Shared Qwen", Enabled: true})
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-private-pod", DisplayName: "Alice Private Pod"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "alice-private-bot", DisplayName: "Alice Private Bot"})
	now := time.Now().UTC()
	_ = st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
			BotID: bot.ID, TaskID: "task-secret", Purpose: model.UsagePurposeTurn,
			PromptTokens: 400, CompletionTokens: 100, Day: now.Format("2006-01-02"), CreatedAt: now,
		},
		{
			SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, LLMModelID: m.ID,
			BotID: bot.ID, Purpose: model.UsagePurposeCompaction,
			PromptTokens: 200, CompletionTokens: 50, Day: now.Format("2006-01-02"), CreatedAt: now,
		},
	})
	_ = st.Close()

	// 1. Grant with --budget 500k/day.
	var out, errOut bytes.Buffer
	code := executeLLM([]string{"grant", "--user", "owner", "--model", m.ID, "--to", "alice", "--budget", "500k/day"}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("grant --budget exit=%d err=%s", code, errOut.String())
	}

	// 2. Invalid --budget fails with exit 2.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grant", "--user", "owner", "--model", m.ID, "--to", "alice", "--budget", "500k/week"}, nil, &out, &errOut); code != 2 {
		t.Fatalf("bad --budget exit=%d, want 2", code)
	}

	// 3. `ratchet llm grants` displays budget & used spend.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grants", "--user", "owner"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("grants exit=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "budget=500000/day used=750") {
		t.Fatalf("grants output missing budget/used: %s", out.String())
	}

	// 4. `ratchet llm usage --shared` prints per-model, per-grantee, per-purpose totals and NEVER leaks bot/Pod names.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"usage", "--user", "owner", "--shared", "--range", "30d"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("usage --shared exit=%d err=%s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{"Shared Qwen", "@alice", "750", "turn=500", "compaction=250"} {
		if !strings.Contains(text, want) {
			t.Fatalf("usage --shared output missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{bot.ID, "alice-private-bot", "Alice Private Bot", "task-secret", "alice-private-pod"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("usage --shared leaked %q:\n%s", forbidden, text)
		}
	}

	// 5. `ratchet llm usage --shared --json` decodes cleanly and has zero bot/task leaks.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"usage", "--user", "owner", "--shared", "--range", "30d", "--json"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("usage --shared --json exit=%d err=%s", code, errOut.String())
	}
	var sharedJSON model.AccountSharedLLMUsageResponse
	if err := json.Unmarshal(out.Bytes(), &sharedJSON); err != nil {
		t.Fatalf("unmarshal shared json: %v", err)
	}
	if sharedJSON.Totals.TotalTokens != 750 || len(sharedJSON.ByModel) != 1 || sharedJSON.ByModel[0].Grantees[0].TokenLimit != 500_000 {
		t.Fatalf("unexpected shared JSON: %+v", sharedJSON)
	}

	// 6. Clear budget with --budget unlimited.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grant", "--user", "owner", "--model", m.ID, "--to", "alice", "--budget", "unlimited"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("grant --budget unlimited exit=%d err=%s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	_ = executeLLM([]string{"grants", "--user", "owner"}, nil, &out, &errOut)
	if !strings.Contains(out.String(), "budget=unlimited") {
		t.Fatalf("expected budget=unlimited after clearing, got:\n%s", out.String())
	}
}
