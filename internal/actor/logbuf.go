package actor

import (
	"log"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const defaultLogCapacity = 200

// LogBuffer is a bounded in-memory ring buffer of operational and error logs
// that mirrors every entry to daemon stderr and broadcasts live SSE log_entry
// events to connected Web UI clients.
type LogBuffer struct {
	mu      sync.Mutex
	cap     int
	nextID  int64
	entries []model.LogEntry
	hub     model.EventBroadcaster
}

// NewLogBuffer constructs a LogBuffer with capacity cap (default 200) wired to hub.
func NewLogBuffer(capacity int, hub model.EventBroadcaster) *LogBuffer {
	if capacity <= 0 {
		capacity = defaultLogCapacity
	}
	return &LogBuffer{
		cap:     capacity,
		entries: make([]model.LogEntry, 0, capacity),
		hub:     hub,
	}
}

var _ model.LogStore = (*LogBuffer)(nil)

// Record appends an entry, logs it to stderr, and broadcasts it via SSE.
func (b *LogBuffer) Record(entry model.LogEntry) model.LogEntry {
	b.mu.Lock()
	b.nextID++
	entry.ID = b.nextID
	if entry.Time == "" {
		entry.Time = time.Now().UTC().Format(time.RFC3339)
	}
	if entry.Level == "" {
		entry.Level = "error"
	}
	if len(b.entries) >= b.cap {
		copy(b.entries, b.entries[1:])
		b.entries[len(b.entries)-1] = entry
	} else {
		b.entries = append(b.entries, entry)
	}
	b.mu.Unlock()

	ctxTag := ""
	if entry.PodSlug != "" || entry.BotName != "" {
		ctxTag = " (" + strings.Trim(entry.PodSlug+"/"+entry.BotName, "/") + ")"
	}
	if entry.Details != "" {
		log.Printf("ratchet [%s] %s%s: %s — %s", strings.ToUpper(entry.Level), entry.Source, ctxTag, entry.Message, entry.Details)
	} else {
		log.Printf("ratchet [%s] %s%s: %s", strings.ToUpper(entry.Level), entry.Source, ctxTag, entry.Message)
	}

	if b.hub != nil {
		b.hub.Publish(model.SSEEvent{
			Type:      "log_entry",
			PodID:     entry.PodID,
			BotID:     entry.BotID,
			Payload:   entry,
			AdminOnly: true,
		})
	}
	return entry
}

// List returns entries newest-first.
func (b *LogBuffer) List() []model.LogEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]model.LogEntry, len(b.entries))
	for i := range b.entries {
		out[i] = b.entries[len(b.entries)-1-i]
	}
	return out
}

// Clear removes all buffered entries.
func (b *LogBuffer) Clear() {
	b.mu.Lock()
	b.entries = b.entries[:0]
	b.mu.Unlock()
}
