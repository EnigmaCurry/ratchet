package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const taskTestUser = "ryan@rymcg.tech"

type taskTestEnv struct {
	srv *server.Server
	st  *store.SQLiteStore
	fa  *fakeActor
	hub *fakeHub
	sb  *fakeSandbox
	cfg config.Config
}

func newTaskTestEnv(t *testing.T) *taskTestEnv {
	t.Helper()
	return newTaskTestEnvWithStore(t, nil)
}

// newTaskTestEnvWithStore builds a taskTestEnv whose server talks to
// wrap(st) instead of st directly (nil wrap = st), letting a test interpose on
// individual store calls.
func newTaskTestEnvWithStore(t *testing.T, wrap func(*store.SQLiteStore) model.Store) *taskTestEnv {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	var deps model.Store = st
	if wrap != nil {
		deps = wrap(st)
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           deps,
		Sandbox:         sb,
		Actor:           fa,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	return &taskTestEnv{srv: srv, st: st, fa: fa, hub: hub, sb: sb, cfg: cfg}
}

func (e *taskTestEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body == "" {
		rd = strings.NewReader("")
	} else {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Forwarded-User", taskTestUser)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *taskTestEnv) makePod(t *testing.T, slug string) model.Pod {
	t.Helper()
	p, err := e.st.CreatePod(context.Background(), model.Pod{Slug: slug, DisplayName: slug})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return p
}

func (e *taskTestEnv) makeBot(t *testing.T, pod model.Pod, name string) model.Bot {
	t.Helper()
	b, err := e.st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: name, DisplayName: name, State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	return b
}

func (e *taskTestEnv) makeTask(t *testing.T, parent model.Bot, title string) model.Bot {
	t.Helper()
	task, err := e.st.CreateTask(context.Background(), model.Bot{
		ParentBotID:     parent.ID,
		TaskTitle:       title,
		TaskTitleManual: title != "",
		TaskDescription: "desc " + title,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return task
}

func hasEvent(evs []model.SSEEvent, typ, botID string) bool {
	for _, ev := range evs {
		if ev.Type == typ && ev.BotID == botID {
			return true
		}
	}
	return false
}

func TestTaskHTTPEndpointsLifecycle(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks")
	parent := e.makeBot(t, pod, "ops")

	// POST /api/bots/{botID}/tasks -> 201 with task JSON.
	rec := e.do(t, http.MethodPost, "/api/bots/"+parent.ID+"/tasks", `{"title":"Ship it","description":"do the thing","prompt":"please ship"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", rec.Code, rec.Body.String())
	}
	var task model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	if task.Kind != model.BotKindTask || task.ParentBotID != parent.ID || task.TaskTitle != "Ship it" || !task.TaskTitleManual {
		t.Fatalf("unexpected task: %+v", task)
	}
	if task.TaskMode != model.TaskModeOpenEnded {
		t.Fatalf("user-created task_mode = %q, want %q", task.TaskMode, model.TaskModeOpenEnded)
	}
	if task.TaskSeq != 1 {
		t.Fatalf("task_seq = %d, want 1", task.TaskSeq)
	}

	// GET /api/bots/{botID}/tasks lists the child.
	rec = e.do(t, http.MethodGet, "/api/bots/"+parent.ID+"/tasks", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list tasks = %d: %s", rec.Code, rec.Body.String())
	}
	var tasks []model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &tasks); err != nil {
		t.Fatalf("decode tasks: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ID != task.ID {
		t.Fatalf("unexpected task list: %+v", tasks)
	}

	// GET tasks on a task -> 400.
	rec = e.do(t, http.MethodGet, "/api/bots/"+task.ID+"/tasks", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("list tasks on task = %d, want 400", rec.Code)
	}

	// POST close on a non-task -> 400.
	rec = e.do(t, http.MethodPost, "/api/bots/"+parent.ID+"/close", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("close non-task = %d, want 400", rec.Code)
	}

	// POST close on the task -> 200 closed.
	rec = e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/close", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("close task = %d: %s", rec.Code, rec.Body.String())
	}
	var closed model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &closed)
	if closed.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("task not closed: %+v", closed)
	}

	// POST reopen on a non-task -> 400.
	rec = e.do(t, http.MethodPost, "/api/bots/"+parent.ID+"/reopen", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reopen non-task = %d, want 400", rec.Code)
	}

	// Reopen -> 200 open.
	rec = e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/reopen", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reopen task = %d: %s", rec.Code, rec.Body.String())
	}
	var reopened model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &reopened)
	if reopened.TaskStatus != model.TaskStatusOpen {
		t.Fatalf("task not reopened: %+v", reopened)
	}
}

func TestDisableAutoTasksSettingsAPIAndManualTaskCreation(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "autotasks")

	// POST /api/pods/{podID}/bots defaults disable_auto_tasks to false (ON).
	rec := e.do(t, http.MethodPost, "/api/pods/"+pod.ID+"/bots", `{"name":"builder","display_name":"Builder"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d: %s", rec.Code, rec.Body.String())
	}
	var bot model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &bot); err != nil {
		t.Fatal(err)
	}
	if bot.DisableAutoTasks {
		t.Fatalf("new bot should default disable_auto_tasks=false: %+v", bot)
	}

	// PUT /api/bots/{id} turns disable_auto_tasks ON (automatic tasks OFF).
	rec = e.do(t, http.MethodPut, "/api/bots/"+bot.ID, `{"name":"builder","disable_auto_tasks":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put disable_auto_tasks=true = %d: %s", rec.Code, rec.Body.String())
	}
	var updated model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if !updated.DisableAutoTasks {
		t.Fatalf("PUT did not return disable_auto_tasks=true: %+v", updated)
	}

	// Partial PUT omitting disable_auto_tasks preserves true.
	rec = e.do(t, http.MethodPut, "/api/bots/"+bot.ID, `{"name":"builder","description":"updated desc"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial put = %d: %s", rec.Code, rec.Body.String())
	}
	var partial model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &partial)
	if !partial.DisableAutoTasks || partial.Description != "updated desc" {
		t.Fatalf("partial PUT clobbered disable_auto_tasks: %+v", partial)
	}

	// Manual task creation via POST /api/bots/{id}/tasks still succeeds!
	rec = e.do(t, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", `{"title":"Manual job","description":"user created"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("manual create task with disable_auto_tasks=true = %d: %s", rec.Code, rec.Body.String())
	}
	var task model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &task)
	if task.Kind != model.BotKindTask || task.TaskMode != model.TaskModeOpenEnded {
		t.Fatalf("unexpected manual task: %+v", task)
	}

	// PUT disable_auto_tasks=false re-enables automatic tasks.
	// Raw JSON response AND bot_updated SSE payload must explicitly include
	// "disable_auto_tasks":false (no omitempty) so live tabs clear stale true.
	sseBefore := len(e.hub.events())
	rec = e.do(t, http.MethodPut, "/api/bots/"+bot.ID, `{"name":"builder","disable_auto_tasks":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put disable_auto_tasks=false = %d: %s", rec.Code, rec.Body.String())
	}
	var rawResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawResp); err != nil {
		t.Fatal(err)
	}
	if v, ok := rawResp["disable_auto_tasks"]; !ok || v != false {
		t.Fatalf("PUT response must explicitly serialize disable_auto_tasks=false, got ok=%v val=%v body=%s", ok, v, rec.Body.String())
	}
	var sawFalseSSE bool
	for _, ev := range e.hub.events()[sseBefore:] {
		if ev.Type != "bot_updated" || ev.BotID != bot.ID {
			continue
		}
		bJSON, _ := json.Marshal(ev.Payload)
		var rawEv map[string]any
		_ = json.Unmarshal(bJSON, &rawEv)
		if v, ok := rawEv["disable_auto_tasks"]; ok && v == false {
			sawFalseSSE = true
		}
	}
	if !sawFalseSSE {
		t.Fatalf("bot_updated SSE payload must explicitly serialize disable_auto_tasks=false")
	}
	var reenabled model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &reenabled)
	if reenabled.DisableAutoTasks {
		t.Fatalf("PUT did not clear disable_auto_tasks: %+v", reenabled)
	}
}

func TestTaskHTTPCloseWithOptions(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "closeopts")
	parent := e.makeBot(t, pod, "ops")
	task := e.makeTask(t, parent, "Report me")

	// Empty body closes silently (NotifyParent=false) for backward compatibility.
	rec := e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/close", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("close empty body = %d: %s", rec.Code, rec.Body.String())
	}
	var closed model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &closed)
	if closed.TaskStatus != model.TaskStatusClosed || closed.TaskReportedToParent {
		t.Fatalf("silent close wrong: %+v", closed)
	}

	// Reopen, then close with notify_parent=true carrying a deliverable.
	if _, err := e.st.ReopenTask(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	rec = e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/close", `{"notify_parent":true,"summary":"done","output":"the deliverable"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("close notify = %d: %s", rec.Code, rec.Body.String())
	}
	var reported model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &reported)
	if reported.TaskStatus != model.TaskStatusClosed || !reported.TaskReportedToParent {
		t.Fatalf("notify close wrong: %+v", reported)
	}
	got, err := e.st.GetBot(context.Background(), task.ID)
	if err != nil || !got.TaskReportedToParent || !strings.Contains(got.TaskResult, "the deliverable") {
		t.Fatalf("notify close not persisted: %+v, %v", got, err)
	}
}

func TestTaskCreateRejectsTaskAndArchivedParent(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks2")
	parent := e.makeBot(t, pod, "ops")
	task := e.makeTask(t, parent, "child")

	// Parent is a task -> 400.
	rec := e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/tasks", `{"title":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create under task = %d, want 400", rec.Code)
	}

	// Parent archived -> 409.
	if _, err := e.st.UpdateBot(context.Background(), archivedBot(parent)); err != nil {
		t.Fatalf("archive parent: %v", err)
	}
	rec = e.do(t, http.MethodPost, "/api/bots/"+parent.ID+"/tasks", `{"title":"x"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("create under archived = %d, want 409", rec.Code)
	}
}

func archivedBot(b model.Bot) model.Bot {
	b.Archived = true
	return b
}

func TestTaskUpdateGuard(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks3")
	parent := e.makeBot(t, pod, "ops")
	task := e.makeTask(t, parent, "Original")

	// Title + description allowed.
	rec := e.do(t, http.MethodPut, "/api/bots/"+task.ID, `{"task_title":"Renamed","task_description":"new desc"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT task title/desc = %d: %s", rec.Code, rec.Body.String())
	}
	var updated model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.TaskTitle != "Renamed" || !updated.TaskTitleManual || updated.TaskDescription != "new desc" {
		t.Fatalf("task metadata not updated: %+v", updated)
	}
	// "titled" task_event appended + bot_updated broadcast.
	msgs, err := e.st.ListMessages(context.Background(), task.ID, 0, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	foundTitled := false
	for _, m := range msgs {
		if m.EventType == model.EventTaskEvent {
			var p model.TaskEventPayload
			if json.Unmarshal([]byte(m.Content), &p) == nil && p.Action == model.TaskActionTitled && p.TaskTitle == "Renamed" {
				foundTitled = true
			}
		}
	}
	if !foundTitled {
		t.Fatalf("expected titled task_event on task thread: %+v", msgs)
	}
	if !hasEvent(e.hub.events(), "bot_updated", task.ID) {
		t.Fatalf("expected bot_updated SSE")
	}

	// Disallowed field mutations -> 400 and no config change.
	for _, body := range []string{
		`{"model":"different-model"}`,
		`{"name":"renamed-bot"}`,
		`{"system_prompt":"evil"}`,
		`{"env":{"K":"V"}}`,
		`{"archived":true}`,
		`{"display_name":"Changed"}`,
	} {
		rec := e.do(t, http.MethodPut, "/api/bots/"+task.ID, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT task %s = %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	got, _ := e.st.GetBot(context.Background(), task.ID)
	if got.Name != task.Name || got.TaskTitle != "Renamed" {
		t.Fatalf("task mutated by rejected update: %+v", got)
	}

	// TTS on a task -> 400.
	rec = e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/tts", `{"tts_enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("TTS on task = %d, want 400", rec.Code)
	}

	// Archive on a task -> 400.
	rec = e.do(t, http.MethodPost, "/api/bots/"+task.ID+"/archive", `{"archived":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("archive task = %d, want 400", rec.Code)
	}

	// Webhook targeting a task -> 400.
	rec = e.do(t, http.MethodPost, "/api/pods/"+pod.ID+"/webhooks", `{"slug":"w","target_bot_id":"`+task.ID+`","prompt_template":"hi"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("webhook target task = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// DELETE open task -> 409.
	rec = e.do(t, http.MethodDelete, "/api/bots/"+task.ID, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete open task = %d, want 409", rec.Code)
	}

	// Close then delete -> 204 + bot_deleted SSE with parent_bot_id.
	if _, err := e.st.CloseTask(context.Background(), task.ID, "done"); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	rec = e.do(t, http.MethodDelete, "/api/bots/"+task.ID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete closed task = %d: %s", rec.Code, rec.Body.String())
	}
	if !hasEvent(e.hub.events(), "bot_deleted", task.ID) {
		t.Fatalf("expected bot_deleted SSE for task")
	}
	sawParent := false
	for _, ev := range e.hub.events() {
		if ev.Type == "bot_deleted" && ev.BotID == task.ID {
			if p, ok := ev.Payload.(map[string]any); ok && p["parent_bot_id"] == parent.ID {
				sawParent = true
			}
		}
	}
	if !sawParent {
		t.Fatalf("bot_deleted SSE missing parent_bot_id")
	}
}

func TestBotCreatedSSEOnRealBotCreation(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks4")
	rec := e.do(t, http.MethodPost, "/api/pods/"+pod.ID+"/bots", `{"name":"ops","display_name":"Ops"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d: %s", rec.Code, rec.Body.String())
	}
	var bot model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &bot)
	if !hasEvent(e.hub.events(), "bot_created", bot.ID) {
		t.Fatalf("expected bot_created SSE for real bot")
	}
}

func TestNestedTasksInPodListings(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks5")
	parent := e.makeBot(t, pod, "ops")
	task := e.makeTask(t, parent, "Child task")

	// GET /api/pods/{id}/bots: flat real bots with nested tasks.
	rec := e.do(t, http.MethodGet, "/api/pods/"+pod.ID+"/bots", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list pod bots = %d: %s", rec.Code, rec.Body.String())
	}
	var bots []model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &bots); err != nil {
		t.Fatalf("decode bots: %v", err)
	}
	if len(bots) != 1 || bots[0].ID != parent.ID {
		t.Fatalf("top-level bots must stay flat (no tasks): %+v", bots)
	}
	if len(bots[0].Tasks) != 1 || bots[0].Tasks[0].ID != task.ID {
		t.Fatalf("nested tasks missing: %+v", bots[0].Tasks)
	}

	// GET /api/pods/{id} also nests.
	rec = e.do(t, http.MethodGet, "/api/pods/"+pod.ID, "")
	var detail model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode pod detail: %v", err)
	}
	if len(detail.Bots) != 1 || len(detail.Bots[0].Tasks) != 1 {
		t.Fatalf("pod detail nested tasks missing: %+v", detail.Bots)
	}

	// GET /api/pods also nests.
	rec = e.do(t, http.MethodGet, "/api/pods", "")
	var pods []model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	if len(pods) != 1 || len(pods[0].Bots) != 1 || len(pods[0].Bots[0].Tasks) != 1 {
		t.Fatalf("pods list nested tasks missing: %+v", pods)
	}
}

func TestNestedTasksHiddenWhenPodLocked(t *testing.T) {
	e := newTaskTestEnv(t)
	vt := vault.New()
	e.srv = server.New(server.Deps{
		Cfg:             e.cfg,
		Store:           e.st,
		Sandbox:         e.sb,
		Actor:           e.fa,
		Hub:             e.hub,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(e.cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	dek, _ := vault.GenerateDEK()
	pod, err := e.st.CreatePod(context.Background(), model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	parent := e.makeBot(t, pod, "ops")
	e.makeTask(t, parent, "Secret task")

	// Unlocked: tasks nested.
	rec := e.do(t, http.MethodGet, "/api/pods/"+pod.ID+"/bots", "")
	var bots []model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &bots)
	if len(bots) != 1 || len(bots[0].Tasks) != 1 {
		t.Fatalf("unlocked nested tasks missing: %+v", bots)
	}

	// Locked: bots empty, so no tasks leak.
	vt.LockPod(pod.ID)
	rec = e.do(t, http.MethodGet, "/api/pods/"+pod.ID+"/bots", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("locked list = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bots); err != nil {
		t.Fatalf("decode locked bots: %v", err)
	}
	if len(bots) != 0 {
		t.Fatalf("locked pod leaked bots/tasks: %+v", bots)
	}

	// Task endpoints on a locked encrypted pod fail closed with 423.
	if rec := e.do(t, http.MethodGet, "/api/bots/"+parent.ID+"/tasks", ""); rec.Code != http.StatusLocked {
		t.Fatalf("locked list tasks = %d, want 423", rec.Code)
	}
	if rec := e.do(t, http.MethodPost, "/api/bots/"+parent.ID+"/tasks", `{"title":"x"}`); rec.Code != http.StatusLocked {
		t.Fatalf("locked create task = %d, want 423", rec.Code)
	}
}

func TestTaskSchedulesListingCarriesParentMetadata(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks6")
	parent := e.makeBot(t, pod, "ops")
	task := e.makeTask(t, parent, "Timed task")
	if _, err := e.st.CreateSchedule(context.Background(), model.Schedule{
		BotID: task.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "tick", Enabled: true, NextRunAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	rec := e.do(t, http.MethodGet, "/api/bots/"+task.ID+"/schedules", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list schedules = %d: %s", rec.Code, rec.Body.String())
	}
	var list []model.ScheduleListItem
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode schedules: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("schedule count = %d, want 1", len(list))
	}
	if list[0].BotKind != model.BotKindTask || list[0].ParentBotID != parent.ID || list[0].TaskTitle != "Timed task" || list[0].TaskSeq != task.TaskSeq {
		t.Fatalf("schedule task metadata missing: %+v", list[0])
	}
}

func TestPodArchiveTaskRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}
	sb := newFakeSandbox()
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd *strings.Reader
		if body == "" {
			rd = strings.NewReader("")
		} else {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", taskTestUser)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	ctx := context.Background()

	// Source pod: parent "ops" with two tasks (seq 1 closed, seq 2 open).
	podA, err := st.CreatePod(ctx, model.Pod{Slug: "srca", DisplayName: "Src A"})
	if err != nil {
		t.Fatalf("CreatePod A: %v", err)
	}
	parentA, err := st.CreateBot(ctx, model.Bot{PodID: podA.ID, Name: "ops", DisplayName: "Ops", DisableAutoTasks: true, State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot A: %v", err)
	}
	task1, err := st.CreateTask(ctx, model.Bot{ParentBotID: parentA.ID, TaskTitle: "Closed task", TaskTitleManual: true, TaskDescription: "d1", TaskDescriptionManual: true, TaskOrigin: model.TaskOriginBot, TaskMode: model.TaskModeOneOff})
	if err != nil {
		t.Fatalf("CreateTask1: %v", err)
	}
	if _, err := st.CloseTask(ctx, task1.ID, "done"); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	if err := st.MarkTaskReportedToParent(ctx, task1.ID); err != nil {
		t.Fatalf("MarkTaskReportedToParent: %v", err)
	}
	task2, err := st.CreateTask(ctx, model.Bot{ParentBotID: parentA.ID, TaskTitle: "Open task", TaskDescription: "d2", TaskOrigin: model.TaskOriginBot, TaskMode: model.TaskModeOpenEnded})
	if err != nil {
		t.Fatalf("CreateTask2: %v", err)
	}
	if _, err := st.SetTaskContextSnapshot(ctx, task2.ID, "frozen context"); err != nil {
		t.Fatalf("SetTaskContextSnapshot: %v", err)
	}
	// task_event message on the parent thread referencing task1.
	evt, _ := json.Marshal(model.TaskEventPayload{Action: model.TaskActionStarted, TaskID: task1.ID, TaskTitle: "Closed task"})
	if _, err := st.AppendMessage(ctx, model.Message{BotID: parentA.ID, PodID: podA.ID, Role: "user", EventType: model.EventTaskEvent, Sender: "task:" + task1.ID, Content: string(evt)}); err != nil {
		t.Fatalf("AppendMessage task_event: %v", err)
	}
	// task_event on the task's own thread referencing task2.
	evt2, _ := json.Marshal(model.TaskEventPayload{Action: model.TaskActionCompleted, TaskID: task2.ID, TaskTitle: "Open task"})
	if _, err := st.AppendMessage(ctx, model.Message{BotID: task2.ID, PodID: podA.ID, Role: "user", EventType: model.EventTaskEvent, Sender: "task:" + task2.ID, Content: string(evt2)}); err != nil {
		t.Fatalf("AppendMessage task_event2: %v", err)
	}
	chainID := "c9a2e9d8-193a-b3cf-a54f-755ef01d823d"
	if err := st.RecordTaskChain(ctx, chainID, task2.ID, podA.ID); err != nil {
		t.Fatalf("RecordTaskChain: %v", err)
	}

	// Export A.
	rec := do(http.MethodGet, "/api/pods/"+podA.ID+"/workspace/export", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	archiveBytes := append([]byte(nil), rec.Body.Bytes()...)

	// Dest pod with a NON-empty "ops" bot to force -restored-N dedup.
	podB, err := st.CreatePod(ctx, model.Pod{Slug: "dstb", DisplayName: "Dst B"})
	if err != nil {
		t.Fatalf("CreatePod B: %v", err)
	}
	existingOps, err := st.CreateBot(ctx, model.Bot{PodID: podB.ID, Name: "ops", DisplayName: "Existing Ops", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot existing: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: existingOps.ID, PodID: podB.ID, Role: "user", EventType: model.EventUserMessage, Content: "keep me"}); err != nil {
		t.Fatalf("AppendMessage existing: %v", err)
	}

	rec = do(http.MethodPost, "/api/pods/"+podB.ID+"/workspace/import", string(archiveBytes))
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}

	// Restored parent is deduped; tasks restored under it with deduped names.
	bots, err := st.ListBotsByPod(ctx, podB.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod B: %v", err)
	}
	if len(bots) != 2 {
		t.Fatalf("pod B bot count = %d, want 2: %+v", len(bots), bots)
	}
	var restoredParent *model.Bot
	for i := range bots {
		if bots[i].Name == "ops-restored-2" {
			restoredParent = &bots[i]
		}
	}
	if restoredParent == nil {
		t.Fatalf("restored parent missing: %+v", bots)
	}
	if !restoredParent.DisableAutoTasks {
		t.Fatalf("restored parent lost DisableAutoTasks=true: %+v", restoredParent)
	}

	tasks, err := st.ListTasksByParent(ctx, restoredParent.ID)
	if err != nil {
		t.Fatalf("ListTasksByParent: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("restored task count = %d, want 2: %+v", len(tasks), tasks)
	}
	bySeq := map[int]model.Bot{}
	for _, tk := range tasks {
		bySeq[tk.TaskSeq] = tk
	}
	if bySeq[1].Name != "ops-restored-2--t1" || bySeq[2].Name != "ops-restored-2--t2" {
		t.Fatalf("task internal names wrong: %+v", tasks)
	}
	if bySeq[1].TaskStatus != model.TaskStatusClosed || bySeq[1].TaskResult != "done" {
		t.Fatalf("closed task not preserved: %+v", bySeq[1])
	}
	if !bySeq[1].TaskTitleManual || !bySeq[1].TaskDescriptionManual || bySeq[2].TaskTitleManual || bySeq[2].TaskDescriptionManual {
		t.Fatalf("task manual flags not preserved across archive: %+v", tasks)
	}
	if !bySeq[1].IsBotStartedTask() || !bySeq[1].TaskReportedToParent || bySeq[1].TaskMode != model.TaskModeOneOff {
		t.Fatalf("task origin/mode/reported not preserved across archive: %+v", bySeq[1])
	}
	if bySeq[2].TaskStatus != model.TaskStatusOpen || bySeq[2].TaskContextSnapshot != "frozen context" || bySeq[2].TaskMode != model.TaskModeOpenEnded || !bySeq[2].IsBotStartedTask() {
		t.Fatalf("open task snapshot/mode not preserved: %+v", bySeq[2])
	}
	if bySeq[1].ParentBotID != restoredParent.ID || bySeq[2].ParentBotID != restoredParent.ID {
		t.Fatalf("parent_bot_id not remapped: %+v", tasks)
	}

	// task_event message on parent remapped to the restored task1 ID.
	parentMsgs, err := st.ListMessages(ctx, restoredParent.ID, 0, 10)
	if err != nil {
		t.Fatalf("ListMessages parent: %v", err)
	}
	foundRemapped := false
	for _, m := range parentMsgs {
		if m.EventType == model.EventTaskEvent {
			var p model.TaskEventPayload
			if json.Unmarshal([]byte(m.Content), &p) == nil && p.TaskID == bySeq[1].ID {
				foundRemapped = true
			}
		}
	}
	if !foundRemapped {
		t.Fatalf("parent task_event TaskID not remapped: %+v", parentMsgs)
	}

	// task_chains remapped: the restored pod has a fresh chain pointing at the
	// restored task2 (old chain id is not reused, so source routing is intact).
	chains, err := st.ListTaskChainsByPod(ctx, podB.ID)
	if err != nil {
		t.Fatalf("ListTaskChainsByPod: %v", err)
	}
	var restoredChain model.TaskChain
	foundChain := false
	for _, c := range chains {
		if c.TaskID == bySeq[2].ID {
			restoredChain = c
			foundChain = true
		}
	}
	if !foundChain || restoredChain.PodID != podB.ID {
		t.Fatalf("restored task_chain missing/remapped wrong: %+v", chains)
	}
	chained, err := st.LookupTaskByChain(ctx, restoredChain.ChainID)
	if err != nil || chained.ID != bySeq[2].ID {
		t.Fatalf("task_chain not remapped: got %+v err %v", chained, err)
	}

	// Post-restore task creation never collides: next task gets seq 3.
	task3, err := st.CreateTask(ctx, model.Bot{ParentBotID: restoredParent.ID, TaskTitle: "After restore"})
	if err != nil {
		t.Fatalf("CreateTask after restore: %v", err)
	}
	if task3.TaskSeq != 3 {
		t.Fatalf("post-restore task_seq = %d, want 3", task3.TaskSeq)
	}
	if bytes.Equal([]byte(task3.Name), []byte(bySeq[1].Name)) || bytes.Equal([]byte(task3.Name), []byte(bySeq[2].Name)) {
		t.Fatalf("post-restore task name collided: %q", task3.Name)
	}
}

func TestPodArchivePreservesResolvedToolErrors(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}
	sb := newFakeSandbox()
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Forwarded-User", taskTestUser)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	ctx := context.Background()

	podA, err := st.CreatePod(ctx, model.Pod{Slug: "srcres", DisplayName: "Src Res"})
	if err != nil {
		t.Fatalf("CreatePod A: %v", err)
	}
	botA, err := st.CreateBot(ctx, model.Bot{PodID: podA.ID, Name: "builder", DisplayName: "Builder", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot A: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID:               botA.ID,
		PodID:               podA.ID,
		Role:                "tool",
		EventType:           model.EventToolResult,
		Content:             "exit_code: 1\nmissing dependency",
		ToolCallID:          "call_resolved",
		ToolErrorResolved:   true,
		ToolErrorResolution: "Fixed via /api/pods/" + podA.ID + "/files",
	}); err != nil {
		t.Fatalf("AppendMessage resolved: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID:      botA.ID,
		PodID:      podA.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "error: still broken",
		ToolCallID: "call_unresolved",
	}); err != nil {
		t.Fatalf("AppendMessage unresolved: %v", err)
	}

	rec := do(http.MethodGet, "/api/pods/"+podA.ID+"/workspace/export", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	archiveBytes := append([]byte(nil), rec.Body.Bytes()...)

	podB, err := st.CreatePod(ctx, model.Pod{Slug: "dstres", DisplayName: "Dst Res"})
	if err != nil {
		t.Fatalf("CreatePod B: %v", err)
	}
	rec = do(http.MethodPost, "/api/pods/"+podB.ID+"/workspace/import", string(archiveBytes))
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}

	restoredBot, err := st.GetBotByPodAndName(ctx, podB.ID, "builder")
	if err != nil {
		t.Fatalf("GetBotByPodAndName B: %v", err)
	}
	msgs, err := st.ListMessages(ctx, restoredBot.ID, 0, 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("ListMessages restored = %+v, %v", msgs, err)
	}
	if !msgs[0].ToolErrorResolved || msgs[0].ToolErrorResolution != "Fixed via /api/pods/"+podB.ID+"/files" {
		t.Fatalf("restored resolved tool message mismatch: %+v", msgs[0])
	}
	if msgs[1].ToolErrorResolved || msgs[1].ToolErrorResolution != "" {
		t.Fatalf("restored unresolved tool message mismatch: %+v", msgs[1])
	}
}

func countTitledEvents(t *testing.T, e *taskTestEnv, taskID string) []string {
	t.Helper()
	msgs, err := e.st.ListMessages(context.Background(), taskID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var titles []string
	for _, m := range msgs {
		if m.EventType != model.EventTaskEvent {
			continue
		}
		var p model.TaskEventPayload
		if json.Unmarshal([]byte(m.Content), &p) == nil && p.Action == model.TaskActionTitled {
			titles = append(titles, p.TaskTitle)
		}
	}
	return titles
}

func TestTaskUpdateManualFlagPinning(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks-pin")
	parent := e.makeBot(t, pod, "ops")
	blank, err := e.st.CreateTask(context.Background(), model.Bot{ParentBotID: parent.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	put := func(body string) model.Bot {
		t.Helper()
		rec := e.do(t, http.MethodPut, "/api/bots/"+blank.ID, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d: %s", body, rec.Code, rec.Body.String())
		}
		var b model.Bot
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		return b
	}

	// Saving only a description on a blank task pins the description but
	// leaves the (still blank) title open for inference.
	b := put(`{"task_title":"  ","task_description":"  Write docs.  "}`)
	if b.TaskDescription != "Write docs." || !b.TaskDescriptionManual || b.TaskTitle != "" || b.TaskTitleManual {
		t.Fatalf("description-only save = %+v", b)
	}
	if got := countTitledEvents(t, e, blank.ID); len(got) != 0 {
		t.Fatalf("blank title must not log titled: %v", got)
	}

	// Setting a title pins it and logs titled.
	b = put(`{"task_title":"  Docs  "}`)
	if b.TaskTitle != "Docs" || !b.TaskTitleManual || b.TaskDescription != "Write docs." || !b.TaskDescriptionManual {
		t.Fatalf("title save = %+v", b)
	}
	if got := countTitledEvents(t, e, blank.ID); len(got) != 1 || got[0] != "Docs" {
		t.Fatalf("titled events = %v", got)
	}

	// Clearing a non-empty field pins it blank (no titled event for "").
	b = put(`{"task_title":"","task_description":""}`)
	if b.TaskTitle != "" || !b.TaskTitleManual || b.TaskDescription != "" || !b.TaskDescriptionManual {
		t.Fatalf("clear = %+v", b)
	}
	if got := countTitledEvents(t, e, blank.ID); len(got) != 1 {
		t.Fatalf("clearing must not log titled: %v", got)
	}
}

func TestTaskUpdateBlankFieldsPreserveExistingFlags(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "tasks-pin2")
	parent := e.makeBot(t, pod, "ops")
	blank, err := e.st.CreateTask(context.Background(), model.Bot{ParentBotID: parent.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	rec := e.do(t, http.MethodPut, "/api/bots/"+blank.ID, `{"task_title":"","task_description":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", rec.Code, rec.Body.String())
	}
	var b model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if b.TaskTitleManual || b.TaskDescriptionManual {
		t.Fatalf("blank->blank must not pin: %+v", b)
	}
	// Auto inference can still fill both afterwards.
	if _, tc, dc, err := e.st.UpdateTaskAutoMetadata(context.Background(), blank.ID, "Auto", "Auto."); err != nil || !tc || !dc {
		t.Fatalf("auto after blank save tc=%v dc=%v err=%v", tc, dc, err)
	}
}

// interleavingStore runs beforePatch right before delegating PatchTaskMetadata,
// i.e. after the handler has already read the task: it simulates first-prompt
// inference landing between the handler's read and its write.
type interleavingStore struct {
	*store.SQLiteStore
	beforePatch func()
}

func (s *interleavingStore) PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (model.Bot, bool, error) {
	if s.beforePatch != nil {
		s.beforePatch()
	}
	return s.SQLiteStore.PatchTaskMetadata(ctx, taskID, title, description)
}

func TestTaskUpdatePartialPutDoesNotClobberConcurrentInference(t *testing.T) {
	ctx := context.Background()
	is := &interleavingStore{}
	e := newTaskTestEnvWithStore(t, func(st *store.SQLiteStore) model.Store {
		is.SQLiteStore = st
		return is
	})
	pod := e.makePod(t, "tasks-race")
	parent := e.makeBot(t, pod, "ops")

	// Description-only PUT vs. a concurrently inferred title.
	t1, err := e.st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	is.beforePatch = func() {
		if _, tc, _, err := e.st.UpdateTaskAutoMetadata(ctx, t1.ID, "Inferred Title", ""); err != nil || !tc {
			t.Errorf("interleaved inference tc=%v err=%v", tc, err)
		}
	}
	rec := e.do(t, http.MethodPut, "/api/bots/"+t1.ID, `{"task_description":"User desc"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", rec.Code, rec.Body.String())
	}
	got, _ := e.st.GetBot(ctx, t1.ID)
	if got.TaskTitle != "Inferred Title" || got.TaskTitleManual {
		t.Fatalf("description-only PUT clobbered inferred title: %+v", got)
	}
	if got.TaskDescription != "User desc" || !got.TaskDescriptionManual {
		t.Fatalf("description not saved/pinned: %+v", got)
	}
	if titles := countTitledEvents(t, e, t1.ID); len(titles) != 0 {
		t.Fatalf("description-only PUT must not log titled: %v", titles)
	}

	// Title-only PUT vs. a concurrently inferred description.
	t2, err := e.st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	is.beforePatch = func() {
		if _, _, dc, err := e.st.UpdateTaskAutoMetadata(ctx, t2.ID, "", "Inferred description."); err != nil || !dc {
			t.Errorf("interleaved inference dc=%v err=%v", dc, err)
		}
	}
	rec = e.do(t, http.MethodPut, "/api/bots/"+t2.ID, `{"task_title":"User Title"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", rec.Code, rec.Body.String())
	}
	got, _ = e.st.GetBot(ctx, t2.ID)
	if got.TaskDescription != "Inferred description." || got.TaskDescriptionManual {
		t.Fatalf("title-only PUT clobbered inferred description: %+v", got)
	}
	if got.TaskTitle != "User Title" || !got.TaskTitleManual {
		t.Fatalf("title not saved/pinned: %+v", got)
	}
	if titles := countTitledEvents(t, e, t2.ID); len(titles) != 1 || titles[0] != "User Title" {
		t.Fatalf("titled events = %v", titles)
	}
}
