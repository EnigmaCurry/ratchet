package server_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// textOnlyNotFound are errors whose message says "not found" but that are not
// a missing thing the client asked for: each must give a 5xx, never a 404.
var textOnlyNotFound = []string{
	`sandbox: ensure container: image "ratchet-sandbox:latest" not found`,
	"sandbox: list /workspace failed: exec: \"python3\": executable file not found in $PATH",
	"Error response from daemon: No such container: abc (not found)",
}

func want5xx(t *testing.T, what string, code int) {
	t.Helper()
	if code == http.StatusNotFound || code < 500 {
		t.Fatalf("%s: expected a 5xx, got %d", what, code)
	}
}

// /workspace/list: 404 only for a typed missing folder.
func TestWorkspaceListNotFoundIsTypedOnly(t *testing.T) {
	h := newPodFileHarness(t)
	list := func(p string) int {
		return h.do(http.MethodGet, "/api/pods/"+h.pod.ID+"/workspace/list?path="+p, "").Code
	}
	for _, err := range []error{
		fmt.Errorf("sandbox: directory /workspace/gone: %w: %w", model.ErrWorkspaceNotFound, os.ErrNotExist),
		os.ErrNotExist,
		model.ErrWorkspaceNotFound,
	} {
		h.sb.listWorkspaceErr = err
		if code := list("/workspace/gone"); code != http.StatusNotFound {
			t.Fatalf("%v: expected 404, got %d", err, code)
		}
	}
	for _, msg := range textOnlyNotFound {
		h.sb.listWorkspaceErr = errors.New(msg)
		want5xx(t, msg, list("/workspace"))
	}
	h.sb.listWorkspaceErr = errors.New("sandbox: /workspace/a.md is not a directory")
	if code := list("/workspace/a.md"); code != http.StatusBadRequest {
		t.Fatalf("not a directory: expected 400, got %d", code)
	}
	h.sb.listWorkspaceErr = model.ErrPodLocked
	if code := list("/workspace"); code != http.StatusLocked {
		t.Fatalf("locked: expected 423, got %d", code)
	}
}

// The generic store/sandbox error mapping (writeStoreError), through routes
// that hand it a sandbox error as is: 404 only for a typed not-found.
func TestStoreErrorNotFoundIsTypedOnly(t *testing.T) {
	h := newPodFileHarness(t)
	routes := []struct {
		name string
		path string
		set  func(error)
	}{
		{"top", "/top", func(err error) { h.sb.topErr = err }},
		{"binaries", "/binaries", func(err error) { h.sb.binariesErr = err }},
	}
	for _, r := range routes {
		for _, err := range []error{store.ErrNotFound, fmt.Errorf("x %w", model.ErrNotFound), model.ErrWorkspaceNotFound} {
			r.set(err)
			if code := h.do(http.MethodGet, "/api/pods/"+h.pod.ID+r.path, "").Code; code != http.StatusNotFound {
				t.Fatalf("%s, %v: expected 404, got %d", r.name, err, code)
			}
		}
		for _, msg := range textOnlyNotFound {
			r.set(errors.New(msg))
			want5xx(t, r.name+": "+msg, h.do(http.MethodGet, "/api/pods/"+h.pod.ID+r.path, "").Code)
		}
		r.set(nil)
	}
	// A Pod that does not exist is a typed not-found from the store.
	if code := h.do(http.MethodGet, "/api/pods/no-such-pod", "").Code; code != http.StatusNotFound {
		t.Fatalf("missing pod: expected 404, got %d", code)
	}
}
