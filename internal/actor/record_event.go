package actor

import (
	"context"
	"errors"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// recordEvents has a lock for each Pod or bot of which an event is being sent now, by ID.
var recordEvents = struct {
	sync.Mutex
	byID map[string]*recordEvent
}{byID: map[string]*recordEvent{}}

type recordEvent struct {
	sync.Mutex
	users int // who hold it or wait for it
}

// lockRecordEvent makes a read of the record and the event with it one step. It is not
// for anything slower than a read.
func lockRecordEvent(id string) (unlock func()) {
	recordEvents.Lock()
	r := recordEvents.byID[id]
	if r == nil {
		r = &recordEvent{}
		recordEvents.byID[id] = r
	}
	r.users++
	recordEvents.Unlock()
	r.Lock()
	return func() {
		r.Unlock()
		recordEvents.Lock()
		defer recordEvents.Unlock()
		if r.users--; r.users == 0 {
			delete(recordEvents.byID, id)
		}
	}
}

// podReader is the part of the store that PublishPod needs.
type podReader interface {
	GetPod(ctx context.Context, id string) (model.Pod, error)
}

// PublishPod sends pod, which was just saved, as pod_updated: as it is stored by now, so that
// the last event is never older than the store. complete adds what is not stored; it must
// not wait for anything. The quota caps are those of pod.
func PublishPod(ctx context.Context, hub model.EventBroadcaster, store podReader, pod model.Pod, complete func(*model.Pod)) {
	if hub == nil {
		return
	}
	defer lockRecordEvent(pod.ID)()
	now, err := store.GetPod(context.WithoutCancel(ctx), pod.ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return // deleted since: its last event was sent
	case err != nil:
		now = pod
	}
	now.QuotaCPUCap, now.QuotaMemoryCapMB = pod.QuotaCPUCap, pod.QuotaMemoryCapMB
	if complete != nil {
		complete(&now)
	}
	hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: now.ID, Payload: now})
}

// botReader is the part of the store that PublishBot needs.
type botReader interface {
	GetBot(ctx context.Context, id string) (model.Bot, error)
}

// PublishBot sends bot, which was just saved, as an event of the given type. See PublishPod.
func PublishBot(ctx context.Context, hub model.EventBroadcaster, store botReader, event string, bot model.Bot, complete func(*model.Bot)) {
	if hub == nil {
		return
	}
	defer lockRecordEvent(bot.ID)()
	now, err := store.GetBot(context.WithoutCancel(ctx), bot.ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return
	case err != nil:
		now = bot
	}
	if complete != nil {
		complete(&now)
	}
	hub.Publish(model.SSEEvent{Type: event, PodID: now.PodID, BotID: now.ID, Payload: now})
}

func (e *Engine) publishBot(ctx context.Context, bot model.Bot) {
	PublishBot(ctx, e.deps.Hub, e.deps.Store, "bot_updated", bot, nil)
}
