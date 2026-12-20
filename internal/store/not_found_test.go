package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Not-found errors are typed: ErrNotFound wraps model.ErrNotFound, and the
// errors that name what was not found are both, with their old messages.
func TestNotFoundErrorsAreTyped(t *testing.T) {
	if !errors.Is(ErrNotFound, model.ErrNotFound) || ErrNotFound.Error() != "store: not found" {
		t.Fatalf("ErrNotFound = %q, Is(model.ErrNotFound) = %v", ErrNotFound, errors.Is(ErrNotFound, model.ErrNotFound))
	}
	s := newTestStore(t)
	ctx := context.Background()
	_, err := s.AppendMessage(ctx, model.Message{BotID: "no-such-bot", Role: "user", Content: "hi"})
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, model.ErrNotFound) || err.Error() != `store: bot "no-such-bot" not found` {
		t.Fatalf("AppendMessage, missing bot: err = %v", err)
	}
	_, err = s.AppendMessage(ctx, model.Message{BotID: "b", PodID: "no-such-pod", Role: "user", Content: "hi"})
	if !errors.Is(err, model.ErrNotFound) || err.Error() != `store: pod "no-such-pod" not found` {
		t.Fatalf("AppendMessage, missing pod: err = %v", err)
	}
	_, err = s.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: "no-such-bot", Text: "hi"})
	if !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("AppendSpeechEvent, missing bot: err = %v", err)
	}
	if _, err := s.GetPod(ctx, "no-such-pod"); !errors.Is(err, model.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPod, missing: err = %v, want a typed not-found", err)
	}
}
