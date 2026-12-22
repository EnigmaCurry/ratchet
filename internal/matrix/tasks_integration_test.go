package matrix

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

type scriptedLLM struct {
	mu      sync.Mutex
	handler func(req model.ChatRequest) (model.ChatResponse, error)
}

func (s *scriptedLLM) CompleteStream(_ context.Context, req model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	s.mu.Lock()
	h := s.handler
	s.mu.Unlock()
	return h(req)
}

func hasTool(tools []model.ToolDefinition, name string) bool {
	for _, t := range tools {
		if t.Function.Name == name {
			return true
		}
	}
	return false
}

func TestMatrixDisableAutoTasksAndTaskRequesterRelay(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "matrix-tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hs := newFakeHS(t)
	user, err := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "team", DisplayName: "Team Pod", OwnerUserID: user.ID, CreatedBy: user.ID})
	if err != nil {
		t.Fatal(err)
	}
	alpha, err := st.CreateBot(ctx, model.Bot{
		PodID:            pod.ID,
		Name:             "alpha",
		DisplayName:      "Alpha",
		SystemPrompt:     "BOT_MARKER=ALPHA",
		DisableAutoTasks: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := st.CreateBot(ctx, model.Bot{
		PodID:        pod.ID,
		Name:         "beta",
		DisplayName:  "Beta",
		SystemPrompt: "BOT_MARKER=BETA",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var alphaTurn1SawStartTask bool
	var alphaTurn1SawDelegationPrompt bool
	var alphaTurn1Step int
	var alphaTurn2StartedTask bool
	var alphaTurn3RelayedToBeta bool
	var betaStartedTask bool
	var betaRepliedToAlpha bool
	var taskCallSeq int

	llmClient := &scriptedLLM{
		handler: func(req model.ChatRequest) (model.ChatResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			sysPrompt := ""
			if len(req.Messages) > 0 {
				sysPrompt = req.Messages[0].Content
			}
			lastMsg := req.Messages[len(req.Messages)-1]
			isTaskBot := hasTool(req.Tools, "complete_task")

			switch {
			case !isTaskBot && strings.Contains(sysPrompt, "BOT_MARKER=ALPHA"):
				// Part 1: DisableAutoTasks=true turn
				if strings.Contains(lastMsg.Content, "part1-no-auto-tasks") {
					alphaTurn1Step++
					alphaTurn1SawStartTask = hasTool(req.Tools, "start_task")
					alphaTurn1SawDelegationPrompt = strings.Contains(sysPrompt, "## Working Through Tasks")
					return model.ChatResponse{
						Content: "direct answer without auto tasks",
					}, nil
				}

				// Part 2: Matrix-origin direct task delegation on alpha
				if strings.Contains(lastMsg.Content, "part2-direct-task") && !alphaTurn2StartedTask {
					alphaTurn2StartedTask = true
					return model.ChatResponse{
						ToolCalls: []model.ToolCall{{
							ID:   "tc-alpha-start",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "start_task",
								Arguments: `{"title":"Matrix direct task","description":"do part2 work","mode":"one_off"}`,
							},
						}},
					}, nil
				}
				if lastMsg.Role == "tool" && lastMsg.ToolCallID == "tc-alpha-start" {
					return model.ChatResponse{Content: "delegated part2 task"}, nil
				}
				if strings.Contains(lastMsg.Content, "part2-child-done") {
					return model.ChatResponse{Content: "part2 summary for matrix"}, nil
				}

				// Part 3: Matrix-origin turn -> peer relay to beta -> beta delegates -> relays back
				if strings.Contains(lastMsg.Content, "part3-peer-relay") && !alphaTurn3RelayedToBeta {
					alphaTurn3RelayedToBeta = true
					return model.ChatResponse{
						ToolCalls: []model.ToolCall{{
							ID:   "tc-alpha-send-beta",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "send_bot_message",
								Arguments: `{"to_bot":"beta","message":"please investigate part3"}`,
							},
						}},
					}, nil
				}
				if lastMsg.Role == "tool" && lastMsg.ToolCallID == "tc-alpha-send-beta" {
					return model.ChatResponse{Content: "asked beta to help"}, nil
				}
				if strings.Contains(lastMsg.Content, "beta-final-relay-answer") {
					return model.ChatResponse{Content: "part3 relayed answer for matrix"}, nil
				}
				return model.ChatResponse{Content: "alpha ack"}, nil

			case !isTaskBot && strings.Contains(sysPrompt, "BOT_MARKER=BETA"):
				if strings.Contains(lastMsg.Content, "please investigate part3") && !betaStartedTask {
					betaStartedTask = true
					return model.ChatResponse{
						ToolCalls: []model.ToolCall{{
							ID:   "tc-beta-start",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "start_task",
								Arguments: `{"title":"Beta worker task","description":"do part3 work","mode":"one_off"}`,
							},
						}},
					}, nil
				}
				if lastMsg.Role == "tool" && lastMsg.ToolCallID == "tc-beta-start" {
					return model.ChatResponse{Content: "started worker task"}, nil
				}
				if strings.Contains(lastMsg.Content, "part3-child-done") && !betaRepliedToAlpha {
					betaRepliedToAlpha = true
					return model.ChatResponse{
						ToolCalls: []model.ToolCall{{
							ID:   "tc-beta-reply-alpha",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "send_bot_message",
								Arguments: `{"to_bot":"alpha","message":"beta-final-relay-answer"}`,
							},
						}},
					}, nil
				}
				if lastMsg.Role == "tool" && lastMsg.ToolCallID == "tc-beta-reply-alpha" {
					return model.ChatResponse{Content: "relayed back to alpha"}, nil
				}
				return model.ChatResponse{Content: "beta ack"}, nil

			default:
				// Child task bots complete immediately via complete_task.
				out := "part2-child-done"
				if strings.Contains(sysPrompt, "do part3 work") || strings.Contains(lastMsg.Content, "do part3 work") {
					out = "part3-child-done"
				}
				if lastMsg.Role == "tool" {
					return model.ChatResponse{Content: out}, nil
				}
				taskCallSeq++
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   fmt.Sprintf("tc-complete-%d", taskCallSeq),
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: fmt.Sprintf(`{"summary":%q}`, out),
						},
					}},
				}, nil
			}
		},
	}

	cfg := config.Config{
		PublicURL:            "https://ratchet.test",
		MatrixHomeserverURL:  hs.URL,
		MatrixServerName:     "example.com",
		MatrixASToken:        strings.Repeat("a", 64),
		MatrixHSToken:        strings.Repeat("b", 64),
		MatrixPrefix:         "ratchet",
		DefaultContextTokens: 65536,
		CompactHighPct:       80,
		CompactLowPct:        50,
		MaxBotHops:           4,
	}
	hub := actor.NewEventHub()
	logs := actor.NewLogBuffer(50, hub)
	comp := compaction.NewCompactor(st, llmClient, 80, 50, 65536)
	eng := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   &noopSandbox{},
		LLM:       llmClient,
		Compactor: comp,
		Hub:       hub,
		Logs:      logs,
	})
	eng.EnableStartTask = true
	engCtx, engCancel := context.WithCancel(ctx)
	t.Cleanup(engCancel)
	if err := eng.Start(engCtx); err != nil {
		t.Fatal(err)
	}

	b := New(cfg, st, eng, hub)
	bCtx, bCancel := context.WithCancel(ctx)
	b.Start(bCtx)
	t.Cleanup(func() {
		bCancel()
		b.Wait()
	})

	if err := st.CompleteMatrixLink(ctx, model.MatrixLink{UserID: user.ID, MXID: me, VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetPodEnabled(ctx, pod, true); err != nil {
		t.Fatal(err)
	}
	var alphaRoom model.MatrixRoom
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rA, errA := st.GetMatrixRoom(ctx, alpha.ID)
		rB, errB := st.GetMatrixRoom(ctx, beta.ID)
		if errA == nil && errB == nil && rA.State == model.MatrixRoomActive && rB.State == model.MatrixRoomActive {
			alphaRoom = rA
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if alphaRoom.RoomID == "" {
		t.Fatal("timed out waiting for active Matrix rooms for alpha and beta")
	}

	seq := 0
	sendToAlpha := func(body string) {
		t.Helper()
		seq++
		raw, _ := json.Marshal(map[string]string{"msgtype": "m.text", "body": body})
		ev := Event{
			ID:        fmt.Sprintf("$task-ev-%d", seq),
			RoomID:    alphaRoom.RoomID,
			Sender:    me,
			Type:      "m.room.message",
			Timestamp: time.Now().UnixMilli() + 1000,
			Content:   raw,
		}
		if err := b.HandleTransaction(ctx, fmt.Sprintf("txn-task-%d", seq), []Event{ev}); err != nil {
			t.Fatalf("HandleTransaction(%q): %v", body, err)
		}
	}
	waitAlphaRoomContains := func(needle string) {
		t.Helper()
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			if strings.Contains(strings.Join(hs.bodies(alphaRoom.RoomID), "\n"), needle) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in alpha Matrix room; got %q", needle, hs.bodies(alphaRoom.RoomID))
	}

	// --- Part 1: DisableAutoTasks=true applies to Matrix-origin turns ---
	sendToAlpha("part1-no-auto-tasks")
	waitAlphaRoomContains("direct answer without auto tasks")
	mu.Lock()
	if alphaTurn1Step != 1 {
		t.Fatalf("expected 1 LLM step in part1, got %d", alphaTurn1Step)
	}
	if alphaTurn1SawStartTask {
		t.Fatalf("Matrix-origin turn on bot with DisableAutoTasks=true must NOT expose start_task tool")
	}
	if alphaTurn1SawDelegationPrompt {
		t.Fatalf("Matrix-origin turn on bot with DisableAutoTasks=true must NOT include start_task delegation prompt")
	}
	mu.Unlock()

	// --- Part 2: Re-enable auto tasks -> Matrix-origin turn creates user-owned child task ---
	alpha.DisableAutoTasks = false
	if _, err := st.UpdateBot(ctx, alpha); err != nil {
		t.Fatal(err)
	}
	sendToAlpha("part2-direct-task")
	waitAlphaRoomContains("part2 summary for matrix")

	alphaTasks, err := st.ListTasksByParent(ctx, alpha.ID)
	if err != nil || len(alphaTasks) != 1 {
		t.Fatalf("expected 1 child task under alpha, got %d (err=%v)", len(alphaTasks), err)
	}
	if alphaTasks[0].TaskRequesterBotID != "" || alphaTasks[0].TaskRequesterPodID != "" {
		t.Fatalf("Matrix-origin direct task must have empty peer requester, got bot=%q pod=%q",
			alphaTasks[0].TaskRequesterBotID, alphaTasks[0].TaskRequesterPodID)
	}
	// Child task must never get its own Matrix room.
	if r, err := st.GetMatrixRoom(ctx, alphaTasks[0].ID); err == nil {
		t.Fatalf("child task unexpectedly got a Matrix room: %+v", r)
	}

	// --- Part 3: Matrix-origin turn -> cross-bot peer relay -> worker child task tracks requester ---
	sendToAlpha("part3-peer-relay")
	waitAlphaRoomContains("part3 relayed answer for matrix")

	betaTasks, err := st.ListTasksByParent(ctx, beta.ID)
	if err != nil || len(betaTasks) != 1 {
		t.Fatalf("expected 1 child task under beta, got %d (err=%v)", len(betaTasks), err)
	}
	if betaTasks[0].TaskRequesterBotID != alpha.ID || betaTasks[0].TaskRequesterPodID != pod.ID || betaTasks[0].TaskRequesterHop != 1 {
		t.Fatalf("beta's relayed task requester = (bot=%q, pod=%q, hop=%d), want (bot=%q, pod=%q, hop=1)",
			betaTasks[0].TaskRequesterBotID, betaTasks[0].TaskRequesterPodID, betaTasks[0].TaskRequesterHop,
			alpha.ID, pod.ID)
	}
	if r, err := st.GetMatrixRoom(ctx, betaTasks[0].ID); err == nil {
		t.Fatalf("beta's child task unexpectedly got a Matrix room: %+v", r)
	}

	// Internal task_event and bot_message payloads must never leak into alpha's Matrix room.
	allAlphaBodies := strings.Join(hs.bodies(alphaRoom.RoomID), "\n")
	for _, forbidden := range []string{"part2-child-done", "part3-child-done", "beta-final-relay-answer", "task_event"} {
		if strings.Contains(allAlphaBodies, forbidden) {
			t.Fatalf("internal event text %q leaked into alpha Matrix room:\n%s", forbidden, allAlphaBodies)
		}
	}
}
