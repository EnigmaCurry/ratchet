package actor

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// savedMeanwhile is a store whose record is saved again right after its first read, by
// someone who sends an event too.
type savedMeanwhile struct {
	saved  int
	others func()
}

func (s *savedMeanwhile) read() string {
	saved := strconv.Itoa(s.saved)
	if s.others != nil {
		others := s.others
		s.others = nil
		s.saved++
		done := make(chan struct{})
		go func() { others(); close(done) }()
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond): // they wait for this event
		}
	}
	return saved
}

func (s *savedMeanwhile) GetPod(context.Context, string) (model.Pod, error) {
	return model.Pod{ID: "p", DisplayName: s.read()}, nil
}

func (s *savedMeanwhile) GetBot(context.Context, string) (model.Bot, error) {
	return model.Bot{ID: "b", PodID: "p", DisplayName: s.read()}, nil
}

// TestReadAndEventAreOneStep: what is read for an event is sent before anyone can read a
// newer record and send that.
func TestReadAndEventAreOneStep(t *testing.T) {
	for _, publish := range []func(*EventHub, *savedMeanwhile){
		func(h *EventHub, s *savedMeanwhile) { PublishPod(t.Context(), h, s, model.Pod{ID: "p"}, nil) },
		func(h *EventHub, s *savedMeanwhile) {
			PublishBot(t.Context(), h, s, "bot_updated", model.Bot{ID: "b"}, nil)
		},
	} {
		hub, st, sent := NewEventHub(), &savedMeanwhile{}, make(chan struct{})
		events, stop := hub.Subscribe()
		st.others = func() { publish(hub, st); close(sent) }
		publish(hub, st)
		<-sent
		var names []string
		for len(events) > 0 {
			switch v := (<-events).Payload.(type) {
			case model.Pod:
				names = append(names, v.DisplayName)
			case model.Bot:
				names = append(names, v.DisplayName)
			}
		}
		stop()
		if !slices.Equal(names, []string{"0", "1"}) {
			t.Errorf("events with %v", names)
		}
		if n := len(recordEvents.byID); n != 0 {
			t.Errorf("%d locks are kept", n)
		}
	}
}
