package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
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

// topFailuresKept is how many different failures of a Pod are remembered, and how many entries
// a Pod gets in topFailureEvery whatever they say, before one that tells that there are more.
const topFailuresKept = 8

// topFailures are the last logged failures to list the processes of each Pod.
type topFailures struct {
	mu sync.Mutex
	of map[string]*podTopFailures
}

type podTopFailures struct {
	kept   []*topFailure // the last seen one last
	since  time.Time     // from when logged counts, for topFailureEvery
	logged int
	held   int // others that were not logged, nor are in the more of a kept one, since an entry said how many
}

type topFailure struct {
	text string
	at   time.Time // when it was logged
	more int       // the same since, not logged
}

// topFailureNotes is what an entry says besides the failure.
type topFailureNotes struct {
	more int  // of the same were not logged since its last entry
	held int  // others were not logged since the last entry that said so
	full bool // no other one is logged for a while
}

// What differs each time: UUIDs, MAC and IP addresses, times, PIDs and file descriptors, other
// hexadecimal IDs, durations, and numbers such as ports. Other short numbers stay, as those are
// what tells an HTTP or an exit status from another.
var topFailureVaries = regexp.MustCompile(strings.Join([]string{
	`[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`,
	`\b[0-9a-fA-F]{2}(:[0-9a-fA-F]{2}){5}\b`,
	`\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b`,
	`\b((Mon|Tue|Wed|Thu|Fri|Sat|Sun), )?[0-9]{1,2} (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [0-9]{4}\b`,
	`\b[0-9]{4}[-/][0-9]{2}[-/][0-9]{2}([T ][0-9]{2}:[0-9]{2}(:[0-9]{2}([.,][0-9]+)?)?)?( ?[+-][0-9]{2}:?[0-9]{2}\b|Z\b)?`,
	`\b[0-9]{1,2}:[0-9]{2}:[0-9]{2}([.,][0-9]+)?`,
	`\b(?i:pid|pgid|tid|process)[ =:#"]{1,3}[0-9]+\b`,
	`/proc/[0-9]+\b`,
	`\bfd[ =/][0-9]+\b`,
	`[0-9a-fA-F]{8,}`,
	`\b([0-9]+(\.[0-9]+)?(ns|µs|ms|s|m|h))+\b`,
	`[0-9]{4,}`,
}, "|"))

// topFailureWord is what can be an IPv6 address.
var topFailureWord = regexp.MustCompile(`[0-9A-Za-z_.:%]*:[0-9A-Za-z_.%]*:[0-9A-Za-z_.:%]*`)

// topFailureTextKept is how much of a text tells failures apart. It bounds what is kept, and the
// time that topFailureVaries takes, which for some texts grows with the square of their length.
const topFailureTextKept = 1024

// sameTopFailure is the begin of text with a # for all that differs each time.
func sameTopFailure(text string) string {
	if len(text) > topFailureTextKept {
		text = strings.ToValidUTF8(text[:topFailureTextKept], "") // without a part of a rune
	}
	text = topFailureWord.ReplaceAllStringFunc(text, func(word string) string {
		for _, end := range []string{"", ":", "."} { // of the sentence
			if ip, found := strings.CutSuffix(word, end); found {
				if _, err := netip.ParseAddr(ip); err == nil {
					return "#" + end
				}
			}
		}
		return word
	})
	return topFailureVaries.ReplaceAllString(text, "#")
}

// due counts a failure of a Pod with text, and reports whether to log it, and what to say of
// those that were not.
func (f *topFailures) due(podID, text string) (notes topFailureNotes, ok bool) {
	text = sameTopFailure(text)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.of == nil {
		f.of = map[string]*podTopFailures{}
	}
	pod, now := f.of[podID], time.Now()
	if pod == nil {
		pod = &podTopFailures{}
		f.of[podID] = pod
	}
	if now.Sub(pod.since) >= topFailureEvery {
		pod.since, pod.logged = now, 0
	}
	var last *topFailure
	if i := slices.IndexFunc(pod.kept, func(o *topFailure) bool { return o.text == text }); i >= 0 {
		last = pod.kept[i]
		pod.kept = append(slices.Delete(pod.kept, i, i+1), last)
		if now.Sub(last.at) < topFailureEvery || pod.logged >= topFailuresKept {
			last.more++
			return notes, false
		}
	} else if pod.logged > topFailuresKept {
		pod.held++
		return notes, false
	} else if pod.logged == topFailuresKept {
		notes.full = true
	} else {
		if len(pod.kept) >= topFailuresKept {
			pod.held += pod.kept[0].more // nothing else will tell of them
			pod.kept = slices.Delete(pod.kept, 0, 1)
		}
		last = &topFailure{text: text}
		pod.kept = append(pod.kept, last)
	}
	pod.logged++
	notes.held, pod.held = pod.held, 0
	if last != nil {
		notes.more, last.more, last.at = last.more, 0, now
	}
	return notes, true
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
// failed, the same only every topFailureEvery, and not many different ones in that time. What
// writeFailure does not take for a fault of the server is not logged, nor that a client left.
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
	notes, ok := s.topFailures.due(pod.ID, err.Error())
	if !ok {
		return
	}
	// An admin sees the message at once, also right after a kill that worked.
	source, message, details := "sandbox", "Could not list the processes of a Pod", err.Error()
	if store.IsStoreError(err) {
		source, message = "store", "Database error"
	}
	var says []string
	if notes.more > 0 {
		says = append(says, fmt.Sprintf("%d more times since the last entry", notes.more))
	}
	if notes.held > 0 {
		says = append(says, fmt.Sprintf("%d other failures before it were not logged", notes.held))
	}
	if notes.full {
		says = append(says, "there are too many different failures: more of them are held back for some minutes, and then counted")
	}
	if len(says) > 0 {
		details = fmt.Sprintf("%s (listing the processes of Pod %s; %s)", details, pod.ID, strings.Join(says, "; "))
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Record(model.LogEntry{Level: "error", Source: source, Message: message, Details: details})
	} else {
		log.Printf("ratchet [ERROR] %s: %s", source, details)
	}
}
