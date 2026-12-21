package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// foreignErr is what the sandbox returns when the container under the Pod's
// name belongs to another Ratchet instance (backlog #135, #139).
func foreignErr() error {
	return fmt.Errorf(`sandbox: pod container "ratchet-pod-x" belongs to Ratchet instance "other", not this instance "mine": refusing to reuse or remove it: %w`, sandbox.ErrForeignInstance)
}

// The Pod status carries the refusal's text, not a bare "reaped".
func TestPodStatusShowsForeignInstanceError(t *testing.T) {
	h := newPodFileHarness(t)
	h.sb.statusErr = foreignErr()
	rec := h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/vm", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET vm: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var st model.PodVMStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.State != "reaped" || !strings.Contains(st.Error, `belongs to Ratchet instance "other"`) {
		t.Fatalf("expected reaped with the foreign error, got %+v", st)
	}

	// Any other status error stays a bare reaped, as before.
	h.sb.statusErr = fmt.Errorf("docker unreachable")
	rec = h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/vm", "")
	st = model.PodVMStatus{}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.State != "reaped" || st.Error != "" {
		t.Fatalf("expected bare reaped, got %+v", st)
	}
}

// Routes that surface the refusal answer 409 with its message, not a 500
// "Database error" or a 400.
func TestForeignInstanceErrorsAre409(t *testing.T) {
	h := newPodFileHarness(t)
	routes := []struct {
		name, method, path string
		set                func(error)
	}{
		{"top", http.MethodGet, "/top", func(err error) { h.sb.topErr = err }},
		{"binaries", http.MethodGet, "/binaries", func(err error) { h.sb.binariesErr = err }},
		{"reset", http.MethodPost, "/vm/reset", func(err error) { h.sb.resetErr = err }},
		{"kill", http.MethodPost, "/processes/100/kill", func(err error) { h.sb.killErr = err }},
	}
	for _, r := range routes {
		r.set(foreignErr())
		rec := h.do(r.method, "/api/pods/"+h.pod.ID+r.path, "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s: expected 409, got %d: %s", r.name, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "belongs to Ratchet instance") || strings.Contains(body, "Database error") {
			t.Fatalf("%s: expected the foreign message, got %s", r.name, body)
		}
		r.set(nil)
	}
}
