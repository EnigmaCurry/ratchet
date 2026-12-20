package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPodEnvReservedNamesRefused(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()

	// Create: 400 with a clear message, nothing stored.
	for _, k := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "GCONV_PATH", "GLIBC_TUNABLES", "RATCHET_CMD", "bad-name"} {
		rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "envbad", "env": map[string]string{k: "/workspace/x.so"}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pod env name") {
			t.Fatalf("create with %s: status=%d body=%s", k, rec.Code, rec.Body.String())
		}
	}
	if pods, _ := f.st.ListPods(ctx); len(pods) != 0 {
		t.Fatalf("refused create stored a Pod: %+v", pods)
	}

	// PATH, HOME and Ratchet's other defaults stay the owner's to set.
	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "envpath", "env": map[string]string{"PATH": "/workspace/bin:/usr/bin", "HOME": "/workspace/h", "GOPATH": "/workspace/go"}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with PATH/HOME/GOPATH: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "envok", "env": map[string]string{"GOOD_VAR": "1"}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid create: status=%d body=%s", rec.Code, rec.Body.String())
	}
	pod := decodePod(t, rec)
	path := "/api/pods/" + pod.ID

	// Update: 400, stored env untouched.
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "envok", "env": map[string]string{"GOOD_VAR": "1", "LD_PRELOAD": "/workspace/x.so"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "LD_PRELOAD") {
		t.Fatalf("update with LD_PRELOAD: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID).Env; len(got) != 1 || got["GOOD_VAR"] != "1" {
		t.Fatalf("refused update changed env: %v", got)
	}

	// A Pod stored before the rule (bad key already in the row) can still be
	// saved when the env is not part of the update, and fixed by removing it.
	legacy := f.pod(pod.ID)
	legacy.Env = map[string]string{"GOOD_VAR": "1", "LD_PRELOAD": "/workspace/x.so"}
	if _, err := f.st.UpdatePod(ctx, legacy); err != nil {
		t.Fatalf("seed legacy env: %v", err)
	}
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "envok", "display_name": "Renamed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("update without env on a legacy Pod: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "envok", "env": map[string]string{"GOOD_VAR": "2"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("fixing update: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID).Env; len(got) != 1 || got["GOOD_VAR"] != "2" {
		t.Fatalf("fixed env = %v", got)
	}
}
