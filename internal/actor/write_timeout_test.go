package actor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// deadlineStore notes how long the writes of an admission may take at least.
type deadlineStore struct {
	*fakeStore
	leftMu sync.Mutex
	left   map[string]time.Duration
}

func (s *deadlineStore) note(ctx context.Context, name string) {
	if d, ok := ctx.Deadline(); ok {
		s.leftMu.Lock()
		defer s.leftMu.Unlock()
		if left, ok := s.left[name]; !ok || time.Until(d) < left {
			s.left[name] = time.Until(d)
		}
	}
}

func (s *deadlineStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	s.note(ctx, "append")
	return s.fakeStore.AppendMessage(ctx, m)
}

func (s *deadlineStore) UpdateMailboxStatus(ctx context.Context, id, status string) error {
	if status == model.MailboxPending {
		s.note(ctx, "promote")
	}
	return s.fakeStore.UpdateMailboxStatus(ctx, id, status)
}

func (s *deadlineStore) DeleteAdmittingMailboxEvent(ctx context.Context, id string) error {
	s.note(ctx, "delete")
	return s.fakeStore.DeleteAdmittingMailboxEvent(ctx, id)
}

// The writes that take a message in give the store the time to wait for another process:
// one that fails leaves a message without an event, or an event without a message.
func TestAdmissionOutwaitsTheStore(t *testing.T) {
	st := &deadlineStore{fakeStore: newFakeStore(), left: map[string]time.Duration{}}
	e := NewEngine(Deps{Cfg: config.Config{MaxBotHops: 12}, Store: st, Sandbox: newFakeSandbox(), LLM: newFakeLLM(),
		Searcher: &fakeSearcher{}, Fetcher: &fakeFetcher{}, Skills: &fakeSkills{}, Blobs: newFakeBlobs(), Compactor: &fakeCompactor{}, Hub: NewEventHub()})
	ctx := context.Background()
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b", PodID: "p", Name: "b"}); err != nil {
		t.Fatal(err)
	}
	wh := model.Webhook{ID: "w", PodID: "p", TargetBotID: "b", Enabled: true}
	// Neither the message nor the removal of its event works, so the next try removes it.
	st.failNextAppend, st.failNextDeleteAdmit = errors.New("no"), errors.New("no")
	if _, err := e.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "1"}, `{}`, ""); err == nil {
		t.Fatal("a message that was not stored was taken in")
	}
	if _, err := e.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "1"}, `{}`, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.mailbox["b"]) == 1 && st.mailbox["b"][0].Status == model.MailboxDone
	}, "the turn")
	st.leftMu.Lock()
	defer st.leftMu.Unlock()
	for _, name := range []string{"append", "promote", "delete"} {
		if d := st.left[name]; d <= model.StoreBusyTimeout {
			t.Errorf("%s: %v left, and the store waits %v", name, d, model.StoreBusyTimeout)
		}
	}
}
