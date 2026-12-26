package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// topFailureEvery is how often the same failure to list a Pod's processes is logged: an open
// live top asks every 2 s.
var topFailureEvery = 5 * time.Minute

// topFailuresKept is how many different failures of a Pod are remembered.
const topFailuresKept = 8

// topFailures are the last logged failures to list the processes of each Pod.
type topFailures struct {
	mu sync.Mutex
	of map[string][]*topFailure // the last seen one last
}

type topFailure struct {
	text string
	at   time.Time // when it was logged
	more int       // the same since, not logged
}

// What differs each time: UUIDs and other IDs, durations, and numbers such as ports and PIDs.
// Short numbers stay, as those are what tells an HTTP or an exit status from another.
var topFailureVaries = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{12,}|\b([0-9]+(\.[0-9]+)?(ns|µs|ms|s|m|h))+\b|[0-9]{4,}`)

// due counts a failure of a Pod with text, and reports whether to log it, with how many of the
// same were not logged since the last one that was.
func (f *topFailures) due(podID, text string) (more int, ok bool) {
	text = topFailureVaries.ReplaceAllString(text, "#")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.of == nil {
		f.of = map[string][]*topFailure{}
	}
	list, now := f.of[podID], time.Now()
	last := &topFailure{text: text}
	if i := slices.IndexFunc(list, func(o *topFailure) bool { return o.text == text }); i >= 0 {
		last = list[i]
		list = slices.Delete(list, i, i+1)
	} else if len(list) >= topFailuresKept {
		list = slices.Delete(list, 0, 1)
	}
	f.of[podID] = append(list, last)
	if !last.at.IsZero() && now.Sub(last.at) < topFailureEvery {
		last.more++
		return 0, false
	}
	more, last.more, last.at = last.more, 0, now
	return more, true
}

func (f *topFailures) forget(podID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.of, podID)
}

// statusOnly is a ResponseWriter that only takes the status.
type statusOnly struct{ status int }

func (w *statusOnly) Header() http.Header         { return http.Header{} }
func (w *statusOnly) Write(p []byte) (int, error) { return len(p), nil }
func (w *statusOnly) WriteHeader(status int)      { w.status = status }

// logTopFailure logs why the processes of pod could not be listed: once for each gathering that
// failed, and the same only every topFailureEvery. What writeFailure does not take for a fault
// of the server is not logged, nor that a client left.
func (s *Server) logTopFailure(ctx context.Context, pod model.Pod, last actor.LastPodTop) {
	err := last.Err
	if err == nil || !last.NewErr {
		return
	}
	if errors.Is(ctx.Err(), context.Canceled) && (errors.Is(err, context.Canceled) || strings.Contains(err.Error(), context.Canceled.Error())) {
		return
	}
	var answer statusOnly
	if s.writeFailure(&answer, err, "", "", "", true); answer.status != http.StatusInternalServerError {
		return
	}
	more, ok := s.topFailures.due(pod.ID, err.Error())
	if !ok {
		return
	}
	// An admin sees the message at once, also right after a kill that worked.
	source, message, details := "sandbox", "Could not list the processes of a Pod", err.Error()
	if store.IsStoreError(err) {
		source, message = "store", "Database error"
	}
	if more > 0 {
		details = fmt.Sprintf("%s (listing the processes of Pod %s; %d more times since the last entry)", details, pod.ID, more)
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Record(model.LogEntry{Level: "error", Source: source, Message: message, Details: details})
	} else {
		log.Printf("ratchet [ERROR] %s: %s", source, details)
	}
}
