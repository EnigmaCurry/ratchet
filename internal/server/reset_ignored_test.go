package server_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Requests that go on although the Pod's container could not be stopped say so in the log, in one
// line with the Pod and the reason.
func TestIgnoredResetErrorIsLogged(t *testing.T) {
	ctx := context.Background()
	reason := errors.New("engine is busy\nthe helper is left")
	fixture := func(t *testing.T) (*sandboxImageFixture, model.Pod) {
		f := newSandboxImageFixture(t)
		pod, err := f.st.CreatePod(ctx, model.Pod{OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: "box"})
		if err != nil {
			t.Fatal(err)
		}
		f.sb.resetErr = reason
		return f, pod
	}
	for name, run := range map[string]func(t *testing.T) (slug string){
		"after its last bot was deleted": func(t *testing.T) string {
			f, pod := fixture(t)
			bot, err := f.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B"})
			if err != nil {
				t.Fatal(err)
			}
			if rec := f.do(f.alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/archive", map[string]any{"archived": true}); rec.Code != http.StatusOK {
				t.Fatalf("archive: %d: %s", rec.Code, rec.Body)
			}
			if rec := f.do(f.alice.ID, http.MethodDelete, "/api/bots/"+bot.ID, nil); rec.Code != http.StatusNoContent {
				t.Errorf("answer %d: %s", rec.Code, rec.Body)
			}
			return pod.Slug
		},
		"after its image was changed": func(t *testing.T) string {
			f, pod := fixture(t)
			if rec := f.do(f.admin.ID, http.MethodPut, "/api/admin/pods/"+pod.ID+"/sandbox-image", map[string]any{"sandbox_image": "registry.example/tools:2"}); rec.Code != http.StatusOK {
				t.Errorf("answer %d: %s", rec.Code, rec.Body)
			}
			return pod.Slug
		},
		"after an archive was restored": func(t *testing.T) string {
			b := newBootAPI(t)
			b.sb.extracting = func() {
				b.sb.mu.Lock()
				defer b.sb.mu.Unlock()
				b.sb.resetErr = reason
			}
			b.importTo("p1", archive(`{"pod":{"cpu_percent":2}}`, map[string]string{"etc/a": "a"}), http.StatusOK)
			return b.pod.Slug
		},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			before := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(before)
			slug := run(t)
			log.SetOutput(before)
			want := `Pod "` + slug + `": its container could not be stopped ` + name + ": engine is busy; the helper is left\n"
			if strings.Count(logged.String(), want) != 1 {
				t.Errorf("logged %q, want one line %q", logged.String(), want)
			}
		})
	}
}
