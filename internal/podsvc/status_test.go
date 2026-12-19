package podsvc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStatusLive(t *testing.T) {
	now := time.Now()
	code := 1
	st := Status{PodID: "p", ContainerRunning: true, Locked: true, ConfigKnown: true, ConfigPath: ConfigPath,
		Services: []ServiceStatus{{Name: "web", State: StateBackoff, Port: 8000, PID: 9, StartedAt: &now, ExitedAt: &now,
			LastExitCode: &code, Restarts: 2, NextRestartAt: &now, Message: "SECRET-MSG", Argv: []string{"SECRET"}}},
		Views: []View{{Name: "site", Title: "Site", Mode: "iframe", Service: "web", Port: 8000, Path: "/SECRET"}}}

	ev := st.Live()
	if ev.PodID != "p" || !ev.ContainerRunning || !ev.Locked || !ev.ConfigKnown || ev.ConfigInvalid {
		t.Fatalf("flags = %+v", ev)
	}
	if len(ev.Services) != 1 || ev.Services[0] != (LiveService{Name: "web", State: StateBackoff}) {
		t.Fatalf("services = %+v", ev.Services)
	}
	if len(ev.Views) != 1 || ev.Views[0] != (LiveView{Name: "site", Title: "Site", Mode: "iframe", Service: "web"}) {
		t.Fatalf("views = %+v", ev.Views)
	}
	b, _ := json.Marshal(ev)
	for _, bad := range []string{"SECRET", "pid", "started_at", "last_exit_code", "restarts", "next_restart_at", "8000"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("live event carries %s: %s", bad, b)
		}
	}

	// A file with errors carries no views, even if a status still lists some.
	st.ConfigError = "line 1: bad"
	if ev := st.Live(); !ev.ConfigInvalid || len(ev.Views) != 0 || ev.Views == nil {
		t.Fatalf("invalid file: %+v", ev)
	}
}
