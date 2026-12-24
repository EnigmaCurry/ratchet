package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func newTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustCreatePod(t *testing.T, s *SQLiteStore, slug string) model.Pod {
	t.Helper()
	p, err := s.CreatePod(context.Background(), model.Pod{Slug: slug, DisplayName: slug})
	if err != nil {
		t.Fatalf("create pod %q: %v", slug, err)
	}
	return p
}

func mustCreateBot(t *testing.T, s *SQLiteStore, podID, name string) model.Bot {
	t.Helper()
	b, err := s.CreateBot(context.Background(), model.Bot{PodID: podID, Name: name, State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot %q: %v", name, err)
	}
	return b
}

func appendMsg(t *testing.T, s *SQLiteStore, botID, podID, content string) model.Message {
	t.Helper()
	m, err := s.AppendMessage(context.Background(), model.Message{
		BotID: botID, PodID: podID, Role: "user", EventType: model.EventUserMessage, Content: content,
	})
	if err != nil {
		t.Fatalf("append message: %v", err)
	}
	return m
}

func TestPodCRUD(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p, err := s.CreatePod(ctx, model.Pod{Slug: "infra", DisplayName: "Infra"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.ID == "" {
		t.Fatal("expected generated ID")
	}
	if p.CreatedAt.IsZero() {
		t.Fatal("expected created_at")
	}

	got, err := s.GetPod(ctx, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Slug != "infra" {
		t.Fatalf("slug = %q", got.Slug)
	}
	if got.Env == nil || got.DisabledSkills == nil || got.AllowedPrivilegedPods == nil {
		t.Fatal("expected non-nil maps/slices on read")
	}

	bySlug, err := s.GetPodBySlug(ctx, "infra")
	if err != nil {
		t.Fatalf("get by slug: %v", err)
	}
	if bySlug.ID != p.ID {
		t.Fatalf("by slug id = %q want %q", bySlug.ID, p.ID)
	}

	mustCreatePod(t, s, "webapp")
	pods, err := s.ListPods(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pods) != 2 {
		t.Fatalf("list len = %d", len(pods))
	}
	if pods[0].Slug != "infra" || pods[1].Slug != "webapp" {
		t.Fatalf("unexpected order: %v %v", pods[0].Slug, pods[1].Slug)
	}

	p.DisplayName = "Infra Updated"
	p.Env = map[string]string{"A": "b"}
	upd, err := s.UpdatePod(ctx, p)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.DisplayName != "Infra Updated" || upd.Env["A"] != "b" {
		t.Fatalf("update not applied: %+v", upd)
	}

	if err := s.DeletePod(ctx, p.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetPod(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := s.DeletePod(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on double delete, got %v", err)
	}
}

func TestPodSlugValidation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	cases := []string{"", "Infra", "has space", "has/slash", "has.dot"}
	for _, slug := range cases {
		if _, err := s.CreatePod(ctx, model.Pod{Slug: slug}); err == nil {
			t.Errorf("expected error for slug %q", slug)
		}
	}

	mustCreatePod(t, s, "dup")
	if _, err := s.CreatePod(ctx, model.Pod{Slug: "dup"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}

func TestPrivilegedStartupLatching(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	p, err := s.CreatePod(ctx, model.Pod{Slug: "infra", Privileged: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !p.Privileged {
		t.Fatal("expected privileged")
	}
	if p.PrivilegedActive {
		t.Fatal("privileged must not be active before restart")
	}
	if !p.PrivilegedRestartNeeded {
		t.Fatal("expected restart-needed")
	}
	if s.IsPodPrivilegedActive(p.ID) {
		t.Fatal("IsPodPrivilegedActive should be false before restart")
	}
	s.Close()

	// Reopen simulates a daemon restart.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err := s2.GetPod(ctx, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.PrivilegedActive {
		t.Fatal("privileged should be active after restart")
	}
	if got.PrivilegedRestartNeeded {
		t.Fatal("no restart needed after latching")
	}
	if !s2.IsPodPrivilegedActive(p.ID) {
		t.Fatal("IsPodPrivilegedActive should be true after restart")
	}

	// Toggle off: persists immediately but stays active until next restart.
	got.Privileged = false
	upd, err := s2.UpdatePod(ctx, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.Privileged {
		t.Fatal("privileged should be false")
	}
	if !upd.PrivilegedActive {
		t.Fatal("still active until restart")
	}
	if !upd.PrivilegedRestartNeeded {
		t.Fatal("restart needed after toggle")
	}
	s2.Close()

	s3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	defer s3.Close()
	got3, err := s3.GetPod(ctx, p.ID)
	if err != nil {
		t.Fatalf("get2: %v", err)
	}
	if got3.PrivilegedActive {
		t.Fatal("privileged should be inactive after toggle + restart")
	}
	if got3.PrivilegedRestartNeeded {
		t.Fatal("no restart needed after latch of false")
	}
}

func TestBotCRUDAndScoping(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p1 := mustCreatePod(t, s, "webapp")
	p2 := mustCreatePod(t, s, "mobile")

	b1 := mustCreateBot(t, s, p1.ID, "coder")
	if b1.ID == "" || b1.CreatedAt.IsZero() {
		t.Fatal("expected generated id/timestamp")
	}
	// Same name, different pod is allowed.
	mustCreateBot(t, s, p2.ID, "coder")
	// Same name, same pod is rejected.
	if _, err := s.CreateBot(ctx, model.Bot{PodID: p1.ID, Name: "coder"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate name error, got %v", err)
	}

	got, err := s.GetBotByPodAndName(ctx, p1.ID, "coder")
	if err != nil {
		t.Fatalf("get by name: %v", err)
	}
	if got.ID != b1.ID {
		t.Fatalf("id mismatch")
	}

	// Invalid names.
	for _, name := range []string{"", "Coder", "has space"} {
		if _, err := s.CreateBot(ctx, model.Bot{PodID: p1.ID, Name: name}); err == nil {
			t.Errorf("expected error for bot name %q", name)
		}
	}

	if err := s.UpdateBotState(ctx, b1.ID, model.BotStateThinking); err != nil {
		t.Fatalf("update state: %v", err)
	}
	got, _ = s.GetBot(ctx, b1.ID)
	if got.State != model.BotStateThinking {
		t.Fatalf("state = %q", got.State)
	}

	b1.Description = "desc"
	b1.Model = "Qwen4-35B-A3B"
	if _, err := s.UpdateBot(ctx, b1); err != nil {
		t.Fatalf("update bot: %v", err)
	}
	got, _ = s.GetBot(ctx, b1.ID)
	if got.Description != "desc" || got.Model != "Qwen4-35B-A3B" {
		t.Fatalf("update not applied: %+v", got)
	}

	bots, err := s.ListBotsByPod(ctx, p1.ID)
	if err != nil {
		t.Fatalf("list by pod: %v", err)
	}
	if len(bots) != 1 {
		t.Fatalf("list by pod len = %d", len(bots))
	}
	all, err := s.ListAllBots(ctx)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("list all len = %d", len(all))
	}

	if err := s.DeleteBot(ctx, b1.ID); err != nil {
		t.Fatalf("delete bot: %v", err)
	}
	if _, err := s.GetBot(ctx, b1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestBotVisionModelRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")

	created, err := s.CreateBot(ctx, model.Bot{
		PodID: pod.ID, Name: "vision", Model: "Qwen4-35B-A3B",
		VisionModel: "Qwen2.5-VL-7B-Instruct",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.VisionModel != "Qwen2.5-VL-7B-Instruct" {
		t.Fatalf("create VisionModel = %q", created.VisionModel)
	}

	got, err := s.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.VisionModel != "Qwen2.5-VL-7B-Instruct" {
		t.Fatalf("get VisionModel = %q", got.VisionModel)
	}

	got.VisionModel = "llava-v1.6-vicuna"
	upd, err := s.UpdateBot(ctx, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.VisionModel != "llava-v1.6-vicuna" {
		t.Fatalf("update VisionModel = %q", upd.VisionModel)
	}
}

func TestBotVisionModelUpgradeMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")

	// Build a legacy DB (no vision_model column) using the pre-migration schema.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	stmts := []string{
		`CREATE TABLE pods (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL DEFAULT '', sandbox_image TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', privileged INTEGER NOT NULL DEFAULT 0, allow_privileged_messages INTEGER NOT NULL DEFAULT 0, allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]', idle_reap_seconds INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE bots (
			id                   TEXT PRIMARY KEY,
			pod_id               TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
			name                 TEXT NOT NULL,
			display_name         TEXT NOT NULL DEFAULT '',
			description          TEXT NOT NULL DEFAULT '',
			system_prompt        TEXT NOT NULL DEFAULT '',
			model                TEXT NOT NULL DEFAULT '',
			reasoning_effort     TEXT NOT NULL DEFAULT '',
			temperature          REAL NOT NULL DEFAULT 0,
			context_window       INTEGER NOT NULL DEFAULT 0,
			default_cwd          TEXT NOT NULL DEFAULT '',
			env_json             TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state                TEXT NOT NULL DEFAULT 'sleeping',
			created_at           INTEGER NOT NULL DEFAULT 0,
			UNIQUE(pod_id, name)
		)`,
		`INSERT INTO pods (id, slug) VALUES ('pod-1', 'legacy')`,
		`INSERT INTO bots (id, pod_id, name, model) VALUES ('bot-1', 'pod-1', 'ops', 'Qwen4-35B-A3B')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("legacy exec: %v", err)
		}
	}
	_ = db.Close()

	// Opening applies the idempotent migration.
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded DB: %v", err)
	}
	defer s.Close()

	got, err := s.GetBot(context.Background(), "bot-1")
	if err != nil {
		t.Fatalf("GetBot after migration: %v", err)
	}
	if got.VisionModel != "" {
		t.Fatalf("expected empty VisionModel after migration, got %q", got.VisionModel)
	}

	// The column is now writable.
	got.VisionModel = "Qwen2.5-VL-7B-Instruct"
	if _, err := s.UpdateBot(context.Background(), got); err != nil {
		t.Fatalf("UpdateBot after migration: %v", err)
	}
	again, err := s.GetBot(context.Background(), "bot-1")
	if err != nil || again.VisionModel != "Qwen2.5-VL-7B-Instruct" {
		t.Fatalf("VisionModel not persisted after migration: %+v %v", again, err)
	}
}

func TestBotTTSRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")

	// Defaults: disabled, empty voice.
	def := mustCreateBot(t, s, pod.ID, "defaults")
	if def.TTSEnabled || def.TTSVoice != "" {
		t.Fatalf("expected default TTSEnabled=false/TTSVoice=\"\", got %+v", def)
	}

	created, err := s.CreateBot(ctx, model.Bot{
		PodID: pod.ID, Name: "speaker",
		TTSEnabled: true, TTSVoice: "Harper",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !created.TTSEnabled || created.TTSVoice != "Harper" {
		t.Fatalf("create TTS fields = %+v", created)
	}

	got, err := s.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.TTSEnabled || got.TTSVoice != "Harper" {
		t.Fatalf("get TTS fields = %+v", got)
	}

	got.TTSEnabled = false
	got.TTSVoice = "Zoey"
	upd, err := s.UpdateBot(ctx, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.TTSEnabled || upd.TTSVoice != "Zoey" {
		t.Fatalf("update TTS fields = %+v", upd)
	}

	list, err := s.ListBotsByPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, b := range list {
		if b.ID != got.ID {
			continue
		}
		if b.TTSEnabled || b.TTSVoice != "Zoey" {
			t.Fatalf("list TTS fields = %+v", b)
		}
		return
	}
	t.Fatalf("updated bot not found in ListBotsByPod")
}

func TestBotAvatarHeadRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "avatars")

	// The zero value stays "" (the UI renders it as the default "ratchet").
	def := mustCreateBot(t, s, pod.ID, "defaults")
	if def.AvatarHead != "" {
		t.Fatalf("expected default AvatarHead=\"\", got %q", def.AvatarHead)
	}
	if got, err := s.GetBot(ctx, def.ID); err != nil || got.AvatarHead != "" {
		t.Fatalf("GetBot default AvatarHead = %q, %v", got.AvatarHead, err)
	}

	created, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "cyber", AvatarHead: model.AvatarHeadCyber})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.AvatarHead != model.AvatarHeadCyber {
		t.Fatalf("create AvatarHead = %q", created.AvatarHead)
	}
	got, err := s.GetBot(ctx, created.ID)
	if err != nil || got.AvatarHead != model.AvatarHeadCyber {
		t.Fatalf("get AvatarHead = %q, %v", got.AvatarHead, err)
	}

	got.AvatarHead = model.AvatarHeadRatchet
	upd, err := s.UpdateBot(ctx, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.AvatarHead != model.AvatarHeadRatchet {
		t.Fatalf("update AvatarHead = %q", upd.AvatarHead)
	}

	list, err := s.ListBotsByPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := map[string]string{def.ID: "", created.ID: model.AvatarHeadRatchet}
	for _, b := range list {
		expected, ok := want[b.ID]
		if !ok {
			continue
		}
		if b.AvatarHead != expected {
			t.Fatalf("list AvatarHead for %s = %q, want %q", b.ID, b.AvatarHead, expected)
		}
		delete(want, b.ID)
	}
	if len(want) != 0 {
		t.Fatalf("bots missing from ListBotsByPod: %v", want)
	}
}

func TestBotLatestReplySeq(t *testing.T) {
	run := func(t *testing.T, name string, setup func(*testing.T) (*SQLiteStore, model.Pod, model.Bot)) {
		t.Run(name, func(t *testing.T) {
			s, pod, bot := setup(t)
			ctx := context.Background()
			check := func(want int64) {
				t.Helper()
				got, err := s.GetBot(ctx, bot.ID)
				if err != nil {
					t.Fatalf("GetBot: %v", err)
				}
				if got.LatestReplySeq != want {
					t.Fatalf("LatestReplySeq = %d, want %d", got.LatestReplySeq, want)
				}
			}
			check(0)

			// User messages never count as replies.
			if _, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "hi"}); err != nil {
				t.Fatalf("user message: %v", err)
			}
			check(0)

			// Assistant tool-call messages never count (tool_calls_json != '[]'), even
			// when tagged EventType = model.EventAssistant ("assistant_reply") as in actor.go.
			if _, err := s.AppendMessage(ctx, model.Message{
				BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "running",
				ToolCalls: []model.ToolCall{{ID: "t1", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: "{}"}}},
			}); err != nil {
				t.Fatalf("tool call message: %v", err)
			}
			check(0)

			// Final assistant text reply (EventType = model.EventAssistant, no ToolCalls) advances.
			final, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "all done"})
			if err != nil {
				t.Fatalf("assistant reply: %v", err)
			}
			check(final.Seq)

			// interview_prompt and error_notice event types also advance.
			ip, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "tool", EventType: model.EventInterviewPrompt, Content: "pick one"})
			if err != nil {
				t.Fatalf("interview prompt: %v", err)
			}
			check(ip.Seq)

			en, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventErrorNotice, Content: "oops"})
			if err != nil {
				t.Fatalf("error notice: %v", err)
			}
			check(en.Seq)
		})
	}

	run(t, "plain", func(t *testing.T) (*SQLiteStore, model.Pod, model.Bot) {
		s := newTestStore(t)
		pod := mustCreatePod(t, s, "plain")
		bot := mustCreateBot(t, s, pod.ID, "coder")
		return s, pod, bot
	})

	run(t, "encrypted_unlocked", func(t *testing.T) (*SQLiteStore, model.Pod, model.Bot) {
		s, err := Open(filepath.Join(t.TempDir(), "ratchet.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		ctx := context.Background()
		vt := vault.New()
		dek, _ := vault.GenerateDEK()
		pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed-dek", AutoLockSeconds: 43200})
		if err != nil {
			t.Fatalf("create encrypted pod: %v", err)
		}
		vt.UnlockPodWithDEK(pod, dek)
		s.SetKeyring(vt)
		bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
		if err != nil {
			t.Fatalf("create bot: %v", err)
		}
		return s, pod, bot
	})
}

func TestMessagesList(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")
	bot := mustCreateBot(t, s, pod.ID, "coder")

	for i := 1; i <= 5; i++ {
		appendMsg(t, s, bot.ID, pod.ID, strings.Repeat("m", i))
	}

	// Newest 3 ascending.
	msgs, err := s.ListMessages(ctx, bot.ID, 0, 3)
	if err != nil {
		t.Fatalf("list newest: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("len = %d", len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != int64(3+i) {
			t.Fatalf("newest[%d].seq = %d", i, m.Seq)
		}
	}

	// beforeSeq pagination ascending.
	msgs, err = s.ListMessages(ctx, bot.ID, 4, 2)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Seq != 2 || msgs[1].Seq != 3 {
		t.Fatalf("before seq = %+v", msgs)
	}

	after, err := s.ListMessagesAfterSeq(ctx, bot.ID, 3)
	if err != nil {
		t.Fatalf("after: %v", err)
	}
	if len(after) != 2 || after[0].Seq != 4 || after[1].Seq != 5 {
		t.Fatalf("after = %+v", after)
	}

	rng, err := s.ListMessagesRange(ctx, bot.ID, 2, 3)
	if err != nil {
		t.Fatalf("range: %v", err)
	}
	if len(rng) != 3 || rng[0].Seq != 2 || rng[2].Seq != 4 {
		t.Fatalf("range = %+v", rng)
	}
}

func TestMessagesSenderPodSlug(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")
	sender := mustCreatePod(t, s, "infra")
	bot := mustCreateBot(t, s, pod.ID, "coder")

	appendMsg(t, s, bot.ID, pod.ID, "no sender")
	_, err := s.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventBotMessage,
		Content: "from infra", Sender: "ops", SenderPodID: sender.ID,
	})
	if err != nil {
		t.Fatalf("append with sender: %v", err)
	}

	msgs, err := s.ListMessages(ctx, bot.ID, 0, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("len = %d", len(msgs))
	}
	if msgs[0].SenderPodSlug != "" {
		t.Fatalf("msg0 sender slug = %q", msgs[0].SenderPodSlug)
	}
	if msgs[1].SenderPodSlug != "infra" || msgs[1].SenderPodID != sender.ID {
		t.Fatalf("msg1 sender = %q/%q", msgs[1].SenderPodSlug, msgs[1].SenderPodID)
	}
}

func TestSearchMessagesFTS(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	podA := mustCreatePod(t, s, "pod-a")
	podB := mustCreatePod(t, s, "pod-b")
	botA := mustCreateBot(t, s, podA.ID, "coder")
	botB := mustCreateBot(t, s, podB.ID, "coder")

	appendMsg(t, s, botA.ID, podA.ID, "the quick brown fox jumps over the lazy dog")
	appendMsg(t, s, botA.ID, podA.ID, "deploy to production now")
	appendMsg(t, s, botB.ID, podB.ID, "production outage at quick scale")

	// Strict bot_id isolation: only botA's production message should return.
	got, err := s.SearchMessagesFTS(ctx, botA.ID, "production", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 1 || got[0].Content != "deploy to production now" {
		t.Fatalf("search results = %+v", got)
	}

	got, err = s.SearchMessagesFTS(ctx, botB.ID, "production", 10)
	if err != nil {
		t.Fatalf("search botB: %v", err)
	}
	if len(got) != 1 || got[0].Content != "production outage at quick scale" {
		t.Fatalf("botB results = %+v", got)
	}

	// Punctuation is quoted into safe tokens.
	appendMsg(t, s, botA.ID, podA.ID, "server-error: 500! please (retry)")
	got, err = s.SearchMessagesFTS(ctx, botA.ID, "500!", 10)
	if err != nil {
		t.Fatalf("search punctuation: %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Content, "server-error") {
		t.Fatalf("punctuation results = %+v", got)
	}

	// Pure-punctuation query must not error and yields nothing.
	got, err = s.SearchMessagesFTS(ctx, botA.ID, "!!! ( ) ??? \" \"", 10)
	if err != nil {
		t.Fatalf("search pure punctuation: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty, got %+v", got)
	}

	// FTS5 operator words must not be interpreted as syntax.
	if _, err := s.SearchMessagesFTS(ctx, botA.ID, `OR NOT AND "production"`, 10); err != nil {
		t.Fatalf("operator query errored: %v", err)
	}
}

func TestSearchTranscriptSubstringFallbackStore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "fallback")
	bot := mustCreateBot(t, s, pod.ID, "agent")

	appendMsg(t, s, bot.ID, pod.ID, "Comic-book | DrQuinnQuellsQuantumQuirks#3")

	// FTS5 whole-token matching misses the camelCase substring ...
	fts, err := s.SearchMessagesFTS(ctx, bot.ID, "DrQuinn", 10)
	if err != nil {
		t.Fatalf("SearchMessagesFTS: %v", err)
	}
	if len(fts) != 0 {
		t.Fatalf("expected FTS to miss camelCase substring, got %+v", fts)
	}
	// ... while SearchBotHistory's case-insensitive substring match finds it.
	hits, err := s.SearchBotHistory(ctx, bot.ID, 0, 0, 10, "DrQuinn")
	if err != nil {
		t.Fatalf("SearchBotHistory: %v", err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Content, "DrQuinnQuellsQuantumQuirks#3") {
		t.Fatalf("substring search = %+v, %v", hits, err)
	}
}

func TestMailboxClaimDrainResume(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")
	bot := mustCreateBot(t, s, pod.ID, "coder")

	base := time.Now().UTC().Add(-time.Hour)
	for i := 1; i <= 3; i++ {
		_, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage,
			Payload:   []byte(fmt.Sprintf(`{"n":%d}`, i)),
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}

	// Claim oldest first.
	first, err := s.ClaimNextMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if first == nil {
		t.Fatal("expected an event")
	}
	if string(first.Payload) != `{"n":1}` {
		t.Fatalf("first payload = %s", first.Payload)
	}
	if first.Status != model.MailboxProcessing {
		t.Fatalf("first status = %q", first.Status)
	}

	// Drain the remaining two in FIFO order.
	drained, err := s.DrainPendingMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(drained) != 2 {
		t.Fatalf("drained len = %d", len(drained))
	}
	if string(drained[0].Payload) != `{"n":2}` || string(drained[1].Payload) != `{"n":3}` {
		t.Fatalf("drained order = %s %s", drained[0].Payload, drained[1].Payload)
	}
	if drained[0].Status != model.MailboxProcessing {
		t.Fatalf("drained status = %q", drained[0].Status)
	}

	// Nothing left.
	none, err := s.ClaimNextMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("claim none: %v", err)
	}
	if none != nil {
		t.Fatal("expected nil")
	}

	// Paused -> resume.
	for i := 0; i < 2; i++ {
		_, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID: bot.ID, PodID: pod.ID, EventType: model.EventBotMessage,
			Status: model.MailboxPausedHopLimit, HopCount: 5,
		})
		if err != nil {
			t.Fatalf("enqueue paused: %v", err)
		}
	}
	paused, err := s.ListPausedMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("list paused: %v", err)
	}
	if len(paused) != 2 {
		t.Fatalf("paused len = %d", len(paused))
	}

	n, err := s.ResumePausedMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n != 2 {
		t.Fatalf("resumed count = %d", n)
	}
	// Now claimable and hop_count reset.
	resumed, err := s.ClaimNextMailbox(ctx, bot.ID)
	if err != nil {
		t.Fatalf("claim resumed: %v", err)
	}
	if resumed == nil || resumed.HopCount != 0 || resumed.Status != model.MailboxProcessing {
		t.Fatalf("resumed event = %+v", resumed)
	}

	ids, err := s.ListBotsWithPendingMailbox(ctx)
	if err != nil {
		t.Fatalf("list pending bots: %v", err)
	}
	if len(ids) != 1 || ids[0] != bot.ID {
		t.Fatalf("pending bots = %v", ids)
	}
}

func TestCheckpoints(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")
	bot := mustCreateBot(t, s, pod.ID, "coder")

	cp1, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: bot.ID, CoveredThroughSeq: 10, SummaryMarkdown: "first"})
	if err != nil {
		t.Fatalf("create cp1: %v", err)
	}
	cp2, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: bot.ID, CoveredThroughSeq: 20, SummaryMarkdown: "second"})
	if err != nil {
		t.Fatalf("create cp2: %v", err)
	}
	if cp1.ID == "" || cp2.ID == "" {
		t.Fatal("expected ids")
	}

	got, err := s.GetCheckpoint(ctx, cp1.ID)
	if err != nil || got.SummaryMarkdown != "first" {
		t.Fatalf("get cp1: %v %+v", err, got)
	}

	cps, err := s.ListCheckpoints(ctx, bot.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(cps) != 2 || cps[0].CoveredThroughSeq != 10 || cps[1].CoveredThroughSeq != 20 {
		t.Fatalf("list = %+v", cps)
	}

	// Set active checkpoint on bot.
	if err := s.SetBotActiveCheckpoint(ctx, bot.ID, cp2.ID); err != nil {
		t.Fatalf("set active: %v", err)
	}
	b, _ := s.GetBot(ctx, bot.ID)
	if b.ActiveCheckpointID != cp2.ID {
		t.Fatalf("active checkpoint = %q", b.ActiveCheckpointID)
	}
}

func TestSchedulesDue(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "webapp")
	bot := mustCreateBot(t, s, pod.ID, "coder")

	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	due, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", NextRunAt: past, Enabled: true})
	if err != nil {
		t.Fatalf("create due: %v", err)
	}
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", NextRunAt: future, Enabled: true}); err != nil {
		t.Fatalf("create future: %v", err)
	}
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", NextRunAt: past, Enabled: false}); err != nil {
		t.Fatalf("create disabled: %v", err)
	}

	dueScheds, err := s.ListDueSchedules(ctx, now)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	if len(dueScheds) != 1 || dueScheds[0].ID != due.ID {
		t.Fatalf("due = %+v", dueScheds)
	}

	if err := s.UpdateScheduleAfterRun(ctx, due.ID, future, false); err != nil {
		t.Fatalf("update after run: %v", err)
	}
	dueScheds, _ = s.ListDueSchedules(ctx, now)
	if len(dueScheds) != 0 {
		t.Fatalf("due after run = %+v", dueScheds)
	}

	if err := s.CancelSchedule(ctx, due.ID, bot.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := s.GetSchedule(ctx, due.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	// Cancel scoped to wrong bot must not succeed.
	if err := s.CancelSchedule(ctx, "nope", bot.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCachedMemoryAndSkills(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if got, err := s.GetCachedMemory(ctx, "bot-1"); err != nil || got != "" {
		t.Fatalf("miss memory = %q %v", got, err)
	}
	if err := s.SaveCachedMemory(ctx, "bot-1", "pinned notes"); err != nil {
		t.Fatalf("save memory: %v", err)
	}
	if err := s.SaveCachedMemory(ctx, "bot-1", "updated notes"); err != nil {
		t.Fatalf("update memory: %v", err)
	}
	got, err := s.GetCachedMemory(ctx, "bot-1")
	if err != nil || got != "updated notes" {
		t.Fatalf("memory = %q %v", got, err)
	}

	skills, err := s.GetCachedPodSkills(ctx, "pod-1", "coder")
	if err != nil || skills == nil || len(skills) != 0 {
		t.Fatalf("miss skills = %#v %v", skills, err)
	}
	want := []model.SkillMeta{{Name: "bash", Description: "run commands", Scope: "pod"}}
	if err := s.SaveCachedPodSkills(ctx, "pod-1", "coder", want); err != nil {
		t.Fatalf("save skills: %v", err)
	}
	skills, err = s.GetCachedPodSkills(ctx, "pod-1", "coder")
	if err != nil || len(skills) != 1 || skills[0].Name != "bash" {
		t.Fatalf("skills = %+v %v", skills, err)
	}
}

func TestDeleteBotAndPodWithMessagesAndLegacyFTSTriggers(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/legacy-fts.db"
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()

	pod := mustCreatePod(t, s, "infra")
	botA := mustCreateBot(t, s, pod.ID, "alpha")
	botB := mustCreateBot(t, s, pod.ID, "beta")
	appendMsg(t, s, botA.ID, pod.ID, "hello from alpha bot searchable text")
	appendMsg(t, s, botB.ID, pod.ID, "hello from beta bot searchable text")
	_ = s.SaveCachedMemory(ctx, botA.ID, "alpha memory")

	// Simulate an older database that still had the broken external-content
	// FTS5 `VALUES ('delete', ...)` trigger installed, then reopen so migrate()
	// replaces it automatically.
	if _, err := s.db.Exec(`DROP TRIGGER IF EXISTS messages_ad;
		CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content, bot_id, seq)
			VALUES ('delete', old.seq, old.content, old.bot_id, old.seq);
		END;`); err != nil {
		t.Fatalf("install legacy trigger: %v", err)
	}
	_ = s.Close()

	s, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()

	// Deleting botA (which has messages + FTS entries + cached memory) must succeed.
	if err := s.DeleteBot(ctx, botA.ID); err != nil {
		t.Fatalf("DeleteBot with messages failed: %v", err)
	}
	if hits, err := s.SearchMessagesFTS(ctx, botA.ID, "searchable", 10); err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 FTS hits for deleted botA, got %+v (err=%v)", hits, err)
	}
	if mem, _ := s.GetCachedMemory(ctx, botA.ID); mem != "" {
		t.Fatalf("expected cached memory cleared on DeleteBot, got %q", mem)
	}

	// Deleting the Pod (which cascades to botB and its messages) must also succeed.
	if err := s.DeletePod(ctx, pod.ID); err != nil {
		t.Fatalf("DeletePod with bot messages failed: %v", err)
	}
	if hits, err := s.SearchMessagesFTS(ctx, botB.ID, "searchable", 10); err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 FTS hits for deleted pod's botB, got %+v (err=%v)", hits, err)
	}
}

func TestPodResourceLimitsPersistAndMigrate(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/legacy-pods.db"

	// Create a pre-migration pods table without cpu_limit / memory_limit_mb,
	// then call Open() and verify migrate() adds both columns idempotently.
	s0, err := Open(dbPath)
	if err != nil {
		t.Fatalf("initial open: %v", err)
	}
	_ = s0.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	created, err := s.CreatePod(ctx, model.Pod{
		Slug:          "limited",
		DisplayName:   "Limited Pod",
		CPULimit:      2.5,
		MemoryLimitMB: 4096,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if created.CPULimit != 2.5 || created.MemoryLimitMB != 4096 {
		t.Fatalf("CreatePod limits = (cpu=%v, mem=%d), want (2.5, 4096)", created.CPULimit, created.MemoryLimitMB)
	}

	got, err := s.GetPod(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.CPULimit != 2.5 || got.MemoryLimitMB != 4096 {
		t.Fatalf("GetPod limits = (cpu=%v, mem=%d), want (2.5, 4096)", got.CPULimit, got.MemoryLimitMB)
	}

	got.CPULimit = 0
	got.MemoryLimitMB = 8192
	updated, err := s.UpdatePod(ctx, got)
	if err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	if updated.CPULimit != 0 || updated.MemoryLimitMB != 8192 {
		t.Fatalf("UpdatePod limits = (cpu=%v, mem=%d), want (0, 8192)", updated.CPULimit, updated.MemoryLimitMB)
	}
}

func TestEncryptedPodAndSecurityCredentials(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	created, err := s.CreatePod(ctx, model.Pod{
		Slug:            "vaultpod",
		DisplayName:     "Vault Pod",
		Encrypted:       true,
		EncryptedDEK:    "sealed-dek-blob",
		AutoLockSeconds: 43200,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if !created.Encrypted || created.EncryptedDEK != "sealed-dek-blob" || created.AutoLockSeconds != 43200 {
		t.Fatalf("CreatePod encrypted fields = %+v", created)
	}

	// Updating AutoLockSeconds with empty EncryptedDEK (as decoded from JSON) preserves Encrypted + EncryptedDEK.
	updReq := created
	updReq.EncryptedDEK = ""
	updReq.AutoLockSeconds = 7200
	updated, err := s.UpdatePod(ctx, updReq)
	if err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	if !updated.Encrypted || updated.EncryptedDEK != "sealed-dek-blob" || updated.AutoLockSeconds != 7200 {
		t.Fatalf("UpdatePod encrypted fields = %+v", updated)
	}

	// VaultConfig CRUD
	if got, err := s.GetVaultConfig(ctx, "ryan@example.com"); err != nil || got != nil {
		t.Fatalf("initial GetVaultConfig = %+v %v", got, err)
	}
	now := time.Now().UTC()
	if err := s.SaveVaultConfig(ctx, model.VaultConfig{
		User:               "ryan@example.com",
		PublicKeyB64:       "pub-key-b64",
		PRFSaltB64:         "prf-salt-b64",
		RecoverySaltB64:    "rec-salt-b64",
		RecoveryWrappedKey: "rec-wrapped-key",
		RecoveryRotatedAt:  &now,
	}); err != nil {
		t.Fatalf("SaveVaultConfig: %v", err)
	}
	vcfg, err := s.GetVaultConfig(ctx, "ryan@example.com")
	if err != nil || vcfg == nil || vcfg.PublicKeyB64 != "pub-key-b64" || vcfg.RecoveryWrappedKey != "rec-wrapped-key" {
		t.Fatalf("GetVaultConfig = %+v %v", vcfg, err)
	}

	// WebAuthn PRF credential CRUD
	cred, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User:            "ryan@example.com",
		Name:            "YubiKey 5",
		CredentialIDB64: "cred-abc-123",
		PublicKeyAlg:    -7,
		PublicKeyB64:    "pkix-b64",
		PRFSaltB64:      "prf-salt-b64",
		WrappedKey:      "prf-wrapped-vault-key",
		SignCount:       1,
		Transports:      []string{"usb", "nfc"},
	})
	if err != nil {
		t.Fatalf("CreateWebAuthnCredential: %v", err)
	}
	list, err := s.ListWebAuthnCredentials(ctx, "ryan@example.com")
	if err != nil || len(list) != 1 || list[0].Name != "YubiKey 5" || list[0].WrappedKey != "prf-wrapped-vault-key" {
		t.Fatalf("ListWebAuthnCredentials = %+v %v", list, err)
	}
	byCID, err := s.GetWebAuthnCredentialByCredID(ctx, "cred-abc-123")
	if err != nil || byCID.ID != cred.ID || byCID.WrappedKey != "prf-wrapped-vault-key" {
		t.Fatalf("GetWebAuthnCredentialByCredID = %+v %v", byCID, err)
	}
	if err := s.UpdateWebAuthnCredentialUsage(ctx, cred.ID, 5, now); err != nil {
		t.Fatalf("UpdateWebAuthnCredentialUsage: %v", err)
	}
	byCID, _ = s.GetWebAuthnCredentialByCredID(ctx, "cred-abc-123")
	if byCID.SignCount != 5 || byCID.LastUsedAt == nil {
		t.Fatalf("after usage update = %+v", byCID)
	}
	if err := s.DeleteWebAuthnCredential(ctx, cred.ID, "other@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong user delete should fail with ErrNotFound, got %v", err)
	}
	if err := s.DeleteWebAuthnCredential(ctx, cred.ID, "ryan@example.com"); err != nil {
		t.Fatalf("DeleteWebAuthnCredential: %v", err)
	}
}

func TestUpdateBotRenameMigratesCachedSkills(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	pod := mustCreatePod(t, s, "rename")
	bot := mustCreateBot(t, s, pod.ID, "old-name")

	oldSkills := []model.SkillMeta{
		{Name: "alpha", Scope: "bot", SandboxPath: "/workspace/bots/old-name/skills/alpha/SKILL.md"},
		{Name: "beta", Scope: "pod", SandboxPath: "/workspace/skills/beta/SKILL.md"},
	}
	if err := s.SaveCachedPodSkills(ctx, pod.ID, "old-name", oldSkills); err != nil {
		t.Fatalf("seed skills: %v", err)
	}

	bot.Name = "new-name"
	got, err := s.UpdateBot(ctx, bot)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if got.Name != "new-name" {
		t.Fatalf("name = %q", got.Name)
	}

	migrated, err := s.GetCachedPodSkills(ctx, pod.ID, "new-name")
	if err != nil {
		t.Fatalf("get migrated: %v", err)
	}
	if len(migrated) != 2 {
		t.Fatalf("expected 2 migrated skills, got %d: %+v", len(migrated), migrated)
	}
	var alphaPath, betaPath string
	for _, sk := range migrated {
		switch sk.Name {
		case "alpha":
			alphaPath = sk.SandboxPath
		case "beta":
			betaPath = sk.SandboxPath
		}
	}
	if alphaPath != "/workspace/bots/new-name/skills/alpha/SKILL.md" {
		t.Fatalf("alpha path not migrated: %q", alphaPath)
	}
	if betaPath != "/workspace/skills/beta/SKILL.md" {
		t.Fatalf("pod-scoped beta path unexpectedly changed: %q", betaPath)
	}

	stale, err := s.GetCachedPodSkills(ctx, pod.ID, "old-name")
	if err != nil {
		t.Fatalf("get stale: %v", err)
	}
	if len(stale) != 0 {
		t.Fatalf("expected stale old-name row removed, got %+v", stale)
	}
}

func TestUpdateBotRenameDeletesStaleSkillRowWhenEmpty(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	pod := mustCreatePod(t, s, "rename-empty")
	bot := mustCreateBot(t, s, pod.ID, "empty-old")

	// Seed an empty (but present) cached row for the old name.
	if err := s.SaveCachedPodSkills(ctx, pod.ID, "empty-old", []model.SkillMeta{}); err != nil {
		t.Fatalf("seed empty skills: %v", err)
	}

	bot.Name = "empty-new"
	if _, err := s.UpdateBot(ctx, bot); err != nil {
		t.Fatalf("update: %v", err)
	}

	var staleCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cached_pod_skills WHERE pod_id = ? AND bot_name = ?`,
		pod.ID, "empty-old").Scan(&staleCount); err != nil {
		t.Fatalf("count stale: %v", err)
	}
	if staleCount != 0 {
		t.Fatalf("expected stale empty row removed, found %d row(s)", staleCount)
	}
}

func TestEncryptedPodStoreAtRestAndLockIsolation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	vt := vault.New()
	dek, _ := vault.GenerateDEK()

	pod, err := s.CreatePod(ctx, model.Pod{
		Slug:            "secret",
		DisplayName:     "Secret Pod",
		Encrypted:       true,
		EncryptedDEK:    "sealed-dek",
		AutoLockSeconds: 43200,
	})
	if err != nil {
		t.Fatalf("create encrypted pod: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)

	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}

	secret := "super-secret-plan-xyz"
	msg, err := s.AppendMessage(ctx, model.Message{
		BotID:            bot.ID,
		PodID:            pod.ID,
		Role:             "assistant",
		EventType:        model.EventAssistant,
		Content:          "secret content " + secret,
		ReasoningContent: "secret reasoning " + secret,
		ToolCalls: []model.ToolCall{{
			ID:       "tc1",
			Type:     "function",
			Function: model.ToolCallFunction{Name: "bash", Arguments: `{"cmd":"echo ` + secret + `"}`},
		}},
	})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if msg.Content != "secret content "+secret || msg.ReasoningContent != "secret reasoning "+secret {
		t.Fatalf("AppendMessage returned non-plaintext: %+v", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Arguments != `{"cmd":"echo `+secret+`"}` {
		t.Fatalf("AppendMessage tool calls mismatch: %+v", msg.ToolCalls)
	}

	cp, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: bot.ID, CoveredThroughSeq: msg.Seq, SummaryMarkdown: "checkpoint " + secret})
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	if cp.SummaryMarkdown != "checkpoint "+secret {
		t.Fatalf("CreateCheckpoint returned non-plaintext: %+v", cp)
	}

	ev, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID: bot.ID, PodID: pod.ID, EventType: model.EventTimer,
		Payload: json.RawMessage(`{"content":"mailbox ` + secret + `"}`),
	})
	if err != nil {
		t.Fatalf("EnqueueMailbox: %v", err)
	}
	if !strings.Contains(string(ev.Payload), secret) {
		t.Fatalf("EnqueueMailbox returned non-plaintext payload: %s", ev.Payload)
	}

	if err := s.SaveCachedMemory(ctx, bot.ID, "memory "+secret); err != nil {
		t.Fatalf("SaveCachedMemory: %v", err)
	}
	if err := s.SaveCachedPodSkills(ctx, pod.ID, "agent", []model.SkillMeta{{Name: "skill-" + secret, Scope: "pod"}}); err != nil {
		t.Fatalf("SaveCachedPodSkills: %v", err)
	}
	sc, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: bot.ID, Kind: "once", Prompt: "prompt " + secret,
		NextRunAt: time.Now().Add(-time.Minute), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if sc.Prompt != "prompt "+secret {
		t.Fatalf("CreateSchedule returned non-plaintext: %+v", sc)
	}

	// --- Inspect raw SQLite columns directly (separate connection) ---
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()

	assertEncryptedCol := func(table, col, secret string) {
		t.Helper()
		var val string
		if err := raw.QueryRow(`SELECT ` + col + ` FROM ` + table + ` LIMIT 1`).Scan(&val); err != nil {
			t.Fatalf("raw %s.%s: %v", table, col, err)
		}
		if !vault.IsEncryptedPodText(val) {
			t.Fatalf("%s.%s not encrypted: %q", table, col, val)
		}
		if strings.Contains(val, secret) {
			t.Fatalf("%s.%s leaks plaintext: %q", table, col, val)
		}
	}
	assertEncryptedCol("messages", "content", secret)
	assertEncryptedCol("messages", "reasoning_content", secret)
	assertEncryptedCol("messages", "tool_calls_json", secret)
	assertEncryptedCol("checkpoints", "summary_markdown", secret)
	assertEncryptedCol("mailbox_events", "payload_json", secret)
	assertEncryptedCol("cached_bot_memory", "content", secret)
	assertEncryptedCol("cached_pod_skills", "skills_json", secret)
	assertEncryptedCol("schedules", "prompt", secret)

	var ftsCount int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE bot_id = ?`, bot.ID).Scan(&ftsCount); err != nil {
		t.Fatalf("fts count: %v", err)
	}
	if ftsCount != 0 {
		t.Fatalf("messages_fts should be empty for encrypted pod, got %d", ftsCount)
	}

	// --- While unlocked: every read returns exact plaintext ---
	msgs, err := s.ListMessages(ctx, bot.ID, 0, 100)
	if err != nil || len(msgs) != 1 || msgs[0].Content != "secret content "+secret {
		t.Fatalf("ListMessages = %+v, %v", msgs, err)
	}
	hits, err := s.SearchMessagesFTS(ctx, bot.ID, secret, 10)
	if err != nil || len(hits) != 1 || hits[0].Content != "secret content "+secret {
		t.Fatalf("SearchMessagesFTS = %+v, %v", hits, err)
	}
	gotCP, err := s.GetCheckpoint(ctx, cp.ID)
	if err != nil || gotCP.SummaryMarkdown != "checkpoint "+secret {
		t.Fatalf("GetCheckpoint = %+v, %v", gotCP, err)
	}
	if _, err := s.ListPausedMailbox(ctx, bot.ID); err != nil {
		t.Fatalf("ListPausedMailbox: %v", err)
	}
	claimed, err := s.ClaimNextMailbox(ctx, bot.ID)
	if err != nil || claimed == nil || !strings.Contains(string(claimed.Payload), secret) {
		t.Fatalf("ClaimNextMailbox = %+v, %v", claimed, err)
	}
	mem, err := s.GetCachedMemory(ctx, bot.ID)
	if err != nil || mem != "memory "+secret {
		t.Fatalf("GetCachedMemory = %q, %v", mem, err)
	}
	skills, err := s.GetCachedPodSkills(ctx, pod.ID, "agent")
	if err != nil || len(skills) != 1 || skills[0].Name != "skill-"+secret {
		t.Fatalf("GetCachedPodSkills = %+v, %v", skills, err)
	}
	schedules, err := s.ListSchedulesByBot(ctx, bot.ID)
	if err != nil || len(schedules) != 1 || schedules[0].Prompt != "prompt "+secret {
		t.Fatalf("ListSchedulesByBot = %+v, %v", schedules, err)
	}
	due, err := s.ListDueSchedules(ctx, time.Now())
	if err != nil || len(due) != 1 || due[0].Prompt != "prompt "+secret {
		t.Fatalf("ListDueSchedules = %+v, %v", due, err)
	}

	// --- An unencrypted Pod's due schedule keeps firing while the encrypted Pod is locked ---
	plainPod := mustCreatePod(t, s, "plain")
	plainBot := mustCreateBot(t, s, plainPod.ID, "plainbot")
	if _, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: plainBot.ID, Kind: "once", Prompt: "plain prompt", NextRunAt: time.Now().Add(-time.Minute), Enabled: true,
	}); err != nil {
		t.Fatalf("create plain schedule: %v", err)
	}

	vt.LockPod(pod.ID)

	if _, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "locked"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("AppendMessage locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.ListMessages(ctx, bot.ID, 0, 100); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ListMessages locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.SearchMessagesFTS(ctx, bot.ID, secret, 10); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("SearchMessagesFTS locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: bot.ID, SummaryMarkdown: "locked"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("CreateCheckpoint locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.GetCheckpoint(ctx, cp.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("GetCheckpoint locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, EventType: model.EventTimer}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("EnqueueMailbox locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.ClaimNextMailbox(ctx, bot.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ClaimNextMailbox locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.GetCachedMemory(ctx, bot.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("GetCachedMemory locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.GetCachedPodSkills(ctx, pod.ID, "agent"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("GetCachedPodSkills locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.ListSchedulesByBot(ctx, bot.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ListSchedulesByBot locked = %v, want ErrPodLocked", err)
	}
	// ListDueSchedules must skip the locked Pod and still return the plain Pod's.
	dueAfterLock, err := s.ListDueSchedules(ctx, time.Now())
	if err != nil {
		t.Fatalf("ListDueSchedules after lock: %v", err)
	}
	if len(dueAfterLock) != 1 || dueAfterLock[0].BotID != plainBot.ID || dueAfterLock[0].Prompt != "plain prompt" {
		t.Fatalf("ListDueSchedules after lock = %+v, want plain pod's schedule only", dueAfterLock)
	}
}

func TestMigrateLegacyPlaintextEncryptedPod(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	pod, err := s.CreatePod(ctx, model.Pod{Slug: "legacy-secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}

	now := nowUTC()
	// Insert legacy plaintext rows directly, bypassing the encrypted write path.
	res, err := s.db.Exec(
		`INSERT INTO messages (bot_id, pod_id, role, event_type, content, reasoning_content, tool_calls_json, created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		bot.ID, pod.ID, "user", model.EventUserMessage, "legacy content", "legacy reasoning",
		`[{"id":"tc","type":"function","function":{"name":"bash","arguments":"{}"}}]`, toNanos(now),
	)
	if err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}
	msgSeq, _ := res.LastInsertId()
	// Simulate a legacy content-storing FTS row for that message.
	if _, err := s.db.Exec(
		`INSERT INTO messages_fts(rowid, content, bot_id, seq) VALUES (?,?,?,?)`,
		msgSeq, "legacy content", bot.ID, msgSeq); err != nil {
		t.Fatalf("insert legacy fts: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO checkpoints (id, bot_id, covered_through_seq, summary_markdown, created_at) VALUES (?,?,?,?,?)`,
		"cp1", bot.ID, msgSeq, "legacy summary", toNanos(now)); err != nil {
		t.Fatalf("insert legacy checkpoint: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO mailbox_events (id, bot_id, pod_id, event_type, payload_json, status, created_at) VALUES (?,?,?,?,?,?,?)`,
		"ev1", bot.ID, pod.ID, model.EventTimer, `{"content":"legacy payload"}`, model.MailboxPending, toNanos(now)); err != nil {
		t.Fatalf("insert legacy mailbox: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO cached_bot_memory (bot_id, content, updated_at) VALUES (?,?,?)`,
		bot.ID, "legacy memory", toNanos(now)); err != nil {
		t.Fatalf("insert legacy memory: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO cached_pod_skills (pod_id, bot_name, skills_json, updated_at) VALUES (?,?,?,?)`,
		pod.ID, "agent", `[{"name":"legacy-skill"}]`, toNanos(now)); err != nil {
		t.Fatalf("insert legacy skills: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO schedules (id, bot_id, kind, spec, prompt, next_run_at, enabled, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		"sch1", bot.ID, "once", "", "legacy prompt", toNanos(now), 1, toNanos(now)); err != nil {
		t.Fatalf("insert legacy schedule: %v", err)
	}

	dek, _ := vault.GenerateDEK()
	vt := vault.New()
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)

	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}

	// Raw rows are now enc:v1:...
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	for _, q := range []string{
		`SELECT content FROM messages`,
		`SELECT reasoning_content FROM messages`,
		`SELECT tool_calls_json FROM messages`,
		`SELECT summary_markdown FROM checkpoints`,
		`SELECT payload_json FROM mailbox_events`,
		`SELECT content FROM cached_bot_memory`,
		`SELECT skills_json FROM cached_pod_skills`,
		`SELECT prompt FROM schedules`,
	} {
		var val string
		if err := raw.QueryRow(q).Scan(&val); err != nil {
			t.Fatalf("raw %q: %v", q, err)
		}
		if !vault.IsEncryptedPodText(val) {
			t.Fatalf("expected encrypted after migrate for %q, got %q", q, val)
		}
	}
	var ftsCount int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&ftsCount); err != nil {
		t.Fatalf("fts count: %v", err)
	}
	if ftsCount != 0 {
		t.Fatalf("messages_fts should be empty after migrate, got %d", ftsCount)
	}

	// Decrypted reads return exact original data.
	msgs, err := s.ListMessages(ctx, bot.ID, 0, 100)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ListMessages = %+v, %v", msgs, err)
	}
	if msgs[0].Content != "legacy content" || msgs[0].ReasoningContent != "legacy reasoning" {
		t.Fatalf("message mismatch: %+v", msgs[0])
	}
	if len(msgs[0].ToolCalls) != 1 || msgs[0].ToolCalls[0].ID != "tc" {
		t.Fatalf("tool calls mismatch: %+v", msgs[0].ToolCalls)
	}
	if cp, err := s.GetCheckpoint(ctx, "cp1"); err != nil || cp.SummaryMarkdown != "legacy summary" {
		t.Fatalf("GetCheckpoint = %+v, %v", cp, err)
	}
	if mem, err := s.GetCachedMemory(ctx, bot.ID); err != nil || mem != "legacy memory" {
		t.Fatalf("GetCachedMemory = %q, %v", mem, err)
	}
	if skills, err := s.GetCachedPodSkills(ctx, pod.ID, "agent"); err != nil || len(skills) != 1 || skills[0].Name != "legacy-skill" {
		t.Fatalf("GetCachedPodSkills = %+v, %v", skills, err)
	}
	if scs, err := s.ListSchedulesByBot(ctx, bot.ID); err != nil || len(scs) != 1 || scs[0].Prompt != "legacy prompt" {
		t.Fatalf("ListSchedulesByBot = %+v, %v", scs, err)
	}
	if claimed, err := s.ClaimNextMailbox(ctx, bot.ID); err != nil || claimed == nil || !strings.Contains(string(claimed.Payload), "legacy payload") {
		t.Fatalf("ClaimNextMailbox = %+v, %v", claimed, err)
	}
}

func TestEncryptedPodAndBotEnvAtRest(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	vt := vault.New()
	dek, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK: %v", err)
	}

	// Unlock the Pod in the keyring BEFORE CreatePod so its env can be sealed
	// with the freshly generated ID.
	podID := newUUID()
	vt.UnlockPodWithDEK(model.Pod{ID: podID, Encrypted: true, AutoLockSeconds: 43200}, dek)
	s.SetKeyring(vt)

	pod, err := s.CreatePod(ctx, model.Pod{
		ID:              podID,
		Slug:            "secret",
		DisplayName:     "Secret Pod",
		Encrypted:       true,
		EncryptedDEK:    "sealed-dek",
		AutoLockSeconds: 43200,
		Env:             map[string]string{"POD_SECRET": "alpha-123"},
	})
	if err != nil {
		t.Fatalf("create encrypted pod: %v", err)
	}
	bot, err := s.CreateBot(ctx, model.Bot{
		PodID: pod.ID, Name: "agent", State: model.BotStateSleeping,
		Env: map[string]string{"BOT_SECRET": "beta-456"},
	})
	if err != nil {
		t.Fatalf("create encrypted bot: %v", err)
	}

	// Raw SQLite columns are sealed and leak neither key nor value.
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	rawEnv := func(q string, args ...any) string {
		t.Helper()
		var v string
		if err := raw.QueryRow(q, args...).Scan(&v); err != nil {
			t.Fatalf("raw query %q: %v", q, err)
		}
		return v
	}
	for name, v := range map[string]string{
		"pods.env_json": rawEnv(`SELECT env_json FROM pods WHERE id = ?`, pod.ID),
		"bots.env_json": rawEnv(`SELECT env_json FROM bots WHERE id = ?`, bot.ID),
	} {
		if !vault.IsEncryptedPodText(v) {
			t.Fatalf("%s not encrypted: %q", name, v)
		}
		for _, leak := range []string{"POD_SECRET", "alpha-123", "BOT_SECRET", "beta-456"} {
			if strings.Contains(v, leak) {
				t.Fatalf("%s leaks %q: %q", name, leak, v)
			}
		}
	}

	// Unlocked reads return the decrypted maps.
	assertUnlocked := func() {
		t.Helper()
		gp, err := s.GetPod(ctx, pod.ID)
		if err != nil || gp.Env["POD_SECRET"] != "alpha-123" {
			t.Fatalf("GetPod env = %+v, %v", gp.Env, err)
		}
		lp, err := s.ListPods(ctx)
		if err != nil {
			t.Fatalf("ListPods: %v", err)
		}
		found := false
		for _, p := range lp {
			if p.ID == pod.ID {
				found = true
				if p.Env["POD_SECRET"] != "alpha-123" {
					t.Fatalf("ListPods env = %+v", p.Env)
				}
			}
		}
		if !found {
			t.Fatalf("ListPods missing pod %q", pod.ID)
		}
		gb, err := s.GetBot(ctx, bot.ID)
		if err != nil || gb.Env["BOT_SECRET"] != "beta-456" {
			t.Fatalf("GetBot env = %+v, %v", gb.Env, err)
		}
		lbb, err := s.ListBotsByPod(ctx, pod.ID)
		if err != nil || len(lbb) != 1 || lbb[0].Env["BOT_SECRET"] != "beta-456" {
			t.Fatalf("ListBotsByPod env = %+v, %v", lbb, err)
		}
		lab, err := s.ListAllBots(ctx)
		if err != nil {
			t.Fatalf("ListAllBots: %v", err)
		}
		allFound := false
		for _, b := range lab {
			if b.ID == bot.ID {
				allFound = true
				if b.Env["BOT_SECRET"] != "beta-456" {
					t.Fatalf("ListAllBots env = %+v", b.Env)
				}
			}
		}
		if !allFound {
			t.Fatalf("ListAllBots missing bot %q", bot.ID)
		}
	}
	assertUnlocked()

	// Renaming the bot re-seals its env and must preserve BOT_SECRET.
	rb, err := s.GetBot(ctx, bot.ID)
	if err != nil {
		t.Fatalf("GetBot for rename: %v", err)
	}
	rb.Name = "agent-renamed"
	if _, err := s.UpdateBot(ctx, rb); err != nil {
		t.Fatalf("UpdateBot rename: %v", err)
	}
	rb2, err := s.GetBot(ctx, bot.ID)
	if err != nil || rb2.Name != "agent-renamed" || rb2.Env["BOT_SECRET"] != "beta-456" {
		t.Fatalf("renamed bot = %+v, %v", rb2, err)
	}

	// Capture the sealed ciphertext to prove locked non-secret updates preserve it.
	podCipher := rawEnv(`SELECT env_json FROM pods WHERE id = ?`, pod.ID)
	botCipher := rawEnv(`SELECT env_json FROM bots WHERE id = ?`, bot.ID)

	vt.LockPod(pod.ID)

	// Locked reads still succeed with empty env (never legacy plaintext).
	gp, err := s.GetPod(ctx, pod.ID)
	if err != nil || len(gp.Env) != 0 {
		t.Fatalf("locked GetPod env = %+v, %v", gp.Env, err)
	}
	lp, err := s.ListPods(ctx)
	if err != nil {
		t.Fatalf("locked ListPods: %v", err)
	}
	for _, p := range lp {
		if p.ID == pod.ID && len(p.Env) != 0 {
			t.Fatalf("locked ListPods env = %+v", p.Env)
		}
	}
	gb, err := s.GetBot(ctx, bot.ID)
	if err != nil || len(gb.Env) != 0 {
		t.Fatalf("locked GetBot env = %+v, %v", gb.Env, err)
	}
	lbb, err := s.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(lbb) != 1 || len(lbb[0].Env) != 0 {
		t.Fatalf("locked ListBotsByPod env = %+v, %v", lbb, err)
	}

	// Non-secret field updates while locked succeed and preserve the ciphertext.
	lpForUpdate, err := s.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("locked GetPod for update: %v", err)
	}
	lpForUpdate.DisplayName = "Locked Rename"
	if _, err := s.UpdatePod(ctx, lpForUpdate); err != nil {
		t.Fatalf("locked UpdatePod display_name: %v", err)
	}
	if got := rawEnv(`SELECT env_json FROM pods WHERE id = ?`, pod.ID); got != podCipher {
		t.Fatalf("locked UpdatePod changed env ciphertext: %q != %q", got, podCipher)
	}
	lbForUpdate, err := s.GetBot(ctx, bot.ID)
	if err != nil {
		t.Fatalf("locked GetBot for update: %v", err)
	}
	lbForUpdate.TTSEnabled = true
	if _, err := s.UpdateBot(ctx, lbForUpdate); err != nil {
		t.Fatalf("locked UpdateBot tts_enabled: %v", err)
	}
	if got := rawEnv(`SELECT env_json FROM bots WHERE id = ?`, bot.ID); got != botCipher {
		t.Fatalf("locked UpdateBot changed env ciphertext: %q != %q", got, botCipher)
	}

	// Non-empty env writes while locked fail closed.
	lpForUpdate.Env = map[string]string{"X": "1"}
	if _, err := s.UpdatePod(ctx, lpForUpdate); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked UpdatePod env = %v, want ErrPodLocked", err)
	}
	lbForUpdate.Env = map[string]string{"X": "1"}
	if _, err := s.UpdateBot(ctx, lbForUpdate); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked UpdateBot env = %v, want ErrPodLocked", err)
	}
	if _, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "locked-new", State: model.BotStateSleeping, Env: map[string]string{"X": "1"}}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked CreateBot env = %v, want ErrPodLocked", err)
	}

	// Unlock again: both secrets intact.
	vt.UnlockPodWithDEK(pod, dek)
	up, err := s.GetPod(ctx, pod.ID)
	if err != nil || up.Env["POD_SECRET"] != "alpha-123" {
		t.Fatalf("re-unlocked pod env = %+v, %v", up.Env, err)
	}
	ub, err := s.GetBot(ctx, bot.ID)
	if err != nil || ub.Env["BOT_SECRET"] != "beta-456" {
		t.Fatalf("re-unlocked bot env = %+v, %v", ub.Env, err)
	}

	// --- Legacy plaintext migration ---
	if _, err := s.db.Exec(`UPDATE pods SET env_json = ? WHERE id = ?`, `{"LEGACY_KEY":"legacy-val"}`, pod.ID); err != nil {
		t.Fatalf("legacy pod env: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE bots SET env_json = ? WHERE id = ?`, `{"LEGACY_KEY":"legacy-val"}`, bot.ID); err != nil {
		t.Fatalf("legacy bot env: %v", err)
	}
	vt.LockPod(pod.ID)
	legacyPod, err := s.GetPod(ctx, pod.ID)
	if err != nil || len(legacyPod.Env) != 0 {
		t.Fatalf("locked legacy pod env = %+v, %v", legacyPod.Env, err)
	}
	legacyBot, err := s.GetBot(ctx, bot.ID)
	if err != nil || len(legacyBot.Env) != 0 {
		t.Fatalf("locked legacy bot env = %+v, %v", legacyBot.Env, err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}
	if v := rawEnv(`SELECT env_json FROM pods WHERE id = ?`, pod.ID); !vault.IsEncryptedPodText(v) {
		t.Fatalf("pod env not encrypted after migrate: %q", v)
	}
	if v := rawEnv(`SELECT env_json FROM bots WHERE id = ?`, bot.ID); !vault.IsEncryptedPodText(v) {
		t.Fatalf("bot env not encrypted after migrate: %q", v)
	}
	migPod, err := s.GetPod(ctx, pod.ID)
	if err != nil || migPod.Env["LEGACY_KEY"] != "legacy-val" {
		t.Fatalf("migrated pod env = %+v, %v", migPod.Env, err)
	}
	migBot, err := s.GetBot(ctx, bot.ID)
	if err != nil || migBot.Env["LEGACY_KEY"] != "legacy-val" {
		t.Fatalf("migrated bot env = %+v, %v", migBot.Env, err)
	}
}

func TestUserSettingsRoundTripAndResolve(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Missing user returns (nil, nil).
	got, err := s.GetUserSettings(ctx, "alice@example.com")
	if err != nil {
		t.Fatalf("GetUserSettings(missing): %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for missing user, got %+v", got)
	}

	t1 := time.Now().Add(-2 * time.Hour)
	t2 := time.Now().Add(-time.Hour)
	alice := model.UserSettings{
		User:         "alice@example.com",
		ImageBaseURL: "https://api.openai.com/v1",
		ImageAPIKey:  "sk-alice-secret",
		ImageModel:   "gpt-image-1",
		UpdatedAt:    t1,
	}
	if err := s.UpsertUserSettings(ctx, alice); err != nil {
		t.Fatalf("UpsertUserSettings(alice): %v", err)
	}

	got, err = s.GetUserSettings(ctx, "alice@example.com")
	if err != nil || got == nil {
		t.Fatalf("GetUserSettings(alice) = %+v, %v", got, err)
	}
	if got.ImageBaseURL != alice.ImageBaseURL || got.ImageAPIKey != alice.ImageAPIKey || got.ImageModel != alice.ImageModel {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	if !got.UpdatedAt.Equal(t1) {
		t.Fatalf("updated_at = %v, want %v", got.UpdatedAt, t1)
	}

	// A second, later user qualifies for resolution.
	bob := model.UserSettings{
		User:         "bob@example.com",
		ImageBaseURL: "http://local:8080/v1",
		UpdatedAt:    t2,
	}
	if err := s.UpsertUserSettings(ctx, bob); err != nil {
		t.Fatalf("UpsertUserSettings(bob): %v", err)
	}

	// Preferred user resolves to its own row.
	res, err := s.ResolveImageGenSettings(ctx, "alice@example.com")
	if err != nil || res == nil || res.User != "alice@example.com" {
		t.Fatalf("ResolveImageGenSettings(alice) = %+v, %v", res, err)
	}

	// A user with no configured row falls back to the most recent configured row.
	res, err = s.ResolveImageGenSettings(ctx, "carol@example.com")
	if err != nil || res == nil || res.User != "bob@example.com" {
		t.Fatalf("ResolveImageGenSettings(carol) = %+v, %v", res, err)
	}

	// A user whose row configures nothing must NOT resolve to itself.
	empty := model.UserSettings{User: "carol@example.com", UpdatedAt: time.Now()}
	if err := s.UpsertUserSettings(ctx, empty); err != nil {
		t.Fatalf("UpsertUserSettings(carol): %v", err)
	}
	res, err = s.ResolveImageGenSettings(ctx, "carol@example.com")
	if err != nil || res == nil || res.User != "bob@example.com" {
		t.Fatalf("ResolveImageGenSettings(carol empty) = %+v, %v", res, err)
	}

	// A fresh store with no configured rows resolves to (nil, nil).
	s2 := newTestStore(t)
	res, err = s2.ResolveImageGenSettings(ctx, "nobody@example.com")
	if err != nil {
		t.Fatalf("ResolveImageGenSettings(nobody): %v", err)
	}
	if res != nil {
		t.Fatalf("expected nil resolution with no configured rows, got %+v", res)
	}
}

func TestUserSettingsTTSPronunciationsRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// No row yet.
	if us, err := s.GetUserSettings(ctx, "ryan@rymcg.tech"); err != nil || us != nil {
		t.Fatalf("initial GetUserSettings = %+v, %v", us, err)
	}

	// Empty JSON (never customized) round-trips as "".
	if err := s.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageAPIKey: "sk-test", TTSPronunciationsJSON: ""}); err != nil {
		t.Fatalf("UpsertUserSettings empty: %v", err)
	}
	us, err := s.GetUserSettings(ctx, "ryan@rymcg.tech")
	if err != nil || us == nil {
		t.Fatalf("GetUserSettings: %+v, %v", us, err)
	}
	if us.ImageAPIKey != "sk-test" || us.TTSPronunciationsJSON != "" {
		t.Fatalf("empty round-trip = %+v", us)
	}

	// Explicit empty-custom list round-trips as "[]" (never resurrected).
	if err := s.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageAPIKey: "sk-test", TTSPronunciationsJSON: "[]"}); err != nil {
		t.Fatalf("UpsertUserSettings empty-list: %v", err)
	}
	us, _ = s.GetUserSettings(ctx, "ryan@rymcg.tech")
	if us.TTSPronunciationsJSON != "[]" {
		t.Fatalf("empty-list round-trip = %q", us.TTSPronunciationsJSON)
	}

	// Rules round-trip and preserve the image API key.
	rules := []model.TTSPronunciationRule{{Term: "kubectl", Spoken: "KUBE-CONTROL"}}
	b, err := json.Marshal(rules)
	if err != nil {
		t.Fatalf("marshal rules: %v", err)
	}
	if err := s.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageAPIKey: "sk-test", TTSPronunciationsJSON: string(b)}); err != nil {
		t.Fatalf("UpsertUserSettings rules: %v", err)
	}
	us, _ = s.GetUserSettings(ctx, "ryan@rymcg.tech")
	if us.ImageAPIKey != "sk-test" || us.TTSPronunciationsJSON != string(b) {
		t.Fatalf("rules round-trip = %+v", us)
	}
}

func TestReorderPodsAndPodBots(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Default sort_order ascends on create (append-at-bottom).
	p1 := mustCreatePod(t, s, "p1")
	p2 := mustCreatePod(t, s, "p2")
	p3 := mustCreatePod(t, s, "p3")
	if p1.SortOrder != 1 || p2.SortOrder != 2 || p3.SortOrder != 3 {
		t.Fatalf("default pod sort_order = %d,%d,%d, want 1,2,3", p1.SortOrder, p2.SortOrder, p3.SortOrder)
	}

	// ReorderPods: p3 first, p1 second; unmentioned p2 appended at the end.
	if err := s.ReorderPods(ctx, []string{p3.ID, p1.ID}); err != nil {
		t.Fatalf("ReorderPods: %v", err)
	}
	pods, err := s.ListPods(ctx)
	if err != nil {
		t.Fatalf("ListPods: %v", err)
	}
	if len(pods) != 3 || pods[0].ID != p3.ID || pods[1].ID != p1.ID || pods[2].ID != p2.ID {
		t.Fatalf("pod order after reorder = %+v", pods)
	}

	// Unknown pod ID -> ErrNotFound.
	if err := s.ReorderPods(ctx, []string{"does-not-exist"}); err != ErrNotFound {
		t.Fatalf("ReorderPods unknown = %v, want ErrNotFound", err)
	}

	// Duplicate IDs in the request are ignored.
	if err := s.ReorderPods(ctx, []string{p2.ID, p1.ID, p2.ID}); err != nil {
		t.Fatalf("ReorderPods dup: %v", err)
	}

	// Bots default sort_order ascends within their pod.
	b1 := mustCreateBot(t, s, p1.ID, "b1")
	b2 := mustCreateBot(t, s, p1.ID, "b2")
	b3 := mustCreateBot(t, s, p2.ID, "b3")
	if b1.SortOrder != 1 || b2.SortOrder != 2 || b3.SortOrder != 1 {
		t.Fatalf("default bot sort_order = %d,%d,%d, want 1,2,1", b1.SortOrder, b2.SortOrder, b3.SortOrder)
	}

	// ReorderPodBots: b2 then b1.
	if err := s.ReorderPodBots(ctx, p1.ID, []string{b2.ID, b1.ID}); err != nil {
		t.Fatalf("ReorderPodBots: %v", err)
	}
	bots, err := s.ListBotsByPod(ctx, p1.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod: %v", err)
	}
	if len(bots) != 2 || bots[0].ID != b2.ID || bots[1].ID != b1.ID {
		t.Fatalf("bot order after reorder = %+v", bots)
	}

	// Cross-pod bot ID is rejected with a descriptive error.
	if err := s.ReorderPodBots(ctx, p1.ID, []string{b3.ID}); err == nil {
		t.Fatal("expected cross-pod bot reorder to fail")
	}

	// Missing pod -> ErrNotFound.
	if err := s.ReorderPodBots(ctx, "missing", []string{b1.ID}); err != ErrNotFound {
		t.Fatalf("ReorderPodBots missing pod = %v, want ErrNotFound", err)
	}

	// UpdatePod preserves sort_order when pod.SortOrder == 0.
	got, err := s.GetPod(ctx, p3.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	wantPodOrder := got.SortOrder
	got.DisplayName = "Renamed"
	got.SortOrder = 0
	upd, err := s.UpdatePod(ctx, got)
	if err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	if upd.SortOrder != wantPodOrder {
		t.Fatalf("UpdatePod preserved sort_order = %d, want %d", upd.SortOrder, wantPodOrder)
	}

	// UpdateBot preserves sort_order when bot.SortOrder == 0.
	gotB, err := s.GetBot(ctx, b2.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	wantBotOrder := gotB.SortOrder
	gotB.DisplayName = "Renamed Bot"
	gotB.SortOrder = 0
	updB, err := s.UpdateBot(ctx, gotB)
	if err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	if updB.SortOrder != wantBotOrder {
		t.Fatalf("UpdateBot preserved sort_order = %d, want %d", updB.SortOrder, wantBotOrder)
	}
}

func TestBotActiveScheduleCount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p := mustCreatePod(t, s, "sched")
	b := mustCreateBot(t, s, p.ID, "worker")

	got, err := s.GetBot(ctx, b.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.ActiveScheduleCount != 0 {
		t.Fatalf("initial active_schedule_count = %d, want 0", got.ActiveScheduleCount)
	}

	// Creating an enabled schedule bumps the count to 1.
	sc, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: b.ID, Kind: "once", Spec: "60", Prompt: "hi",
		NextRunAt: time.Now().Add(time.Minute), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	got, _ = s.GetBot(ctx, b.ID)
	if got.ActiveScheduleCount != 1 {
		t.Fatalf("active_schedule_count after create = %d, want 1", got.ActiveScheduleCount)
	}

	// Disabling after a one-shot run drops it back to 0.
	if err := s.UpdateScheduleAfterRun(ctx, sc.ID, time.Time{}, false); err != nil {
		t.Fatalf("UpdateScheduleAfterRun: %v", err)
	}
	got, _ = s.GetBot(ctx, b.ID)
	if got.ActiveScheduleCount != 0 {
		t.Fatalf("active_schedule_count after disable = %d, want 0", got.ActiveScheduleCount)
	}

	// Cancelling an enabled schedule also drops it back to 0.
	if _, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: b.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "cron",
		NextRunAt: time.Now().Add(time.Minute), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSchedule cron: %v", err)
	}
	got, _ = s.GetBot(ctx, b.ID)
	if got.ActiveScheduleCount != 1 {
		t.Fatalf("active_schedule_count after cron = %d, want 1", got.ActiveScheduleCount)
	}
	scs, err := s.ListSchedulesByBot(ctx, b.ID)
	if err != nil {
		t.Fatalf("ListSchedulesByBot: %v", err)
	}
	for _, x := range scs {
		if x.Enabled {
			if err := s.CancelSchedule(ctx, x.ID, b.ID); err != nil {
				t.Fatalf("CancelSchedule: %v", err)
			}
		}
	}
	got, _ = s.GetBot(ctx, b.ID)
	if got.ActiveScheduleCount != 0 {
		t.Fatalf("active_schedule_count after cancel = %d, want 0", got.ActiveScheduleCount)
	}
}

func TestArchivedBotStoreBehavior(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p := mustCreatePod(t, s, "arch")

	// CreateBot persists the archived flag.
	b, err := s.CreateBot(ctx, model.Bot{PodID: p.ID, Name: "worker", DisplayName: "Worker", Archived: true, State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot archived: %v", err)
	}
	got, err := s.GetBot(ctx, b.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if !got.Archived {
		t.Fatalf("archived bot not persisted as archived")
	}

	// An enabled schedule on an archived bot does NOT count as active.
	if _, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: b.ID, Kind: "once", Spec: "60", Prompt: "hi",
		NextRunAt: time.Now().Add(-time.Minute), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	got, _ = s.GetBot(ctx, b.ID)
	if got.ActiveScheduleCount != 0 {
		t.Fatalf("archived bot ActiveScheduleCount = %d, want 0", got.ActiveScheduleCount)
	}

	// ListDueSchedules skips schedules owned by archived bots.
	due, err := s.ListDueSchedules(ctx, time.Now())
	if err != nil {
		t.Fatalf("ListDueSchedules: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("ListDueSchedules returned %d schedules for archived bot, want 0", len(due))
	}

	// A second active bot with a due schedule still fires.
	b2 := mustCreateBot(t, s, p.ID, "active")
	if _, err := s.CreateSchedule(ctx, model.Schedule{
		BotID: b2.ID, Kind: "once", Spec: "60", Prompt: "go",
		NextRunAt: time.Now().Add(-time.Minute), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSchedule active: %v", err)
	}
	due, _ = s.ListDueSchedules(ctx, time.Now())
	if len(due) != 1 || due[0].BotID != b2.ID {
		t.Fatalf("active bot due schedule not returned: %+v", due)
	}

	// Partial ReorderPodBots (archived bot omitted) succeeds and appends it.
	if err := s.ReorderPodBots(ctx, p.ID, []string{b2.ID}); err != nil {
		t.Fatalf("ReorderPodBots with archived bot present: %v", err)
	}
	bots, err := s.ListBotsByPod(ctx, p.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod: %v", err)
	}
	if len(bots) != 2 || bots[0].ID != b2.ID || bots[1].ID != b.ID {
		t.Fatalf("bot order after partial reorder = %+v", bots)
	}

	// UpdateBot preserves archived through a full-bot round-trip.
	got.DisplayName = "Renamed"
	upd, err := s.UpdateBot(ctx, got)
	if err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	if !upd.Archived {
		t.Fatalf("UpdateBot dropped archived flag")
	}

	// DeletePod removes both active & archived bots.
	if err := s.DeletePod(ctx, p.ID); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if _, err := s.GetBot(ctx, b.ID); err != ErrNotFound {
		t.Fatalf("archived bot survived pod delete: %v", err)
	}
	if _, err := s.GetBot(ctx, b2.ID); err != ErrNotFound {
		t.Fatalf("active bot survived pod delete: %v", err)
	}
}

func TestSpeechEventsStore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	pod := mustCreatePod(t, s, "speech")
	bot := mustCreateBot(t, s, pod.ID, "speaker")

	// Append three events; IDs are assigned in insertion order (1,2,3).
	ev1, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: bot.ID, PodID: pod.ID, Text: "first", Voice: "Harper", Phase: "opening", Seq: 1})
	if err != nil {
		t.Fatalf("AppendSpeechEvent 1: %v", err)
	}
	ev2, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: bot.ID, PodID: pod.ID, Text: "second", Voice: "Harper", Phase: "followup", Seq: 2})
	if err != nil {
		t.Fatalf("AppendSpeechEvent 2: %v", err)
	}
	ev3, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: bot.ID, PodID: pod.ID, Text: "third", Voice: "Zoey", Phase: "fallback", Seq: 3})
	if err != nil {
		t.Fatalf("AppendSpeechEvent 3: %v", err)
	}
	if ev1.ID == 0 || ev2.ID == 0 || ev3.ID == 0 || !(ev1.ID < ev2.ID && ev2.ID < ev3.ID) {
		t.Fatalf("expected ascending non-zero IDs, got %d %d %d", ev1.ID, ev2.ID, ev3.ID)
	}

	// Ascending order (oldest -> newest).
	all, err := s.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if err != nil {
		t.Fatalf("ListSpeechEvents: %v", err)
	}
	if len(all) != 3 || all[0].Text != "first" || all[1].Text != "second" || all[2].Text != "third" {
		t.Fatalf("ListSpeechEvents order = %+v", all)
	}

	// limit returns the newest N in ascending order.
	recent, err := s.ListSpeechEvents(ctx, bot.ID, 0, 2)
	if err != nil || len(recent) != 2 || recent[0].Text != "second" || recent[1].Text != "third" {
		t.Fatalf("ListSpeechEvents limit = %+v, %v", recent, err)
	}

	// beforeID returns strictly older events in ascending order.
	older, err := s.ListSpeechEvents(ctx, bot.ID, ev3.ID, 10)
	if err != nil || len(older) != 2 || older[0].Text != "first" || older[1].Text != "second" {
		t.Fatalf("ListSpeechEvents beforeID = %+v, %v", older, err)
	}
	oldest, err := s.ListSpeechEvents(ctx, bot.ID, ev2.ID, 10)
	if err != nil || len(oldest) != 1 || oldest[0].Text != "first" {
		t.Fatalf("ListSpeechEvents beforeID ev2 = %+v, %v", oldest, err)
	}

	// limit <= 0 returns an empty non-nil slice.
	empty, err := s.ListSpeechEvents(ctx, bot.ID, 0, 0)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ListSpeechEvents limit 0 = %v, %v", empty, err)
	}

	// Deleting the bot cascades to speech_events.
	if err := s.DeleteBot(ctx, bot.ID); err != nil {
		t.Fatalf("DeleteBot: %v", err)
	}
	afterDelete, err := s.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if err != nil || len(afterDelete) != 0 {
		t.Fatalf("ListSpeechEvents after bot delete = %+v, %v", afterDelete, err)
	}
}

func TestSpeechEventsEncryptedSealingAndLock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed-dek", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create encrypted pod: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)
	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}

	secret := "spoken-secret-xyz"
	ev, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: bot.ID, PodID: pod.ID, Text: secret, Voice: "Harper", Phase: "opening", Seq: 1})
	if err != nil {
		t.Fatalf("AppendSpeechEvent: %v", err)
	}
	if ev.Text != secret || ev.ID == 0 {
		t.Fatalf("AppendSpeechEvent returned non-plaintext/zero id: %+v", ev)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var stored string
	if err := raw.QueryRow(`SELECT text FROM speech_events WHERE id = ?`, ev.ID).Scan(&stored); err != nil {
		t.Fatalf("raw speech_events.text: %v", err)
	}
	if !vault.IsEncryptedPodText(stored) || strings.Contains(stored, secret) {
		t.Fatalf("speech_events.text not sealed: %q", stored)
	}

	evs, err := s.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if err != nil || len(evs) != 1 || evs[0].Text != secret {
		t.Fatalf("ListSpeechEvents = %+v, %v", evs, err)
	}

	vt.LockPod(pod.ID)
	if _, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: bot.ID, PodID: pod.ID, Text: "locked"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("AppendSpeechEvent locked = %v, want ErrPodLocked", err)
	}
	if _, err := s.ListSpeechEvents(ctx, bot.ID, 0, 100); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ListSpeechEvents locked = %v, want ErrPodLocked", err)
	}
}

func TestMigrateLegacyPlaintextSpeechEvents(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	pod, err := s.CreatePod(ctx, model.Pod{Slug: "legacy-secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}

	// Insert legacy plaintext speech rows directly, bypassing the write path.
	if _, err := s.db.Exec(
		`INSERT INTO speech_events (bot_id, pod_id, text, voice, phase, seq, created_at) VALUES (?,?,?,?,?,?,?)`,
		bot.ID, pod.ID, "legacy speech", "Harper", "opening", 7, toNanos(nowUTC())); err != nil {
		t.Fatalf("insert legacy speech: %v", err)
	}

	dek, _ := vault.GenerateDEK()
	vt := vault.New()
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)

	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var stored string
	if err := raw.QueryRow(`SELECT text FROM speech_events`).Scan(&stored); err != nil {
		t.Fatalf("raw speech_events.text: %v", err)
	}
	if !vault.IsEncryptedPodText(stored) {
		t.Fatalf("speech_events.text not sealed after migrate: %q", stored)
	}

	evs, err := s.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if err != nil || len(evs) != 1 || evs[0].Text != "legacy speech" {
		t.Fatalf("ListSpeechEvents after migrate = %+v, %v", evs, err)
	}
}

func TestSpeechEventsToneRoundTripEncryptedAndSchemaMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_speech.db")

	// 1. Seed a legacy SQLite DB whose speech_events table lacks the `tone` column.
	legacyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE pods (
			id TEXT PRIMARY KEY,
			owner_user_id TEXT NOT NULL DEFAULT '',
			slug TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			sandbox_image TEXT NOT NULL DEFAULT '',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			privileged INTEGER NOT NULL DEFAULT 0,
			allow_privileged_messages INTEGER NOT NULL DEFAULT 0,
			allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
			idle_reap_seconds INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE bots (
			id TEXT PRIMARY KEY,
			pod_id TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			system_prompt TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			reasoning_effort TEXT NOT NULL DEFAULT '',
			temperature REAL NOT NULL DEFAULT 0,
			context_window INTEGER NOT NULL DEFAULT 0,
			default_cwd TEXT NOT NULL DEFAULT '',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'sleeping',
			created_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE speech_events (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			bot_id     TEXT NOT NULL,
			pod_id     TEXT NOT NULL,
			text       TEXT NOT NULL DEFAULT '',
			voice      TEXT NOT NULL DEFAULT '',
			phase      TEXT NOT NULL DEFAULT '',
			seq        INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		);`,
		`INSERT INTO pods (id, slug, display_name) VALUES ('p-leg', 'leg', 'Legacy');`,
		`INSERT INTO bots (id, pod_id, name) VALUES ('b-leg', 'p-leg', 'speaker');`,
		`INSERT INTO speech_events (bot_id, pod_id, text, voice, phase, seq, created_at) VALUES ('b-leg', 'p-leg', 'before tone column', 'Harper', 'opening', 1, 1000);`,
	} {
		if _, err := legacyDB.Exec(stmt); err != nil {
			legacyDB.Close()
			t.Fatalf("seed legacy stmt: %v", err)
		}
	}
	legacyDB.Close()

	// 2. Open via store.Open -> idempotent ALTER TABLE speech_events ADD COLUMN tone runs.
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated DB: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	// Re-running migrate() must be idempotent.
	if err := s.migrate(); err != nil {
		t.Fatalf("second migrate(): %v", err)
	}

	// Plain Pod round-trip: legacy row has Tone == "", newly appended row preserves Tone == "happy".
	if _, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{
		BotID: "b-leg",
		PodID: "p-leg",
		Text:  "Yay! <p:500> Shipped.",
		Voice: "caramel-2-female",
		Tone:  "happy",
		Phase: "followup",
		Seq:   2,
	}); err != nil {
		t.Fatalf("AppendSpeechEvent plain with tone: %v", err)
	}
	plainEvs, err := s.ListSpeechEvents(ctx, "b-leg", 0, 10)
	if err != nil || len(plainEvs) != 2 {
		t.Fatalf("ListSpeechEvents plain: %+v, err=%v", plainEvs, err)
	}
	if plainEvs[0].Tone != "" || plainEvs[0].Text != "before tone column" {
		t.Fatalf("legacy row after migration = %+v", plainEvs[0])
	}
	if plainEvs[1].Tone != "happy" || plainEvs[1].Voice != "caramel-2-female" || plainEvs[1].Text != "Yay! <p:500> Shipped." {
		t.Fatalf("new row with tone = %+v", plainEvs[1])
	}

	// 3. Encrypted Pod round-trip + MigrateEncryptedPod preservation of tone.
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	encPod, err := s.CreatePod(ctx, model.Pod{Slug: "enc-tone", DisplayName: "Enc Tone", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	vt.UnlockPodWithDEK(encPod, dek)
	s.SetKeyring(vt)
	encBot, err := s.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot encrypted: %v", err)
	}

	savedEnc, err := s.AppendSpeechEvent(ctx, model.SpeechEvent{
		BotID: encBot.ID,
		PodID: encPod.ID,
		Text:  "Secret celebration <p:500>!",
		Voice: "caramel-2-male",
		Tone:  "excited",
		Phase: "opening",
		Seq:   1,
	})
	if err != nil || savedEnc.Tone != "excited" {
		t.Fatalf("AppendSpeechEvent encrypted: %+v, err=%v", savedEnc, err)
	}

	// Also insert an unsealed legacy row with tone='thinking' and verify MigrateEncryptedPod seals text and keeps tone.
	if _, err := s.db.Exec(
		`INSERT INTO speech_events (bot_id, pod_id, text, voice, tone, phase, seq, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		encBot.ID, encPod.ID, "legacy unsealed thought", "caramel-2-female", "thinking", "followup", 2, toNanos(nowUTC()),
	); err != nil {
		t.Fatalf("insert legacy unsealed with tone: %v", err)
	}
	if err := s.MigrateEncryptedPod(ctx, encPod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}

	encEvs, err := s.ListSpeechEvents(ctx, encBot.ID, 0, 10)
	if err != nil || len(encEvs) != 2 {
		t.Fatalf("ListSpeechEvents encrypted: %+v, err=%v", encEvs, err)
	}
	if encEvs[0].Tone != "excited" || encEvs[0].Text != "Secret celebration <p:500>!" {
		t.Fatalf("encrypted event 0 = %+v", encEvs[0])
	}
	if encEvs[1].Tone != "thinking" || encEvs[1].Text != "legacy unsealed thought" {
		t.Fatalf("encrypted migrated event 1 = %+v", encEvs[1])
	}
}

func mustCreateTask(t *testing.T, s *SQLiteStore, parent model.Bot, title string) model.Bot {
	t.Helper()
	task, err := s.CreateTask(context.Background(), model.Bot{ParentBotID: parent.ID, TaskTitle: title, TaskDescription: "desc " + title})
	if err != nil {
		t.Fatalf("create task %q: %v", title, err)
	}
	return task
}

func TestTaskSchemaMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")

	// Build a legacy DB (no task columns, no task_chains table) using the
	// pre-migration bots schema.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	stmts := []string{
		`CREATE TABLE pods (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL DEFAULT '', sandbox_image TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', privileged INTEGER NOT NULL DEFAULT 0, allow_privileged_messages INTEGER NOT NULL DEFAULT 0, allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]', idle_reap_seconds INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE bots (
			id                   TEXT PRIMARY KEY,
			pod_id               TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
			name                 TEXT NOT NULL,
			display_name         TEXT NOT NULL DEFAULT '',
			description          TEXT NOT NULL DEFAULT '',
			system_prompt        TEXT NOT NULL DEFAULT '',
			model                TEXT NOT NULL DEFAULT '',
			reasoning_effort     TEXT NOT NULL DEFAULT '',
			temperature          REAL NOT NULL DEFAULT 0,
			context_window       INTEGER NOT NULL DEFAULT 0,
			default_cwd          TEXT NOT NULL DEFAULT '',
			env_json             TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state                TEXT NOT NULL DEFAULT 'sleeping',
			created_at           INTEGER NOT NULL DEFAULT 0,
			UNIQUE(pod_id, name)
		)`,
		`INSERT INTO pods (id, slug) VALUES ('pod-1', 'legacy')`,
		`INSERT INTO bots (id, pod_id, name) VALUES ('bot-1', 'pod-1', 'ops')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("legacy exec: %v", err)
		}
	}
	_ = db.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded DB: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	got, err := s.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot after migration: %v", err)
	}
	if got.Kind != model.BotKindBot || got.IsTask() {
		t.Fatalf("migrated bot kind = %q", got.Kind)
	}

	// The new columns are writable: a task can be created and task_chains used.
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: "bot-1", TaskTitle: "migrated task"})
	if err != nil {
		t.Fatalf("CreateTask after migration: %v", err)
	}
	if task.Name != "ops--t1" || task.TaskSeq != 1 {
		t.Fatalf("migrated task = %+v", task)
	}
	if task.TaskDescriptionManual {
		t.Fatalf("migrated task_description_manual should default false: %+v", task)
	}
	if err := s.RecordTaskChain(ctx, "chain-1", task.ID, "pod-1"); err != nil {
		t.Fatalf("RecordTaskChain after migration: %v", err)
	}
	byChain, err := s.LookupTaskByChain(ctx, "chain-1")
	if err != nil || byChain.ID != task.ID {
		t.Fatalf("LookupTaskByChain = %+v, %v", byChain, err)
	}

	// task_origin / task_reported_to_parent default cleanly after migration.
	if got.TaskOrigin != "" || got.TaskReportedToParent {
		t.Fatalf("migrated bot origin/reported defaults wrong: %+v", got)
	}
	if err := s.MarkTaskReportedToParent(ctx, task.ID); err != nil {
		t.Fatalf("MarkTaskReportedToParent after migration: %v", err)
	}
	reported, err := s.GetBot(ctx, task.ID)
	if err != nil || !reported.TaskReportedToParent {
		t.Fatalf("task not reported after MarkTaskReportedToParent: %+v, %v", reported, err)
	}
}

func TestTaskOriginReportedToParentPersistence(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "origins")
	parent := mustCreateBot(t, s, pod.ID, "worker")

	// Bot-origin task persists task_origin=bot and the reported flag.
	botTask, err := s.CreateTask(ctx, model.Bot{
		ParentBotID: parent.ID, TaskTitle: "bot task",
		TaskOrigin: model.TaskOriginBot, TaskReportedToParent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotBot, err := s.GetBot(ctx, botTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotBot.IsBotStartedTask() {
		t.Fatalf("bot task origin = %q, want %q", gotBot.TaskOrigin, model.TaskOriginBot)
	}
	if !gotBot.TaskReportedToParent {
		t.Fatalf("bot task reported flag not persisted")
	}

	// Empty/legacy origin is treated as user-origin (never auto-wakes).
	userTask := mustCreateTask(t, s, parent, "user task")
	if userTask.TaskOrigin != "" || userTask.IsBotStartedTask() {
		t.Fatalf("user task origin should be empty/user-origin: %+v", userTask)
	}
	if err := s.MarkTaskReportedToParent(ctx, userTask.ID); err != nil {
		t.Fatal(err)
	}
	gotUser, err := s.GetBot(ctx, userTask.ID)
	if err != nil || !gotUser.TaskReportedToParent {
		t.Fatalf("MarkTaskReportedToParent did not persist: %+v, %v", gotUser, err)
	}

	// RestoreTask round-trips both fields plus task_mode (including bot-origin open_ended).
	restored, err := s.RestoreTask(ctx, model.Bot{
		ParentBotID: parent.ID, TaskTitle: "restored", TaskSeq: 99,
		TaskOrigin: model.TaskOriginBot, TaskMode: model.TaskModeOpenEnded, TaskReportedToParent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotRestored, err := s.GetBot(ctx, restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotRestored.IsBotStartedTask() || !gotRestored.TaskReportedToParent || gotRestored.TaskMode != model.TaskModeOpenEnded {
		t.Fatalf("restored task origin/mode/reported not preserved: %+v", gotRestored)
	}
}

func TestTaskModeMigrationFromLegacyRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-modes.db")

	// Build a DB with pre-task_mode bots schema containing a real bot and three
	// legacy tasks (bot-origin, user-origin, empty-origin).
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	stmts := []string{
		`CREATE TABLE pods (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL DEFAULT '', sandbox_image TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', privileged INTEGER NOT NULL DEFAULT 0, allow_privileged_messages INTEGER NOT NULL DEFAULT 0, allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]', idle_reap_seconds INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE bots (
			id                   TEXT PRIMARY KEY,
			pod_id               TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
			name                 TEXT NOT NULL,
			display_name         TEXT NOT NULL DEFAULT '',
			description          TEXT NOT NULL DEFAULT '',
			system_prompt        TEXT NOT NULL DEFAULT '',
			model                TEXT NOT NULL DEFAULT '',
			reasoning_effort     TEXT NOT NULL DEFAULT '',
			temperature          REAL NOT NULL DEFAULT 0,
			context_window       INTEGER NOT NULL DEFAULT 0,
			default_cwd          TEXT NOT NULL DEFAULT '',
			env_json             TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state                TEXT NOT NULL DEFAULT 'sleeping',
			kind                 TEXT NOT NULL DEFAULT 'bot',
			parent_bot_id        TEXT NOT NULL DEFAULT '',
			task_title           TEXT NOT NULL DEFAULT '',
			task_status          TEXT NOT NULL DEFAULT '',
			task_seq             INTEGER NOT NULL DEFAULT 0,
			task_origin          TEXT NOT NULL DEFAULT '',
			next_task_seq        INTEGER NOT NULL DEFAULT 0,
			created_at           INTEGER NOT NULL DEFAULT 0,
			UNIQUE(pod_id, name)
		)`,
		`INSERT INTO pods (id, slug) VALUES ('pod-1', 'p1')`,
		`INSERT INTO bots (id, pod_id, name, kind, next_task_seq) VALUES ('bot-1', 'pod-1', 'ops', 'bot', 3)`,
		`INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_status, task_seq, task_origin) VALUES ('t-bot', 'pod-1', 'ops--t1', 'task', 'bot-1', 'open', 1, 'bot')`,
		`INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_status, task_seq, task_origin) VALUES ('t-user', 'pod-1', 'ops--t2', 'task', 'bot-1', 'open', 2, 'user')`,
		`INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_status, task_seq, task_origin) VALUES ('t-empty', 'pod-1', 'ops--t3', 'task', 'bot-1', 'open', 3, '')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("legacy exec: %v", err)
		}
	}
	_ = db.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded DB: %v", err)
	}
	ctx := context.Background()

	parent, err := s.GetBot(ctx, "bot-1")
	if err != nil || parent.TaskMode != "" {
		t.Fatalf("real bot should have empty task_mode, got %+v (err=%v)", parent, err)
	}
	if parent.DisableAutoTasks {
		t.Fatalf("migrated real bot should default DisableAutoTasks=false (ON), got %+v", parent)
	}
	parent.DisableAutoTasks = true
	if _, err := s.UpdateBot(ctx, parent); err != nil {
		t.Fatalf("UpdateBot disable_auto_tasks=true: %v", err)
	}
	reloaded, err := s.GetBot(ctx, "bot-1")
	if err != nil || !reloaded.DisableAutoTasks {
		t.Fatalf("DisableAutoTasks=true did not persist: %+v (err=%v)", reloaded, err)
	}
	reloaded.DisableAutoTasks = false
	if _, err := s.UpdateBot(ctx, reloaded); err != nil {
		t.Fatalf("UpdateBot disable_auto_tasks=false: %v", err)
	}
	reloaded2, err := s.GetBot(ctx, "bot-1")
	if err != nil || reloaded2.DisableAutoTasks {
		t.Fatalf("DisableAutoTasks=false did not persist: %+v (err=%v)", reloaded2, err)
	}
	botTask, err := s.GetBot(ctx, "t-bot")
	if err != nil || botTask.TaskMode != model.TaskModeOneOff || !botTask.IsOneOffTask() {
		t.Fatalf("bot-origin task should migrate to one_off, got %+v (err=%v)", botTask, err)
	}
	userTask, err := s.GetBot(ctx, "t-user")
	if err != nil || userTask.TaskMode != model.TaskModeOpenEnded || !userTask.IsOpenEndedTask() {
		t.Fatalf("user-origin task should migrate to open_ended, got %+v (err=%v)", userTask, err)
	}
	emptyTask, err := s.GetBot(ctx, "t-empty")
	if err != nil || emptyTask.TaskMode != model.TaskModeOpenEnded || !emptyTask.IsOpenEndedTask() {
		t.Fatalf("empty-origin task should migrate to open_ended, got %+v (err=%v)", emptyTask, err)
	}

	// Create an explicit bot-origin open_ended task, then reopen DB to verify
	// migration backfill is idempotent and does not overwrite explicit modes.
	botOpen, err := s.CreateTask(ctx, model.Bot{
		ParentBotID: parent.ID,
		TaskTitle:   "Build app",
		TaskOrigin:  model.TaskOriginBot,
		TaskMode:    model.TaskModeOpenEnded,
	})
	if err != nil {
		t.Fatalf("CreateTask bot open_ended: %v", err)
	}
	_ = s.Close()

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen DB: %v", err)
	}
	defer s2.Close()
	gotOpen, err := s2.GetBot(ctx, botOpen.ID)
	if err != nil || gotOpen.TaskMode != model.TaskModeOpenEnded || !gotOpen.IsBotStartedTask() {
		t.Fatalf("explicit bot open_ended task lost mode across reopen: %+v (err=%v)", gotOpen, err)
	}
}

func TestTaskNamingAndSlugTruncation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "tasks")
	parent := mustCreateBot(t, s, pod.ID, "worker")

	t1 := mustCreateTask(t, s, parent, "first")
	if t1.Name != "worker--t1" || t1.TaskSeq != 1 || !t1.IsTask() || t1.TaskStatus != model.TaskStatusOpen {
		t.Fatalf("task1 = %+v", t1)
	}
	t2 := mustCreateTask(t, s, parent, "second")
	if t2.Name != "worker--t2" || t2.TaskSeq != 2 {
		t.Fatalf("task2 = %+v", t2)
	}

	// Long parent names truncate to <=63 chars and remain slug-safe, with a
	// stable hash disambiguating distinct long parents sharing a prefix.
	longA := mustCreateBot(t, s, pod.ID, strings.Repeat("a", 62))
	longB := mustCreateBot(t, s, pod.ID, strings.Repeat("a", 61)+"b")
	la := mustCreateTask(t, s, longA, "x")
	lb := mustCreateTask(t, s, longB, "x")
	for _, name := range []string{la.Name, lb.Name} {
		if len(name) > 63 {
			t.Fatalf("task name %q exceeds 63 chars", name)
		}
		if err := validateSlugOrName(name, "task name"); err != nil {
			t.Fatalf("task name %q not slug-safe: %v", name, err)
		}
	}
	if la.Name == lb.Name {
		t.Fatalf("distinct long parents collided on task name %q", la.Name)
	}
	// ListTasksByParent returns only the parent's tasks in seq order.
	list, err := s.ListTasksByParent(ctx, parent.ID)
	if err != nil || len(list) != 2 || list[0].Name != "worker--t1" || list[1].Name != "worker--t2" {
		t.Fatalf("ListTasksByParent = %+v, %v", list, err)
	}
	// ListTasksByPod returns every task across parents.
	all, err := s.ListTasksByPod(ctx, pod.ID)
	if err != nil || len(all) != 4 {
		t.Fatalf("ListTasksByPod len = %d, %v", len(all), err)
	}
}

func TestTaskSeqMonotonicAndConcurrency(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "seq")
	parent := mustCreateBot(t, s, pod.ID, "worker")

	t1 := mustCreateTask(t, s, parent, "one")
	t2 := mustCreateTask(t, s, parent, "two")
	if _, err := s.CloseTask(ctx, t2.ID, "done"); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	// Deleting the highest closed task must not free its seq.
	if err := s.DeleteBot(ctx, t2.ID); err != nil {
		t.Fatalf("DeleteBot: %v", err)
	}
	t3 := mustCreateTask(t, s, parent, "three")
	if t3.TaskSeq != 3 || t3.Name != "worker--t3" {
		t.Fatalf("seq reused after delete: task3 = %+v", t3)
	}
	_ = t1

	const n = 30
	var wg sync.WaitGroup
	seqs := make(chan int, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "conc"})
			if err != nil {
				errs <- err
				return
			}
			seqs <- task.TaskSeq
		}()
	}
	wg.Wait()
	close(seqs)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent create: %v", err)
	}
	seen := map[int]bool{}
	for seq := range seqs {
		if seen[seq] {
			t.Fatalf("duplicate task seq %d", seq)
		}
		seen[seq] = true
	}
	if len(seen) != n {
		t.Fatalf("expected %d unique seqs, got %d", n, len(seen))
	}
}

func TestTaskQueryAudits(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "audit")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	other := mustCreateBot(t, s, pod.ID, "other")
	task := mustCreateTask(t, s, parent, "do thing")

	bots, err := s.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(bots) != 2 {
		t.Fatalf("ListBotsByPod = %+v, %v (want 2 real bots, no task)", bots, err)
	}
	all, err := s.ListAllBots(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListAllBots = %+v, %v (want 2 real bots, no task)", all, err)
	}
	// Task internal names are not resolvable as a bot by name.
	if _, err := s.GetBotByPodAndName(ctx, pod.ID, task.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBotByPodAndName(task) = %v, want ErrNotFound", err)
	}
	// botNameExists includes tasks: a regular bot cannot steal a task name.
	if _, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: task.Name}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected task-name collision on CreateBot, got %v", err)
	}
	// ReorderPodBots ignores tasks.
	if err := s.ReorderPodBots(ctx, pod.ID, []string{other.ID, parent.ID}); err != nil {
		t.Fatalf("ReorderPodBots: %v", err)
	}
	gt, err := s.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetBot task: %v", err)
	}
	if gt.SortOrder != 0 {
		t.Fatalf("task was reordered: sort_order = %d", gt.SortOrder)
	}
}

func TestTaskParentCascades(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "cascade")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	openTask := mustCreateTask(t, s, parent, "open one")
	closedTask := mustCreateTask(t, s, parent, "closed one")
	if _, err := s.CloseTask(ctx, closedTask.ID, "done"); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}

	// Normal rename cascades names, preserving statuses.
	parent.Name = "renamed"
	if _, err := s.UpdateBot(ctx, parent); err != nil {
		t.Fatalf("rename parent: %v", err)
	}
	ot, _ := s.GetBot(ctx, openTask.ID)
	ct, _ := s.GetBot(ctx, closedTask.ID)
	if ot.Name != "renamed--t1" || ct.Name != "renamed--t2" {
		t.Fatalf("rename cascade names = %q, %q", ot.Name, ct.Name)
	}
	if ot.TaskStatus != model.TaskStatusOpen || ct.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("rename changed statuses: %q %q", ot.TaskStatus, ct.TaskStatus)
	}

	// Archive parent cascades archived flag + names, preserving statuses.
	parent, _ = s.GetBot(ctx, parent.ID)
	parent.Archived = true
	parent.Name = "renamed-archived-abc123"
	if _, err := s.UpdateBot(ctx, parent); err != nil {
		t.Fatalf("archive parent: %v", err)
	}
	ot, _ = s.GetBot(ctx, openTask.ID)
	ct, _ = s.GetBot(ctx, closedTask.ID)
	if !ot.Archived || !ct.Archived {
		t.Fatalf("archive did not cascade archived flag: %+v %+v", ot, ct)
	}
	if ot.Name != "renamed-archived-abc123--t1" {
		t.Fatalf("archive cascade name = %q", ot.Name)
	}
	if ot.TaskStatus != model.TaskStatusOpen || ct.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("archive changed statuses: %q %q", ot.TaskStatus, ct.TaskStatus)
	}

	// Unarchive parent restores names + archived=0, preserving statuses.
	parent, _ = s.GetBot(ctx, parent.ID)
	parent.Archived = false
	parent.Name = "renamed"
	if _, err := s.UpdateBot(ctx, parent); err != nil {
		t.Fatalf("unarchive parent: %v", err)
	}
	ot, _ = s.GetBot(ctx, openTask.ID)
	ct, _ = s.GetBot(ctx, closedTask.ID)
	if ot.Archived || ct.Archived {
		t.Fatalf("unarchive did not clear archived: %+v %+v", ot, ct)
	}
	if ot.Name != "renamed--t1" || ct.Name != "renamed--t2" {
		t.Fatalf("unarchive cascade names = %q, %q", ot.Name, ct.Name)
	}
	if ot.TaskStatus != model.TaskStatusOpen || ct.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("unarchive changed statuses: %q %q", ot.TaskStatus, ct.TaskStatus)
	}

	// Attach dependent data to a child, then delete the parent.
	appendMsg(t, s, openTask.ID, pod.ID, "task message")
	_ = s.SaveCachedMemory(ctx, openTask.ID, "task memory")
	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: openTask.ID, Kind: "once", NextRunAt: time.Now(), Enabled: true}); err != nil {
		t.Fatalf("create task schedule: %v", err)
	}
	if err := s.RecordTaskChain(ctx, "chain-1", openTask.ID, pod.ID); err != nil {
		t.Fatalf("RecordTaskChain: %v", err)
	}

	if err := s.DeleteBot(ctx, parent.ID); err != nil {
		t.Fatalf("DeleteBot parent: %v", err)
	}
	if _, err := s.GetBot(ctx, openTask.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open task survived parent delete: %v", err)
	}
	if _, err := s.GetBot(ctx, closedTask.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("closed task survived parent delete: %v", err)
	}
	if _, err := s.LookupTaskByChain(ctx, "chain-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("task chain survived cascade: %v", err)
	}
	if mem, _ := s.GetCachedMemory(ctx, openTask.ID); mem != "" {
		t.Fatalf("task cached memory not cleared: %q", mem)
	}
}

func TestTaskChainsCRUDAndDeleteCascade(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "chains")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	task := mustCreateTask(t, s, parent, "t")

	if err := s.RecordTaskChain(ctx, "chain-a", task.ID, pod.ID); err != nil {
		t.Fatalf("RecordTaskChain a: %v", err)
	}
	if err := s.RecordTaskChain(ctx, "chain-b", task.ID, pod.ID); err != nil {
		t.Fatalf("RecordTaskChain b: %v", err)
	}
	got, err := s.LookupTaskByChain(ctx, "chain-a")
	if err != nil || got.ID != task.ID {
		t.Fatalf("LookupTaskByChain = %+v, %v", got, err)
	}
	if _, err := s.LookupTaskByChain(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LookupTaskByChain(missing) = %v, want ErrNotFound", err)
	}
	chains, err := s.ListTaskChainsByPod(ctx, pod.ID)
	if err != nil || len(chains) != 2 {
		t.Fatalf("ListTaskChainsByPod = %+v, %v", chains, err)
	}
	// Deleting the task cascades its chains.
	if err := s.DeleteBot(ctx, task.ID); err != nil {
		t.Fatalf("DeleteBot task: %v", err)
	}
	if _, err := s.LookupTaskByChain(ctx, "chain-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("chain survived task delete: %v", err)
	}
}

func TestCancelSchedulesByBot(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "cancel")
	bot := mustCreateBot(t, s, pod.ID, "worker")
	now := time.Now().UTC()

	s1, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", Prompt: "a", NextRunAt: now.Add(-time.Minute), Enabled: true})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "b", NextRunAt: now.Add(time.Hour), Enabled: true})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}
	disabled, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", Prompt: "c", NextRunAt: now.Add(-time.Minute), Enabled: false})
	if err != nil {
		t.Fatalf("create disabled: %v", err)
	}

	cancelled, err := s.CancelSchedulesByBot(ctx, bot.ID)
	if err != nil || len(cancelled) != 2 {
		t.Fatalf("CancelSchedulesByBot = %+v, %v", cancelled, err)
	}
	if _, err := s.GetSchedule(ctx, s1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("s1 survived cancel: %v", err)
	}
	if _, err := s.GetSchedule(ctx, s2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("s2 survived cancel: %v", err)
	}
	if _, err := s.GetSchedule(ctx, disabled.ID); err != nil {
		t.Fatalf("disabled schedule wrongly removed: %v", err)
	}
	got, _ := s.GetBot(ctx, bot.ID)
	if got.ActiveScheduleCount != 0 {
		t.Fatalf("ActiveScheduleCount after cancel = %d, want 0", got.ActiveScheduleCount)
	}
}

func TestTaskReadsParentCachedMemory(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "mem")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	task := mustCreateTask(t, s, parent, "t")
	if err := s.SaveCachedMemory(ctx, parent.ID, "parent memory"); err != nil {
		t.Fatalf("SaveCachedMemory: %v", err)
	}
	mem, err := s.GetCachedMemory(ctx, task.ID)
	if err != nil || mem != "parent memory" {
		t.Fatalf("task parent memory = %q, %v", mem, err)
	}

	// Encrypted pod: task reads parent's decrypted memory; locked pod fails closed.
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s2.Close()
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	epod, err := s2.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create encrypted pod: %v", err)
	}
	vt.UnlockPodWithDEK(epod, dek)
	s2.SetKeyring(vt)
	eparent := mustCreateBot(t, s2, epod.ID, "agent")
	etask := mustCreateTask(t, s2, eparent, "t")
	if err := s2.SaveCachedMemory(ctx, eparent.ID, "secret memory"); err != nil {
		t.Fatalf("SaveCachedMemory encrypted: %v", err)
	}
	mem, err = s2.GetCachedMemory(ctx, etask.ID)
	if err != nil || mem != "secret memory" {
		t.Fatalf("encrypted task parent memory = %q, %v", mem, err)
	}
	vt.LockPod(epod.ID)
	if _, err := s2.GetCachedMemory(ctx, etask.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked parent memory = %v, want ErrPodLocked", err)
	}
}

func TestSearchBotHistoryRangeAndText(t *testing.T) {
	run := func(t *testing.T, name string, setup func(*testing.T) (*SQLiteStore, model.Pod, model.Bot)) {
		t.Run(name, func(t *testing.T) {
			s, pod, bot := setup(t)
			ctx := context.Background()
			for i := 1; i <= 5; i++ {
				appendMsg(t, s, bot.ID, pod.ID, fmt.Sprintf("message %d", i))
			}
			rng, err := s.SearchBotHistory(ctx, bot.ID, 2, 4, 100, "")
			if err != nil || len(rng) != 3 || rng[0].Seq != 2 || rng[2].Seq != 4 {
				t.Fatalf("range = %+v, %v", rng, err)
			}
			hits, err := s.SearchBotHistory(ctx, bot.ID, 0, 0, 100, "MESSAGE 3")
			if err != nil || len(hits) != 1 || hits[0].Seq != 3 {
				t.Fatalf("text hits = %+v, %v", hits, err)
			}
			lim, err := s.SearchBotHistory(ctx, bot.ID, 0, 0, 2, "")
			if err != nil || len(lim) != 2 || lim[0].Seq != 1 || lim[1].Seq != 2 {
				t.Fatalf("limit = %+v, %v", lim, err)
			}
		})
	}
	run(t, "plain", func(t *testing.T) (*SQLiteStore, model.Pod, model.Bot) {
		s := newTestStore(t)
		pod := mustCreatePod(t, s, "hist")
		bot := mustCreateBot(t, s, pod.ID, "worker")
		return s, pod, bot
	})
	run(t, "encrypted_unlocked", func(t *testing.T) (*SQLiteStore, model.Pod, model.Bot) {
		s, err := Open(filepath.Join(t.TempDir(), "ratchet.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		ctx := context.Background()
		vt := vault.New()
		dek, _ := vault.GenerateDEK()
		pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
		if err != nil {
			t.Fatalf("create encrypted pod: %v", err)
		}
		vt.UnlockPodWithDEK(pod, dek)
		s.SetKeyring(vt)
		bot := mustCreateBot(t, s, pod.ID, "agent")
		return s, pod, bot
	})
}

func TestTaskEncryptionDistinctScopesAndLock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create encrypted pod: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)
	parent := mustCreateBot(t, s, pod.ID, "agent")

	// Identical plaintext across all four fields proves distinct AAD scopes.
	secret := "same-secret-xyz"
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: secret, TaskDescription: secret})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := s.CloseTask(ctx, task.ID, secret); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	if _, err := s.SetTaskContextSnapshot(ctx, task.ID, secret); err != nil {
		t.Fatalf("SetTaskContextSnapshot: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var title, desc, result, snapshot string
	if err := raw.QueryRow(`SELECT task_title, task_description, task_result, task_context_snapshot FROM bots WHERE id = ?`, task.ID).Scan(&title, &desc, &result, &snapshot); err != nil {
		t.Fatalf("raw task fields: %v", err)
	}
	for name, v := range map[string]string{"title": title, "desc": desc, "result": result, "snapshot": snapshot} {
		if !vault.IsEncryptedPodText(v) {
			t.Fatalf("task %s not encrypted: %q", name, v)
		}
		if strings.Contains(v, secret) {
			t.Fatalf("task %s leaks plaintext: %q", name, v)
		}
	}
	vals := []string{title, desc, result, snapshot}
	for i := 0; i < len(vals); i++ {
		for j := i + 1; j < len(vals); j++ {
			if vals[i] == vals[j] {
				t.Fatalf("task field AAD scopes not distinct: %d == %d", i, j)
			}
		}
	}

	// Unlocked reads return exact plaintext.
	got, err := s.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.TaskTitle != secret || got.TaskDescription != secret || got.TaskResult != secret || got.TaskContextSnapshot != secret {
		t.Fatalf("unlocked task = %+v", got)
	}
	// TaskContextSnapshot must never serialize to JSON.
	js, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(js), "task_context_snapshot") {
		t.Fatalf("task_context_snapshot leaked into JSON: %s", js)
	}

	// Locked reads fail closed (empty fields, no plaintext).
	vt.LockPod(pod.ID)
	lb, err := s.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatalf("locked GetBot task: %v", err)
	}
	if lb.TaskTitle != "" || lb.TaskDescription != "" || lb.TaskResult != "" || lb.TaskContextSnapshot != "" {
		t.Fatalf("locked task leaked plaintext: %+v", lb)
	}
	// Non-empty locked writes fail closed.
	if _, err := s.UpdateTaskMetadata(ctx, task.ID, "new", true, "d", true); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked UpdateTaskMetadata = %v, want ErrPodLocked", err)
	}
	if _, err := s.UpdateTaskTitle(ctx, task.ID, "new", true); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked UpdateTaskTitle = %v, want ErrPodLocked", err)
	}
	if _, err := s.CloseTask(ctx, task.ID, "r"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked CloseTask = %v, want ErrPodLocked", err)
	}
	if _, err := s.SetTaskContextSnapshot(ctx, task.ID, "s"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked SetTaskContextSnapshot = %v, want ErrPodLocked", err)
	}
	// CreateTask with a secret title while locked also fails closed.
	if _, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "locked secret"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked CreateTask = %v, want ErrPodLocked", err)
	}
}

func TestMigrateLegacyPlaintextTaskFields(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	pod, err := s.CreatePod(ctx, model.Pod{Slug: "legacy-secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
	parent, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}
	// Insert a legacy plaintext task row directly, bypassing the write path.
	if _, err := s.db.Exec(
		`INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_title, task_description, task_status, task_seq, task_result, task_context_snapshot, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		"task-1", pod.ID, "agent--t1", model.BotKindTask, parent.ID,
		"legacy title", "legacy desc", model.TaskStatusOpen, 1, "legacy result", "legacy snapshot", toNanos(nowUTC()),
	); err != nil {
		t.Fatalf("insert legacy task: %v", err)
	}

	dek, _ := vault.GenerateDEK()
	vt := vault.New()
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)
	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var title, desc, result, snapshot string
	if err := raw.QueryRow(`SELECT task_title, task_description, task_result, task_context_snapshot FROM bots WHERE id = ?`, "task-1").Scan(&title, &desc, &result, &snapshot); err != nil {
		t.Fatalf("raw migrated task: %v", err)
	}
	for name, v := range map[string]string{"title": title, "desc": desc, "result": result, "snapshot": snapshot} {
		if !vault.IsEncryptedPodText(v) {
			t.Fatalf("task %s not encrypted after migrate: %q", name, v)
		}
	}
	got, err := s.GetBot(ctx, "task-1")
	if err != nil {
		t.Fatalf("GetBot migrated task: %v", err)
	}
	if got.TaskTitle != "legacy title" || got.TaskDescription != "legacy desc" || got.TaskResult != "legacy result" || got.TaskContextSnapshot != "legacy snapshot" {
		t.Fatalf("migrated task mismatch: %+v", got)
	}
}

func TestSearchBotHistoryFilterThenCap(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "histcap")
	bot := mustCreateBot(t, s, pod.ID, "worker")
	for i := 1; i <= 7; i++ {
		appendMsg(t, s, bot.ID, pod.ID, fmt.Sprintf("message %d", i))
	}
	appendMsg(t, s, bot.ID, pod.ID, "a needle in a haystack")
	appendMsg(t, s, bot.ID, pod.ID, "message 9")
	appendMsg(t, s, bot.ID, pod.ID, "message 10")

	// The only match sits at seq 8, beyond the first `limit`=3 rows of the
	// [1,10] seq range; filter-then-cap must still return it.
	hits, err := s.SearchBotHistory(ctx, bot.ID, 1, 10, 3, "needle")
	if err != nil || len(hits) != 1 || hits[0].Seq != 8 {
		t.Fatalf("filter-then-cap = %+v, %v (want seq 8)", hits, err)
	}
}

func TestRecordTaskChainIdempotent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "chains")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	task := mustCreateTask(t, s, parent, "t")

	if err := s.RecordTaskChain(ctx, "chain-dup", task.ID, pod.ID); err != nil {
		t.Fatalf("RecordTaskChain first: %v", err)
	}
	// A second record of the same chain_id is a no-op, not a UNIQUE error.
	if err := s.RecordTaskChain(ctx, "chain-dup", task.ID, pod.ID); err != nil {
		t.Fatalf("RecordTaskChain second: %v", err)
	}
	chains, err := s.ListTaskChainsByPod(ctx, pod.ID)
	if err != nil || len(chains) != 1 {
		t.Fatalf("ListTaskChainsByPod = %+v, %v (want 1 row)", chains, err)
	}
}

func TestUpdateBotRenameRollbackOnTaskCollision(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "rollback")
	parent := mustCreateBot(t, s, pod.ID, "oldparent")
	task := mustCreateTask(t, s, parent, "t")
	if task.Name != "oldparent--t1" {
		t.Fatalf("task name = %q", task.Name)
	}
	// Occupy the child's target internal name so the cascade collides.
	mustCreateBot(t, s, pod.ID, "newparent--t1")

	parent.Name = "newparent"
	if _, err := s.UpdateBot(ctx, parent); err == nil {
		t.Fatal("expected rename to fail on task name collision")
	}
	// The parent rename must have rolled back atomically.
	got, err := s.GetBot(ctx, parent.ID)
	if err != nil || got.Name != "oldparent" {
		t.Fatalf("parent rename not rolled back: %+v, %v", got, err)
	}
	gt, err := s.GetBot(ctx, task.ID)
	if err != nil || gt.Name != "oldparent--t1" {
		t.Fatalf("child name not rolled back: %+v, %v", gt, err)
	}
}

func TestUpdateBotRejectsTask(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "reject")
	parent := mustCreateBot(t, s, pod.ID, "worker")
	task := mustCreateTask(t, s, parent, "t")

	task.DisplayName = "corrupted"
	if _, err := s.UpdateBot(ctx, task); err == nil {
		t.Fatal("expected UpdateBot to reject a task row")
	} else if !strings.Contains(err.Error(), "UpdateTaskMetadata") {
		t.Fatalf("error should point at the task updaters: %v", err)
	}
	got, err := s.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetBot task: %v", err)
	}
	if got.Name != "worker--t1" || got.TaskStatus != model.TaskStatusOpen || got.DisplayName != "" {
		t.Fatalf("task corrupted via UpdateBot: %+v", got)
	}
}

func TestMigrateLegacyMessagesAddsToolErrorResolutionColumns(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-messages.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE pods (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL DEFAULT '', sandbox_image TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', privileged INTEGER NOT NULL DEFAULT 0, allow_privileged_messages INTEGER NOT NULL DEFAULT 0, allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]', idle_reap_seconds INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE bots (id TEXT PRIMARY KEY, pod_id TEXT NOT NULL, name TEXT NOT NULL, display_name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', system_prompt TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '', temperature REAL NOT NULL DEFAULT 0, context_window INTEGER NOT NULL DEFAULT 0, default_cwd TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', active_checkpoint_id TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'sleeping', created_at INTEGER NOT NULL DEFAULT 0, UNIQUE(pod_id, name))`,
		`CREATE TABLE messages (seq INTEGER PRIMARY KEY AUTOINCREMENT, bot_id TEXT NOT NULL, pod_id TEXT NOT NULL, role TEXT NOT NULL DEFAULT '', event_type TEXT NOT NULL DEFAULT '', sender TEXT NOT NULL DEFAULT '', sender_pod_id TEXT, chain_id TEXT NOT NULL DEFAULT '', hop_count INTEGER NOT NULL DEFAULT 0, content TEXT NOT NULL DEFAULT '', reasoning_content TEXT NOT NULL DEFAULT '', tool_calls_json TEXT NOT NULL DEFAULT '[]', tool_call_id TEXT NOT NULL DEFAULT '', blob_id TEXT NOT NULL DEFAULT '', token_estimate INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO pods (id, slug, created_at) VALUES ('pod-leg', 'leg', 1)`,
		`INSERT INTO bots (id, pod_id, name, created_at) VALUES ('bot-leg', 'pod-leg', 'worker', 1)`,
		`INSERT INTO messages (bot_id, pod_id, role, event_type, content, tool_call_id, created_at) VALUES ('bot-leg', 'pod-leg', 'tool', 'tool_result', 'exit_code: 1` + "\n" + `missing pkg', 'call_legacy_1', 2)`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("seed legacy schema: %v", err)
		}
	}
	raw.Close()

	// Open twice to verify idempotent ALTER TABLE migration.
	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	s1.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	msgs, err := s.ListMessages(ctx, "bot-leg", 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ListMessages = %+v, %v", msgs, err)
	}
	if msgs[0].ToolErrorResolved || msgs[0].ToolErrorResolution != "" {
		t.Fatalf("expected default unresolved state on migrated row, got %+v", msgs[0])
	}
}

func TestEncryptedPodToolErrorResolutionAADLockedAndMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "enc-resolution.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	pod, err := s.CreatePod(ctx, model.Pod{Slug: "enc-res", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	dek, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK: %v", err)
	}
	vt := vault.New()
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)

	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// Use the same plaintext string to verify distinct AAD scopes produce ciphertext
	// bound strictly to "messages.tool_error_resolution" (cannot open under "messages.content").
	secret := "error: sensitive path /workspace/secrets/api.token missing"
	msg, err := s.AppendMessage(ctx, model.Message{
		BotID:               bot.ID,
		PodID:               pod.ID,
		Role:                "tool",
		EventType:           model.EventToolResult,
		Content:             secret,
		ToolCallID:          "call_enc_1",
		ToolErrorResolved:   true,
		ToolErrorResolution: secret,
	})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()

	var rawResolved int
	var rawContent, rawResolution string
	if err := raw.QueryRow(`SELECT tool_error_resolved, content, tool_error_resolution FROM messages WHERE seq = ?`, msg.Seq).Scan(&rawResolved, &rawContent, &rawResolution); err != nil {
		t.Fatalf("raw query: %v", err)
	}
	if rawResolved != 1 {
		t.Fatalf("raw tool_error_resolved = %d, want 1", rawResolved)
	}
	if !vault.IsEncryptedPodText(rawResolution) || strings.Contains(rawResolution, "sensitive") {
		t.Fatalf("tool_error_resolution not sealed at rest: %q", rawResolution)
	}
	if _, err := vault.OpenPodText(dek, pod.ID, "messages.content", rawResolution); err == nil {
		t.Fatal("tool_error_resolution opened under messages.content AAD scope; scopes must be distinct")
	}
	if gotPlain, err := vault.OpenPodText(dek, pod.ID, messageToolErrorResolutionScope, rawResolution); err != nil || gotPlain != secret {
		t.Fatalf("OpenPodText(%s) = %q, %v", messageToolErrorResolutionScope, gotPlain, err)
	}

	// Unlocked ListMessages decrypts cleanly.
	unlockedMsgs, err := s.ListMessages(ctx, bot.ID, 0, 10)
	if err != nil || len(unlockedMsgs) != 1 {
		t.Fatalf("unlocked ListMessages = %+v, %v", unlockedMsgs, err)
	}
	if !unlockedMsgs[0].ToolErrorResolved || unlockedMsgs[0].ToolErrorResolution != secret {
		t.Fatalf("unlocked message = %+v", unlockedMsgs[0])
	}

	// Also insert a legacy unmigrated plaintext row directly into SQLite to verify
	// locked-pod fail-closed redaction AND MigrateEncryptedPod sealing.
	res, err := s.db.Exec(
		`INSERT INTO messages (bot_id, pod_id, role, event_type, content, tool_call_id, tool_error_resolved, tool_error_resolution, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		bot.ID, pod.ID, "tool", model.EventToolResult, "error: legacy failure", "call_legacy_enc", 1, "legacy plaintext resolution", toNanos(nowUTC()),
	)
	if err != nil {
		t.Fatalf("insert legacy plaintext message: %v", err)
	}
	legacySeq, _ := res.LastInsertId()

	// Lock the pod: normal reads return ErrPodLocked, and locked-safe row
	// scans fail closed to empty resolution text while keeping ToolErrorResolved=true.
	vt.LockPod(pod.ID)
	if _, err := s.ListMessages(ctx, bot.ID, 0, 10); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked ListMessages = %v, want ErrPodLocked", err)
	}
	redacted, err := s.listMessagesRedactedWhenLocked(ctx, bot.ID)
	if err != nil || len(redacted) != 2 {
		t.Fatalf("listMessagesRedactedWhenLocked = %+v, %v", redacted, err)
	}
	for _, rm := range redacted {
		if !rm.ToolErrorResolved {
			t.Fatalf("locked scan lost ToolErrorResolved boolean flag on seq %d: %+v", rm.Seq, rm)
		}
		if rm.ToolErrorResolution != "" || rm.Content != "" {
			t.Fatalf("locked scan leaked text on seq %d: %+v", rm.Seq, rm)
		}
	}

	// Unlock and run MigrateEncryptedPod: legacy plaintext tool_error_resolution is sealed.
	vt.UnlockPodWithDEK(pod, dek)
	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}
	var migratedRes string
	if err := raw.QueryRow(`SELECT tool_error_resolution FROM messages WHERE seq = ?`, legacySeq).Scan(&migratedRes); err != nil {
		t.Fatalf("raw query migrated row: %v", err)
	}
	if !vault.IsEncryptedPodText(migratedRes) || strings.Contains(migratedRes, "legacy") {
		t.Fatalf("legacy tool_error_resolution not encrypted after MigrateEncryptedPod: %q", migratedRes)
	}
	if gotPlain, err := vault.OpenPodText(dek, pod.ID, messageToolErrorResolutionScope, migratedRes); err != nil || gotPlain != "legacy plaintext resolution" {
		t.Fatalf("migrated OpenPodText = %q, %v", gotPlain, err)
	}
	afterMigrate, err := s.ListMessages(ctx, bot.ID, 0, 10)
	if err != nil || len(afterMigrate) != 2 {
		t.Fatalf("ListMessages after migrate = %+v, %v", afterMigrate, err)
	}
	if !afterMigrate[1].ToolErrorResolved || afterMigrate[1].ToolErrorResolution != "legacy plaintext resolution" {
		t.Fatalf("decrypted legacy row after migrate = %+v", afterMigrate[1])
	}
}

func TestListProcessingMailboxEventsAndEncryptedLockedHandling(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	vt := vault.New()
	s.SetKeyring(vt)

	// 1. Plaintext Pod + bot.
	plainPod := mustCreatePod(t, s, "plain-rec")
	plainBot := mustCreateBot(t, s, plainPod.ID, "coder")

	// 2. Encrypted Pod + bot (unlocked initially so we can enqueue & claim).
	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(0x50 + i)
	}
	encPod, err := s.CreatePod(ctx, model.Pod{
		ID:              "pod-enc-proc",
		Slug:            "enc-rec",
		DisplayName:     "Encrypted Recovery",
		Encrypted:       true,
		AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	vt.UnlockPodWithDEK(encPod, dek)
	encBot := mustCreateBot(t, s, encPod.ID, "secbot")

	base := time.Now().UTC().Add(-10 * time.Minute)
	// Enqueue processing, pending, and admitting events on plainBot.
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-plain-proc",
		BotID:     plainBot.ID,
		PodID:     plainPod.ID,
		RequestID: "webhook:wh-plain:req-1",
		EventType: model.EventUserMessage,
		Payload:   json.RawMessage(`{"content":"plain-secret-1","already_appended":true}`),
		ChainID:   "chain-plain",
		HopCount:  1,
		CreatedAt: base.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("enqueue plain 1: %v", err)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-plain-pending",
		BotID:     plainBot.ID,
		PodID:     plainPod.ID,
		EventType: model.EventUserMessage,
		Payload:   json.RawMessage(`{"content":"plain-pending"}`),
		CreatedAt: base.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("enqueue plain 2: %v", err)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-plain-admitting",
		BotID:     plainBot.ID,
		PodID:     plainPod.ID,
		RequestID: "webhook:wh-plain:admitting-1",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"content":"plain-admitting"}`),
		Status:    model.MailboxAdmitting,
		CreatedAt: base.Add(30 * time.Second),
	}); err != nil {
		t.Fatalf("enqueue plain admitting: %v", err)
	}
	claimedPlain, err := s.ClaimNextMailbox(ctx, plainBot.ID)
	if err != nil || claimedPlain == nil || claimedPlain.ID != "mb-plain-proc" {
		t.Fatalf("ClaimNextMailbox plain = %+v, %v", claimedPlain, err)
	}

	// Enqueue two events on encBot: first claimed -> processing, second marked done.
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-enc-proc",
		BotID:     encBot.ID,
		PodID:     encPod.ID,
		RequestID: "enc-req-proc-1",
		EventType: model.EventBotMessage,
		Payload:   json.RawMessage(`{"content":"top-secret-encrypted-payload","already_appended":false}`),
		ChainID:   "chain-enc",
		HopCount:  2,
		CreatedAt: base.Add(3 * time.Minute),
	}); err != nil {
		t.Fatalf("enqueue enc 1: %v", err)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-enc-done",
		BotID:     encBot.ID,
		PodID:     encPod.ID,
		EventType: model.EventUserMessage,
		Payload:   json.RawMessage(`{"content":"already-done"}`),
		Status:    model.MailboxDone,
		CreatedAt: base.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("enqueue enc 2: %v", err)
	}
	claimedEnc, err := s.ClaimNextMailbox(ctx, encBot.ID)
	if err != nil || claimedEnc == nil || claimedEnc.ID != "mb-enc-proc" {
		t.Fatalf("ClaimNextMailbox enc = %+v, %v", claimedEnc, err)
	}

	// While unlocked: ListProcessingMailboxEvents returns ONLY the processing rows
	// (never admitting, pending, or done) in FIFO order with RequestID + decrypted payloads.
	allUnlocked, err := s.ListProcessingMailboxEvents(ctx)
	if err != nil {
		t.Fatalf("ListProcessingMailboxEvents unlocked: %v", err)
	}
	if len(allUnlocked) != 2 || allUnlocked[0].ID != "mb-plain-proc" || allUnlocked[1].ID != "mb-enc-proc" {
		t.Fatalf("unexpected unlocked processing events: %+v", allUnlocked)
	}
	if allUnlocked[0].RequestID != "webhook:wh-plain:req-1" || allUnlocked[1].RequestID != "enc-req-proc-1" {
		t.Fatalf("expected RequestID scanned on processing events, got %q and %q", allUnlocked[0].RequestID, allUnlocked[1].RequestID)
	}
	if !strings.Contains(string(allUnlocked[1].Payload), "top-secret-encrypted-payload") {
		t.Fatalf("expected decrypted payload when unlocked, got %s", allUnlocked[1].Payload)
	}

	byPlain, err := s.ListProcessingMailboxEventsByPod(ctx, plainPod.ID)
	if err != nil || len(byPlain) != 1 || byPlain[0].ID != "mb-plain-proc" || byPlain[0].RequestID != "webhook:wh-plain:req-1" {
		t.Fatalf("ListProcessingMailboxEventsByPod plain = %+v, %v", byPlain, err)
	}

	// Lock the encrypted Pod: neither global startup listing nor per-pod listing
	// may error or leak ciphertext.
	vt.LockPod(encPod.ID)
	allWhileLocked, err := s.ListProcessingMailboxEvents(ctx)
	if err != nil {
		t.Fatalf("ListProcessingMailboxEvents while encrypted pod locked must not fail: %v", err)
	}
	if len(allWhileLocked) != 2 {
		t.Fatalf("expected 2 processing events while locked, got %d: %+v", len(allWhileLocked), allWhileLocked)
	}
	if !strings.Contains(string(allWhileLocked[0].Payload), "plain-secret-1") {
		t.Fatalf("plain pod payload lost while other pod locked: %s", allWhileLocked[0].Payload)
	}
	if string(allWhileLocked[1].Payload) != "{}" || strings.Contains(string(allWhileLocked[1].Payload), "enc:v1:") || strings.Contains(string(allWhileLocked[1].Payload), "top-secret") {
		t.Fatalf("locked encrypted pod payload must fail closed to {}, got %s", allWhileLocked[1].Payload)
	}
	if allWhileLocked[1].BotID != encBot.ID || allWhileLocked[1].PodID != encPod.ID || allWhileLocked[1].RequestID != "enc-req-proc-1" || allWhileLocked[1].ChainID != "chain-enc" || allWhileLocked[1].HopCount != 2 {
		t.Fatalf("locked encrypted pod metadata should stay intact: %+v", allWhileLocked[1])
	}

	byEncLocked, err := s.ListProcessingMailboxEventsByPod(ctx, encPod.ID)
	if err != nil || len(byEncLocked) != 1 || string(byEncLocked[0].Payload) != "{}" || byEncLocked[0].RequestID != "enc-req-proc-1" {
		t.Fatalf("ListProcessingMailboxEventsByPod locked = %+v, %v", byEncLocked, err)
	}

	// Unlock again: ListProcessingMailboxEventsByPod decrypts the payload cleanly.
	vt.UnlockPodWithDEK(encPod, dek)
	byEncUnlocked, err := s.ListProcessingMailboxEventsByPod(ctx, encPod.ID)
	if err != nil || len(byEncUnlocked) != 1 || !strings.Contains(string(byEncUnlocked[0].Payload), "top-secret-encrypted-payload") || byEncUnlocked[0].RequestID != "enc-req-proc-1" {
		t.Fatalf("ListProcessingMailboxEventsByPod unlocked = %+v, %v", byEncUnlocked, err)
	}
}

func TestMigrateLegacyMailboxAddsRequestIDAndPartialUniqueIndex(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-mailbox.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE pods (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL DEFAULT '', sandbox_image TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', privileged INTEGER NOT NULL DEFAULT 0, allow_privileged_messages INTEGER NOT NULL DEFAULT 0, allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]', idle_reap_seconds INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0);`,
		`CREATE TABLE bots (id TEXT PRIMARY KEY, pod_id TEXT NOT NULL, name TEXT NOT NULL, display_name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', system_prompt TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '', temperature REAL NOT NULL DEFAULT 0, context_window INTEGER NOT NULL DEFAULT 0, default_cwd TEXT NOT NULL DEFAULT '', env_json TEXT NOT NULL DEFAULT '{}', disabled_skills_json TEXT NOT NULL DEFAULT '[]', active_checkpoint_id TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'sleeping', created_at INTEGER NOT NULL DEFAULT 0, UNIQUE(pod_id, name));`,
		`CREATE TABLE mailbox_events (
			id            TEXT PRIMARY KEY,
			bot_id        TEXT NOT NULL,
			pod_id        TEXT NOT NULL,
			sender_pod_id TEXT,
			event_type    TEXT NOT NULL DEFAULT '',
			payload_json  TEXT NOT NULL DEFAULT '{}',
			chain_id      TEXT NOT NULL DEFAULT '',
			hop_count     INTEGER NOT NULL DEFAULT 0,
			status        TEXT NOT NULL DEFAULT 'pending',
			created_at    INTEGER NOT NULL DEFAULT 0
		);`,
		`INSERT INTO pods (id, slug, created_at) VALUES ('pod-leg', 'legacy', 1);`,
		`INSERT INTO bots (id, pod_id, name, created_at) VALUES ('bot-leg', 'pod-leg', 'ops', 1);`,
		// Multiple legacy rows for the same bot with no request_id column must migrate
		// to request_id = '' without tripping the partial unique index.
		`INSERT INTO mailbox_events (id, bot_id, pod_id, event_type, payload_json, status, created_at) VALUES ('ev-1', 'bot-leg', 'pod-leg', 'webhook_event', '{"n":1}', 'done', 1);`,
		`INSERT INTO mailbox_events (id, bot_id, pod_id, event_type, payload_json, status, created_at) VALUES ('ev-2', 'bot-leg', 'pod-leg', 'webhook_event', '{"n":2}', 'pending', 2);`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("seed legacy mailbox schema: %v", err)
		}
	}
	raw.Close()

	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1 legacy mailbox db: %v", err)
	}
	s1.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 2 legacy mailbox db: %v", err)
	}
	defer s.Close()

	var idxSQL string
	if err := s.db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_mailbox_bot_request_id'`,
	).Scan(&idxSQL); err != nil {
		t.Fatalf("idx_mailbox_bot_request_id missing after migrate: %v", err)
	}
	if !strings.Contains(strings.ToLower(idxSQL), "unique") || !strings.Contains(idxSQL, "WHERE request_id != ''") {
		t.Fatalf("unexpected idx_mailbox_bot_request_id definition: %s", idxSQL)
	}

	ctx := context.Background()
	claimed, err := s.ClaimNextMailbox(ctx, "bot-leg")
	if err != nil || claimed == nil || claimed.ID != "ev-2" || claimed.RequestID != "" {
		t.Fatalf("ClaimNextMailbox legacy row = %+v, %v", claimed, err)
	}

	first, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     "bot-leg",
		PodID:     "pod-leg",
		RequestID: "webhook:wh-1:deliv-1",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"migrated":true}`),
	})
	if err != nil {
		t.Fatalf("EnqueueMailbox first after migrate: %v", err)
	}
	if first.Deduplicated || first.RequestID != "webhook:wh-1:deliv-1" {
		t.Fatalf("unexpected first event: %+v", first)
	}
	dup, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     "bot-leg",
		PodID:     "pod-leg",
		RequestID: "webhook:wh-1:deliv-1",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"migrated":"duplicate"}`),
	})
	if err != nil {
		t.Fatalf("EnqueueMailbox duplicate after migrate: %v", err)
	}
	if !dup.Deduplicated || dup.ID != first.ID || string(dup.Payload) != `{"migrated":true}` {
		t.Fatalf("unexpected duplicate event: %+v (want ID=%s)", dup, first.ID)
	}
}

func TestMailboxIdempotentRequestIDAndConcurrency(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "idempotent")
	botA := mustCreateBot(t, s, pod.ID, "alpha")
	botB := mustCreateBot(t, s, pod.ID, "beta")

	countForBot := func(botID string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM mailbox_events WHERE bot_id = ?`, botID).Scan(&n); err != nil {
			t.Fatalf("count mailbox_events: %v", err)
		}
		return n
	}

	// 1. Duplicate (bot_id, request_id) returns the existing event (even after status transitions).
	ev1, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     botA.ID,
		PodID:     pod.ID,
		RequestID: "webhook:wh-1:deliv-abc",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"seq":1}`),
		ChainID:   "chain-orig",
	})
	if err != nil {
		t.Fatalf("enqueue ev1: %v", err)
	}
	if ev1.Deduplicated || ev1.ID == "" || ev1.RequestID != "webhook:wh-1:deliv-abc" {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}

	ev1Dup, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     botA.ID,
		PodID:     pod.ID,
		RequestID: "  webhook:wh-1:deliv-abc  ",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"seq":2}`),
		ChainID:   "chain-retry",
	})
	if err != nil {
		t.Fatalf("enqueue ev1Dup: %v", err)
	}
	if !ev1Dup.Deduplicated || ev1Dup.ID != ev1.ID || ev1Dup.ChainID != "chain-orig" || string(ev1Dup.Payload) != `{"seq":1}` {
		t.Fatalf("ev1Dup = %+v, want existing ev1 (%+v)", ev1Dup, ev1)
	}
	if got := countForBot(botA.ID); got != 1 {
		t.Fatalf("botA row count = %d, want 1", got)
	}

	// Claim and complete ev1; verify ClaimNextMailbox scanned RequestID and post-done retry still deduplicates.
	claimed, err := s.ClaimNextMailbox(ctx, botA.ID)
	if err != nil || claimed == nil || claimed.RequestID != "webhook:wh-1:deliv-abc" {
		t.Fatalf("ClaimNextMailbox = %+v, %v", claimed, err)
	}
	if err := s.UpdateMailboxStatus(ctx, ev1.ID, model.MailboxDone); err != nil {
		t.Fatalf("UpdateMailboxStatus done: %v", err)
	}
	ev1AfterDone, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        ev1.ID, // even replaying the identical ID + RequestID returns existing cleanly
		BotID:     botA.ID,
		PodID:     pod.ID,
		RequestID: "webhook:wh-1:deliv-abc",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"seq":3}`),
	})
	if err != nil {
		t.Fatalf("enqueue after done: %v", err)
	}
	if !ev1AfterDone.Deduplicated || ev1AfterDone.ID != ev1.ID || ev1AfterDone.Status != model.MailboxDone {
		t.Fatalf("ev1AfterDone = %+v", ev1AfterDone)
	}
	if got := countForBot(botA.ID); got != 1 {
		t.Fatalf("botA row count after done retry = %d, want 1", got)
	}

	// 2. Same request_id on a DIFFERENT bot inserts a distinct row.
	evOtherBot, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     botB.ID,
		PodID:     pod.ID,
		RequestID: "webhook:wh-1:deliv-abc",
		EventType: model.EventWebhook,
		Payload:   json.RawMessage(`{"bot":"beta"}`),
	})
	if err != nil {
		t.Fatalf("enqueue botB same request_id: %v", err)
	}
	if evOtherBot.Deduplicated || evOtherBot.ID == ev1.ID {
		t.Fatalf("expected distinct row for botB, got %+v (botA=%s)", evOtherBot, ev1.ID)
	}
	drainedB, err := s.DrainPendingMailbox(ctx, botB.ID)
	if err != nil || len(drainedB) != 1 || drainedB[0].RequestID != "webhook:wh-1:deliv-abc" {
		t.Fatalf("DrainPendingMailbox botB = %+v, %v", drainedB, err)
	}

	// 3. Empty (or whitespace-only) request_id allows unlimited events for the same bot.
	for i := 0; i < 5; i++ {
		reqID := ""
		if i%2 == 1 {
			reqID = "   "
		}
		evEmpty, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID:     botA.ID,
			PodID:     pod.ID,
			RequestID: reqID,
			EventType: model.EventUserMessage,
			Payload:   json.RawMessage(fmt.Sprintf(`{"empty":%d}`, i)),
		})
		if err != nil {
			t.Fatalf("enqueue empty request_id %d: %v", i, err)
		}
		if evEmpty.Deduplicated || evEmpty.RequestID != "" {
			t.Fatalf("unexpected empty request_id event %d: %+v", i, evEmpty)
		}
	}
	if got := countForBot(botA.ID); got != 1+5 {
		t.Fatalf("botA row count after 5 empty-request_id events = %d, want 6", got)
	}
	_, _ = s.DrainPendingMailbox(ctx, botA.ID)

	// 4. ListPausedMailbox also scans RequestID cleanly.
	pausedEv, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     botA.ID,
		PodID:     pod.ID,
		RequestID: "paused-req-1",
		EventType: model.EventBotMessage,
		Status:    model.MailboxPausedHopLimit,
		HopCount:  12,
	})
	if err != nil || pausedEv.Deduplicated {
		t.Fatalf("enqueue paused: %+v, %v", pausedEv, err)
	}
	pausedList, err := s.ListPausedMailbox(ctx, botA.ID)
	if err != nil || len(pausedList) != 1 || pausedList[0].RequestID != "paused-req-1" {
		t.Fatalf("ListPausedMailbox = %+v, %v", pausedList, err)
	}

	// 5. Encrypted Pod deduplication returns decrypted plaintext payload with Deduplicated=true.
	vt := vault.New()
	s.SetKeyring(vt)
	encPod, err := s.CreatePod(ctx, model.Pod{Slug: "enc-dedup", Encrypted: true, AutoLockSeconds: 3600})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}
	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(i + 7)
	}
	vt.UnlockPodWithDEK(encPod, dek)
	encBot := mustCreateBot(t, s, encPod.ID, "vaultbot")
	encFirst, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     encBot.ID,
		PodID:     encPod.ID,
		RequestID: "enc-req-1",
		EventType: model.EventTimer,
		Payload:   json.RawMessage(`{"secret":"top-secret-payload"}`),
	})
	if err != nil || encFirst.Deduplicated {
		t.Fatalf("encFirst = %+v, %v", encFirst, err)
	}
	encDup, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     encBot.ID,
		PodID:     encPod.ID,
		RequestID: "enc-req-1",
		EventType: model.EventTimer,
		Payload:   json.RawMessage(`{"secret":"other"}`),
	})
	if err != nil {
		t.Fatalf("encDup err: %v", err)
	}
	if !encDup.Deduplicated || encDup.ID != encFirst.ID || string(encDup.Payload) != `{"secret":"top-secret-payload"}` {
		t.Fatalf("encDup = %+v", encDup)
	}
	if got := countForBot(encBot.ID); got != 1 {
		t.Fatalf("encBot row count = %d, want 1", got)
	}

	// 6. Concurrent goroutines calling EnqueueMailbox with the same (bot_id, request_id)
	// produce exactly 1 row and zero errors under -race.
	botRace := mustCreateBot(t, s, pod.ID, "racer")
	const workers = 32
	start := make(chan struct{})
	results := make([]model.MailboxEvent, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = s.EnqueueMailbox(ctx, model.MailboxEvent{
				BotID:     botRace.ID,
				PodID:     pod.ID,
				RequestID: "webhook:wh-race:deliv-concurrent-1",
				EventType: model.EventWebhook,
				Payload:   json.RawMessage(fmt.Sprintf(`{"worker":%d}`, i)),
			})
		}()
	}
	close(start)
	wg.Wait()

	insertedCount := 0
	dedupCount := 0
	winnerID := ""
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d EnqueueMailbox error: %v", i, errs[i])
		}
		if results[i].ID == "" {
			t.Fatalf("worker %d returned empty ID", i)
		}
		if winnerID == "" {
			winnerID = results[i].ID
		} else if results[i].ID != winnerID {
			t.Fatalf("worker %d returned ID %q, want %q", i, results[i].ID, winnerID)
		}
		if results[i].Deduplicated {
			dedupCount++
		} else {
			insertedCount++
		}
	}
	if insertedCount != 1 || dedupCount != workers-1 {
		t.Fatalf("concurrent admission counts: inserted=%d deduplicated=%d (want 1 and %d)", insertedCount, dedupCount, workers-1)
	}
	if got := countForBot(botRace.ID); got != 1 {
		t.Fatalf("botRace row count = %d, want 1", got)
	}
}

func TestDeleteAdmittingMailboxRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "admitting-cleanup.db")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	pod := mustCreatePod(t, s, "admit-pod")
	bot := mustCreateBot(t, s, pod.ID, "worker")

	// 1. DeleteAdmittingMailboxEvent deletes ONLY status='admitting' rows and never
	// deletes pending, processing, paused_hop_limit, or done rows.
	admit1, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-rollback-1",
		EventType: model.EventWebhook,
		Status:    model.MailboxAdmitting,
		Payload:   json.RawMessage(`{"attempt":1}`),
	})
	if err != nil || admit1.Deduplicated {
		t.Fatalf("enqueue admit1: %+v, %v", admit1, err)
	}
	if err := s.DeleteAdmittingMailboxEvent(ctx, admit1.ID); err != nil {
		t.Fatalf("DeleteAdmittingMailboxEvent: %v", err)
	}
	// Re-admitting the exact same request_id now inserts a fresh row (Deduplicated == false).
	readmit1, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-rollback-1",
		EventType: model.EventWebhook,
		Status:    model.MailboxPending,
		Payload:   json.RawMessage(`{"attempt":2}`),
	})
	if err != nil || readmit1.Deduplicated || readmit1.ID == admit1.ID {
		t.Fatalf("expected fresh re-admission after DeleteAdmittingMailboxEvent, got %+v, %v", readmit1, err)
	}
	// Calling DeleteAdmittingMailboxEvent on a 'pending' row is a no-op.
	if err := s.DeleteAdmittingMailboxEvent(ctx, readmit1.ID); err != nil {
		t.Fatalf("DeleteAdmittingMailboxEvent on pending: %v", err)
	}

	// 2. Seed 'admitting' alongside 'pending' (readmit1), 'processing', and 'done',
	// reopen the store, and verify that this keeps all, and DeleteAbandonedAdmissions
	// removes ONLY 'admitting' while the others remain.
	procEv, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-processing",
		EventType: model.EventWebhook,
		Status:    model.MailboxProcessing,
	})
	if err != nil {
		t.Fatalf("enqueue procEv: %v", err)
	}
	doneEv, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-done",
		EventType: model.EventWebhook,
		Status:    model.MailboxDone,
	})
	if err != nil {
		t.Fatalf("enqueue doneEv: %v", err)
	}
	crashedAdmit, err := s.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-crashed-admit",
		EventType: model.EventWebhook,
		Status:    model.MailboxAdmitting,
	})
	if err != nil {
		t.Fatalf("enqueue crashedAdmit: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if n := countRows(t, reopened, `SELECT count(*) FROM mailbox_events WHERE id = ? AND status = ?`, crashedAdmit.ID, model.MailboxAdmitting); n != 1 {
		t.Fatal("Open removed an 'admitting' row: a running server may be admitting it")
	}
	if n, err := reopened.DeleteAbandonedAdmissions(ctx); n != 1 || err != nil {
		t.Fatalf("DeleteAbandonedAdmissions: %d, %v", n, err)
	}

	rows, err := reopened.db.Query(`SELECT id, request_id, status FROM mailbox_events WHERE bot_id = ? ORDER BY created_at ASC`, bot.ID)
	if err != nil {
		t.Fatalf("query mailbox_events: %v", err)
	}
	gotByID := map[string]string{}
	for rows.Next() {
		var id, reqID, st string
		if err := rows.Scan(&id, &reqID, &st); err != nil {
			rows.Close()
			t.Fatalf("scan row: %v", err)
		}
		gotByID[id] = reqID + ":" + st
	}
	rows.Close()

	if _, exists := gotByID[crashedAdmit.ID]; exists {
		t.Fatalf("expected crashed admitting row %q to be deleted, got %v", crashedAdmit.ID, gotByID)
	}
	if gotByID[readmit1.ID] != "req-rollback-1:"+model.MailboxPending ||
		gotByID[procEv.ID] != "req-processing:"+model.MailboxProcessing ||
		gotByID[doneEv.ID] != "req-done:"+model.MailboxDone {
		t.Fatalf("unexpected preserved rows: %v", gotByID)
	}

	// 'req-done' remains deduplicated, while 'req-crashed-admit' can be freshly admitted.
	dupDone, err := reopened.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-done",
		EventType: model.EventWebhook,
	})
	if err != nil || !dupDone.Deduplicated || dupDone.ID != doneEv.ID {
		t.Fatalf("expected req-done to remain deduplicated, got %+v, %v", dupDone, err)
	}
	recovered, err := reopened.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "req-crashed-admit",
		EventType: model.EventWebhook,
	})
	if err != nil || recovered.Deduplicated || recovered.ID == crashedAdmit.ID {
		t.Fatalf("expected req-crashed-admit to re-admit cleanly after startup rollback, got %+v, %v", recovered, err)
	}
}

// A Pod from before owners and members gets its creator as both.
func TestOpenBackfillsPodOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pod := mustCreatePod(t, s, "p")
	if _, err := s.db.Exec(`UPDATE pods SET owner_user_id = '', created_by = 'admin'; DELETE FROM pod_members`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := countRows(t, s, `SELECT count(*) FROM pods WHERE owner_user_id = 'admin'`); n != 1 {
		t.Error("the Pod has no owner")
	}
	if n := countRows(t, s, `SELECT count(*) FROM pod_members WHERE pod_id = ? AND user_id = 'admin' AND role = 'owner'`, pod.ID); n != 1 {
		t.Error("the owner is not a member")
	}
}
