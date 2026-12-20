package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// isNotFoundError decides a 404 by the error's type alone.
func TestIsNotFoundErrorIsTyped(t *testing.T) {
	typed := []error{
		sql.ErrNoRows,
		fmt.Errorf("store: get pod: %w", sql.ErrNoRows),
		store.ErrNotFound,
		fmt.Errorf("lookup: %w", store.ErrNotFound),
		model.ErrNotFound,
		fmt.Errorf("bot %q %w", "b1", model.ErrNotFound),
		model.ErrWorkspaceNotFound,
		fmt.Errorf("%w: sandbox: file /workspace/a: %w", model.ErrWorkspaceNotFound, os.ErrNotExist),
	}
	for _, err := range typed {
		if !isNotFoundError(err) {
			t.Errorf("isNotFoundError(%q) = false, want true", err)
		}
	}
	textOnly := []error{
		errors.New(`sandbox: ensure container: image "ratchet-sandbox:latest" not found`),
		errors.New("exec: \"7z\": executable file not found in $PATH"),
		errors.New("store: bot \"x\" not found"),
		errors.New("Error response from daemon: No such container: abc (not found)"),
		os.ErrNotExist, // a server-local file: not a 404 for the generic store mapping
	}
	for _, err := range textOnly {
		if isNotFoundError(err) {
			t.Errorf("isNotFoundError(%q) = true, want false", err)
		}
	}
}
