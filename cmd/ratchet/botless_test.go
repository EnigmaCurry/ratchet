package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The server starts although the container of a Pod without bots could not be stopped, and says so
// in one line with the Pod and the reason.
func TestStopBotlessPodLogsFailure(t *testing.T) {
	for _, err := range []error{nil, errors.New("engine is busy\nthe helper is left")} {
		var logged bytes.Buffer
		before := log.Writer()
		log.SetOutput(&logged)
		asked := ""
		stopBotlessPod(t.Context(), func(_ context.Context, pod model.Pod) error { asked = pod.ID; return err }, model.Pod{ID: "p", Slug: "box"})
		log.SetOutput(before)
		got := logged.String()
		if asked != "p" || (got != "") != (err != nil) {
			t.Errorf("%v: asked for %q, logged %q", err, asked, got)
		}
		if err != nil && (strings.Count(got, "\n") != 1 || !strings.Contains(got, `Pod "box"`) || !strings.Contains(got, "engine is busy; the helper is left")) {
			t.Errorf("logged %q", got)
		}
	}
}
