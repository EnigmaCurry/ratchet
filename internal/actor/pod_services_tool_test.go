package actor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

type svcFakeSandbox struct {
	*fakeSandbox
	calls []string
	err   error
	st    podsvc.Status
}

func (f *svcFakeSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	f.calls = append(f.calls, "status")
	return f.st, f.err
}
func (f *svcFakeSandbox) ReloadPodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	f.calls = append(f.calls, "reload")
	return f.st, f.err
}
func (f *svcFakeSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	f.calls = append(f.calls, action+":"+name)
	return f.st, f.err
}
func (f *svcFakeSandbox) PodServiceLogs(_ context.Context, pod model.Pod, name string, lines int) (string, error) {
	f.calls = append(f.calls, "logs:"+name)
	return "line1\nline2\n", f.err
}

func TestToolPodServices(t *testing.T) {
	code := 1
	fake := &svcFakeSandbox{fakeSandbox: newFakeSandbox(), st: podsvc.Status{
		PodID: "p1", ContainerRunning: true, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true,
		Services: []podsvc.ServiceStatus{{Name: "web", State: podsvc.StateBackoff, Port: 8000, LastExitCode: &code, Restarts: 2, Message: "exited with code 1; restarting in 2s", Autostart: true, LogPath: podsvc.LogPathFor("web")}},
		Views:    []podsvc.View{{Name: "site", Service: "web", Port: 8000, Path: "/", Mode: "iframe"}},
	}}
	e := &Engine{deps: Deps{Sandbox: fake}}
	tc := &toolCtx{engine: e, ctx: context.Background(), pod: model.Pod{ID: "p1"}}

	out, err := e.dispatchTool(tc, "pod_services", map[string]any{"action": "status"})
	if err != nil || !strings.Contains(out, "web: backoff port 8000 last exit 1 restarts 2") || !strings.Contains(out, "view site: port 8000 /") {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if _, err := e.dispatchTool(tc, "pod_services", map[string]any{"action": "start"}); err == nil {
		t.Fatal("start without a name accepted")
	}
	if _, err := e.dispatchTool(tc, "pod_services", map[string]any{"action": "restart", "name": "web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.dispatchTool(tc, "pod_services", map[string]any{"action": "explode"}); err == nil {
		t.Fatal("unknown action accepted")
	}
	if strings.Join(fake.calls, ",") != "status,restart:web" {
		t.Fatalf("calls %v", fake.calls)
	}

	// A bad file: the error and the status both reach the bot.
	fake.err = &podsvc.ParseError{Problems: []string{`service #1: name "X" must match`}}
	fake.st.ConfigError = fake.err.Error()
	_, err = e.dispatchTool(tc, "pod_services", map[string]any{"action": "reload"})
	if err == nil || !strings.Contains(err.Error(), "must match") || !strings.Contains(err.Error(), "has errors") {
		t.Fatalf("reload error: %v", err)
	}

	// No file: the format hint.
	fake.err = nil
	fake.st = podsvc.Status{PodID: "p1", ContainerRunning: true, ConfigPath: podsvc.ConfigPath, ConfigKnown: true}
	out, _ = e.dispatchTool(tc, "pod_services", map[string]any{"action": "status"})
	if !strings.Contains(out, "[[service]]") {
		t.Fatalf("no hint: %s", out)
	}

	// Locked.
	fake.st = podsvc.Status{PodID: "p1", Locked: true}
	out, _ = e.dispatchTool(tc, "pod_services", map[string]any{"action": "status"})
	if !strings.Contains(out, "locked") {
		t.Fatalf("locked: %s", out)
	}
	fake.err = model.ErrPodLocked
	if _, err := e.dispatchTool(tc, "pod_services", map[string]any{"action": "logs", "name": "web"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked logs: %v", err)
	}

	// The tool is listed.
	found := false
	for _, d := range e.toolDefinitions(model.Pod{}, model.Bot{}) {
		if d.Function.Name == "pod_services" {
			found = true
		}
	}
	if !found {
		t.Fatal("pod_services not in the tool list")
	}
}
