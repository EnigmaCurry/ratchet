package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

// withEngine gives the API a real engine and a bot in p1.
func (b *bootAPI) withEngine() model.Bot {
	b.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	eng := actor.NewEngine(actor.Deps{Cfg: config.Config{MaxBotHops: 12}, Store: b.st, Sandbox: b.sb, Hub: b.hub})
	if err := eng.Start(ctx); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { cancel(); eng.Wait() })
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: b.t.TempDir(), SandboxImage: "ratchet-sandbox:latest"}
	b.srv = server.New(server.Deps{Cfg: cfg, Store: b.fst, Sandbox: b.sb, Vault: b.vt, Hub: b.hub, Actor: eng,
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext, UIHandler: ui.Handler()})
	bot, err := b.st.CreateBot(ctx, model.Bot{PodID: "p1", Name: "b", DisplayName: "B"})
	if err != nil {
		b.t.Fatal(err)
	}
	return bot
}

// deletePod deletes p1 as the owner, from any goroutine, and fails the test if
// that hangs.
func (b *bootAPI) deletePod() {
	b.t.Helper()
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodDelete, "/api/pods/p1", nil)
		req.Header.Set("X-Forwarded-User", "u-owner")
		rec := httptest.NewRecorder()
		b.srv.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusNoContent {
			b.t.Errorf("delete = %d", code)
		}
	case <-time.After(10 * time.Second):
		b.t.Error("the delete hangs")
	}
}

// TestPodDeleteDuringImport: the delete waits neither for the import nor for a
// change of the approval mode, and the import neither sets a mode nor restores a
// bot after it.
func TestPodDeleteDuringImport(t *testing.T) {
	manifest := `{"pod":{"bash_approval_policy":{"mode":"all"}},"bots":[{"name":"late","display_name":"Late"}]}`
	for _, query := range []string{"", "?rollback_on_error=1"} {
		b := newBootAPI(t)
		b.withEngine()
		b.sb.gate = b.srv
		b.sb.extracting = b.deletePod
		body := archive(manifest, map[string]string{"etc/bootstrap.sh": importedBoot})
		req := httptest.NewRequest(http.MethodPost, "/api/pods/p1/workspace/import"+query, strings.NewReader(body))
		req.Header.Set("X-Forwarded-User", "u-owner")
		rec := httptest.NewRecorder()
		b.srv.ServeHTTP(rec, req)
		if rec.Code < 400 {
			t.Errorf("import into a deleted Pod = %d: %s", rec.Code, rec.Body.String())
		}
		if ran := b.ranUnasked(); ran != "" {
			t.Errorf("ran %q", ran)
		}
		if bots, _ := b.st.ListBotsByPod(context.Background(), "p1"); len(bots) != 0 {
			t.Errorf("bots %+v", bots)
		}
	}

	// While a change of the mode holds the policy lock.
	b := newBootAPI(t)
	b.withEngine()
	b.setMode("p1", "all")
	b.sb.kept = func() { b.deletePod() }
	b.put(context.Background(), "/api/pods/p1/bash-approval-policy", `{"mode":"off","rules":[]}`)
	if _, err := b.st.GetPod(context.Background(), "p1"); err == nil {
		t.Error("the Pod is still there")
	}
}

// TestImportIntoADeletedPodSaysSo: the sandbox's refusal is a conflict, not a
// server error.
func TestImportIntoADeletedPodSaysSo(t *testing.T) {
	b := newBootAPI(t)
	b.sb.importErr = model.ErrPodDeleted
	raw := b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import", archive("", nil), http.StatusConflict)
	if !strings.Contains(string(raw), "being deleted") {
		t.Errorf("answer %s", raw)
	}
}

// TestResetOfADeletedPodSaysSo: the sandbox's refusal is a conflict.
func TestResetOfADeletedPodSaysSo(t *testing.T) {
	b := newBootAPI(t)
	b.sb.recreateErr, b.sb.resetErr = model.ErrPodDeleted, model.ErrPodDeleted
	for _, path := range []string{"/workspace/reset", "/vm/reset"} {
		raw := b.do("owner", http.MethodPost, "/api/pods/p1"+path, "", http.StatusConflict)
		if !strings.Contains(string(raw), "being deleted") {
			t.Errorf("%s: answer %s", path, raw)
		}
	}
}

// TestImportCutOffByADelete: the same once its settings are stored, and nothing
// is said of settings that stay.
func TestImportCutOffByADelete(t *testing.T) {
	for _, query := range []string{"", "?rollback_on_error=1"} {
		b := newBootAPI(t)
		b.sb.gate, b.sb.lateErr = b.srv, model.ErrPodDeleted
		b.sb.extracting = b.deletePod
		raw := b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import"+query, archive(`{"pod":{"env":{"A":"b"}}}`, nil), http.StatusConflict)
		if !strings.Contains(string(raw), "being deleted") || strings.Contains(string(raw), "stay") {
			t.Errorf("answer %s", raw)
		}
	}
}

// TestEndedBotAndStartupCards: archiving or deleting a bot cancels its own
// pod_services approvals, open and granted, and leaves the start-up file cards,
// which are the Pod's. Deleting the Pod ends those too.
func TestEndedBotAndStartupCards(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"archive", "delete"} {
		b := newBootAPI(t)
		bot := b.withEngine()
		b.setMode("p1", "all")
		b.check("p1", "c1", shFile("A"))
		var ids []string
		for _, status := range []string{model.BashApprovalStatusPending, model.BashApprovalStatusApproved} {
			a, err := b.st.CreateBashApproval(ctx, model.BashApproval{PodID: "p1", BotID: bot.ID, Status: status,
				Payload: model.BashApprovalPayload{Tool: model.BashApprovalToolPodServices, ServiceAction: "reload", Mode: model.BashApprovalModeAll}})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, a.ID)
		}
		b.do("owner", http.MethodPost, "/api/bots/"+bot.ID+"/archive", `{"archived":true}`, 200)
		if how == "delete" {
			b.do("owner", http.MethodDelete, "/api/bots/"+bot.ID, "", 204)
		}
		for _, id := range ids {
			if a, err := b.st.GetBashApproval(ctx, id); err == nil && a.Status != model.BashApprovalStatusCancelled {
				t.Errorf("%s: approval of the bot's call is %q", how, a.Status)
			}
		}
		l := b.list("p1")
		if len(l.Approvals) != 1 || l.Approvals[0].Status != "pending" {
			t.Fatalf("%s: cards %+v", how, l.Approvals)
		}
		card := l.Approvals[0]
		b.do("owner", http.MethodPost, "/api/pods/p1/boot-approvals/"+card.ID, decision("approve", card.New.SHA256), 200)
		b.wantRan("c1 bootstrap A")

		b.check("p1", "c1", shFile("B"))
		card = b.list("p1").Approvals[0]
		b.deletePod()
		b.do("owner", http.MethodPost, "/api/pods/p1/boot-approvals/"+card.ID, decision("approve", card.New.SHA256), 404)
		if ran := b.ranUnasked(); ran != "" {
			t.Errorf("ran %q in a deleted Pod", ran)
		}
	}
}
