package store

import (
	"context"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func countRows(t *testing.T, s *SQLiteStore, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

// TestResetPodHistory verifies ResetPodHistory wipes a Pod's chat/history
// rows and child tasks in one transaction while preserving the Pod config,
// surviving parent bot settings (including recurring cron schedules), and
// every other Pod — and that it works on a locked encrypted Pod without
// unlocking it.
func TestResetPodHistory(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	target := mustCreatePod(t, s, "target")
	other := mustCreatePod(t, s, "other")

	parent, err := s.CreateBot(ctx, model.Bot{
		PodID:              target.ID,
		Name:               "coder",
		DisplayName:        "Coder",
		Description:        "writes code",
		SystemPrompt:       "you are a coder",
		Model:              "m1",
		VisionModel:        "v1",
		ReasoningEffort:    "high",
		Temperature:        0.7,
		TTSEnabled:         true,
		TTSVoice:           "nova",
		TTSStyle:           "prompt",
		TTSStylePrompt:     "speak plainly",
		AvatarHead:         model.AvatarHeadGoldeneye,
		AvatarConfig:       `{"texture":"/api/pods/` + target.ID + `/files?path=%2Fworkspace%2Fbots%2Fcoder%2Fgoldeneye-texture.png"}`,
		ContextWindow:      8192,
		DefaultCwd:         "/workspace",
		Env:                map[string]string{"K": "V"},
		DisabledSkills:     []string{"web_search"},
		ActiveCheckpointID: "cp-stale",
		State:              model.BotStateThinking,
	})
	if err != nil {
		t.Fatalf("CreateBot parent: %v", err)
	}

	otherBot := mustCreateBot(t, s, other.ID, "other-bot")

	// Child tasks bump the parent's next_task_seq and carry their own history.
	task1 := mustCreateTask(t, s, parent, "task one")
	task2 := mustCreateTask(t, s, parent, "task two")
	otherTask := mustCreateTask(t, s, otherBot, "other task")

	// Chat transcripts (plaintext Pods are FTS-indexed).
	appendMsg(t, s, parent.ID, target.ID, "parent hello deploy")
	appendMsg(t, s, task1.ID, target.ID, "task one note")
	appendMsg(t, s, otherBot.ID, other.ID, "other hello deploy")

	// Checkpoints.
	if _, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: parent.ID, CoveredThroughSeq: 1, SummaryMarkdown: "parent cp"}); err != nil {
		t.Fatalf("CreateCheckpoint parent: %v", err)
	}
	if _, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: task1.ID, CoveredThroughSeq: 1, SummaryMarkdown: "task cp"}); err != nil {
		t.Fatalf("CreateCheckpoint task: %v", err)
	}

	// Mailbox events.
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: parent.ID, EventType: model.EventTimer}); err != nil {
		t.Fatalf("EnqueueMailbox parent: %v", err)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: task1.ID, EventType: model.EventTimer}); err != nil {
		t.Fatalf("EnqueueMailbox task: %v", err)
	}

	// Speech events.
	if _, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: parent.ID, PodID: target.ID, Text: "hello", Voice: "nova", Phase: "opening", Seq: 1}); err != nil {
		t.Fatalf("AppendSpeechEvent: %v", err)
	}

	// Task chains.
	if err := s.RecordTaskChain(ctx, "chain-1", task1.ID, target.ID); err != nil {
		t.Fatalf("RecordTaskChain: %v", err)
	}
	if err := s.RecordTaskChain(ctx, "chain-2", task2.ID, target.ID); err != nil {
		t.Fatalf("RecordTaskChain: %v", err)
	}

	// Cached memory + skills.
	if err := s.SaveCachedMemory(ctx, parent.ID, "parent memory"); err != nil {
		t.Fatalf("SaveCachedMemory parent: %v", err)
	}
	if err := s.SaveCachedMemory(ctx, task1.ID, "task memory"); err != nil {
		t.Fatalf("SaveCachedMemory task: %v", err)
	}
	if err := s.SaveCachedPodSkills(ctx, target.ID, "coder", []model.SkillMeta{{Name: "skill-1", Scope: "pod"}}); err != nil {
		t.Fatalf("SaveCachedPodSkills: %v", err)
	}

	// Schedules: a recurring cron (survives) and a one-shot (wiped) on the
	// parent, plus a cron on a child task (wiped as a child-task schedule).
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: parent.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "tick", Enabled: true, NextRunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreateSchedule parent cron: %v", err)
	}
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: parent.ID, Kind: "once", Spec: "60", Prompt: "once", Enabled: true, NextRunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreateSchedule parent once: %v", err)
	}
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: task1.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "task cron", Enabled: true, NextRunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreateSchedule task cron: %v", err)
	}

	if err := s.ResetPodHistory(ctx, target.ID); err != nil {
		t.Fatalf("ResetPodHistory: %v", err)
	}

	// --- Target Pod history is gone. -------------------------------------
	if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE pod_id = ?`, target.ID); n != 0 {
		t.Errorf("messages remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM messages_fts WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, target.ID); n != 0 {
		t.Errorf("messages_fts remaining = %d, want 0", n)
	}
	if hits, err := s.SearchMessagesFTS(ctx, parent.ID, "deploy", 10); err != nil || len(hits) != 0 {
		t.Errorf("SearchMessagesFTS after reset = %v, %v (want 0 hits)", hits, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM checkpoints WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, target.ID); n != 0 {
		t.Errorf("checkpoints remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM mailbox_events WHERE pod_id = ?`, target.ID); n != 0 {
		t.Errorf("mailbox_events remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM speech_events WHERE pod_id = ?`, target.ID); n != 0 {
		t.Errorf("speech_events remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM task_chains WHERE pod_id = ?`, target.ID); n != 0 {
		t.Errorf("task_chains remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM cached_bot_memory WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, target.ID); n != 0 {
		t.Errorf("cached_bot_memory remaining = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM cached_pod_skills WHERE pod_id = ?`, target.ID); n != 0 {
		t.Errorf("cached_pod_skills remaining = %d, want 0", n)
	}
	if tasks, err := s.ListTasksByPod(ctx, target.ID); err != nil || len(tasks) != 0 {
		t.Errorf("tasks after reset = %+v (err %v), want none", tasks, err)
	}
	if tasks, err := s.ListTasksByParent(ctx, parent.ID); err != nil || len(tasks) != 0 {
		t.Errorf("parent tasks after reset = %+v (err %v), want none", tasks, err)
	}
	schedules, err := s.ListSchedulesByBot(ctx, parent.ID)
	if err != nil {
		t.Fatalf("ListSchedulesByBot: %v", err)
	}
	if len(schedules) != 1 || schedules[0].Kind != "cron" {
		t.Errorf("parent schedules after reset = %+v, want exactly the recurring cron", schedules)
	}

	// --- Surviving parent bot settings + runtime reset. -------------------
	got, err := s.GetBot(ctx, parent.ID)
	if err != nil {
		t.Fatalf("GetBot parent after reset: %v", err)
	}
	if got.Name != "coder" || got.DisplayName != "Coder" || got.Model != "m1" ||
		got.SystemPrompt != "you are a coder" || got.AvatarHead != model.AvatarHeadGoldeneye ||
		got.AvatarConfig != `{"texture":"/api/pods/`+target.ID+`/files?path=%2Fworkspace%2Fbots%2Fcoder%2Fgoldeneye-texture.png"}` ||
		got.Env["K"] != "V" || len(got.DisabledSkills) != 1 || got.DisabledSkills[0] != "web_search" ||
		got.TTSVoice != "nova" || got.ContextWindow != 8192 || got.DefaultCwd != "/workspace" {
		t.Errorf("parent bot settings lost: %+v", got)
	}
	if got.State != model.BotStateSleeping {
		t.Errorf("parent State = %q, want %q", got.State, model.BotStateSleeping)
	}
	if got.ActiveCheckpointID != "" {
		t.Errorf("parent ActiveCheckpointID = %q, want empty", got.ActiveCheckpointID)
	}
	if n := countRows(t, s, `SELECT next_task_seq FROM bots WHERE id = ?`, parent.ID); n != 0 {
		t.Errorf("parent next_task_seq = %d, want 0", n)
	}

	// --- Other Pod is completely untouched. ------------------------------
	if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE pod_id = ?`, other.ID); n != 1 {
		t.Errorf("other pod messages = %d, want 1", n)
	}
	if tasks, err := s.ListTasksByPod(ctx, other.ID); err != nil || len(tasks) != 1 || tasks[0].ID != otherTask.ID {
		t.Errorf("other pod tasks after reset = %+v (err %v), want its one task", tasks, err)
	}
	if hits, err := s.SearchMessagesFTS(ctx, otherBot.ID, "deploy", 10); err != nil || len(hits) != 1 {
		t.Errorf("other pod FTS after reset = %v, %v (want 1 hit)", hits, err)
	}

	// --- Locked encrypted Pod: reset succeeds without unlocking, sealed
	// values preserved. ----------------------------------------------------
	t.Run("locked_encrypted_pod", func(t *testing.T) {
		vt := vault.New()
		dek, _ := vault.GenerateDEK()
		enc, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed-dek", AutoLockSeconds: 43200})
		if err != nil {
			t.Fatalf("create encrypted pod: %v", err)
		}
		vt.UnlockPodWithDEK(enc, dek)
		s.SetKeyring(vt)

		encBot, err := s.CreateBot(ctx, model.Bot{PodID: enc.ID, Name: "agent", SystemPrompt: "top secret instructions"})
		if err != nil {
			t.Fatalf("create encrypted bot: %v", err)
		}
		appendMsg(t, s, encBot.ID, enc.ID, "secret message")

		vt.LockPod(enc.ID)
		if err := s.ResetPodHistory(ctx, enc.ID); err != nil {
			t.Fatalf("ResetPodHistory on locked encrypted pod: %v", err)
		}

		gotPod, err := s.GetPod(ctx, enc.ID)
		if err != nil {
			t.Fatalf("GetPod locked after reset: %v", err)
		}
		if gotPod.EncryptedDEK != "sealed-dek" {
			t.Errorf("EncryptedDEK changed: %q", gotPod.EncryptedDEK)
		}
		if locked, _ := vt.PodLockState(gotPod); !locked {
			t.Error("locked pod was unlocked by ResetPodHistory")
		}
		gotBot, err := s.GetBot(ctx, encBot.ID)
		if err != nil {
			t.Fatalf("GetBot locked after reset: %v", err)
		}
		if gotBot.SystemPrompt != "top secret instructions" {
			t.Errorf("encrypted bot SystemPrompt changed: %q", gotBot.SystemPrompt)
		}
		if gotBot.State != model.BotStateSleeping {
			t.Errorf("encrypted bot State = %q, want %q", gotBot.State, model.BotStateSleeping)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE pod_id = ?`, enc.ID); n != 0 {
			t.Errorf("encrypted pod messages remaining = %d, want 0", n)
		}
	})
}

// TestResetPodHistoryMissingPod returns ErrNotFound for an unknown Pod.
func TestResetPodHistoryMissingPod(t *testing.T) {
	s := newTestStore(t)
	if err := s.ResetPodHistory(context.Background(), "no-such-pod"); err != ErrNotFound {
		t.Fatalf("ResetPodHistory unknown pod = %v, want ErrNotFound", err)
	}
}
