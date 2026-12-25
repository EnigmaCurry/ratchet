package actor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestArchiveAnswersPeer: a bot that has asked another one hears that this was archived
// before it answered, and goes on. After a restart, too.
func TestArchiveAnswersPeer(t *testing.T) {
	const note = `Bot "b" was archived before it was done`
	for _, restart := range []bool{false, true} {
		ctx := context.Background()
		h, bot := newArchiveHarness(t)
		peer, err := h.st.CreateBot(ctx, model.Bot{PodID: bot.PodID, Name: "peer", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		works, heard := make(chan struct{}, 1), make(chan struct{}, 4)
		block, asked := make(chan struct{}), false
		h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
			last := req.Messages[len(req.Messages)-1]
			switch {
			case req.BotID == bot.ID:
				works <- struct{}{}
				<-block
				return model.ChatResponse{Content: "late"}, true
			case !asked:
				asked = true
				return model.ChatResponse{ToolCalls: []model.ToolCall{toolCall("send_bot_message", `{"to_bot":"b","message":"please"}`)}}, true
			case strings.Contains(last.Content, note):
				heard <- struct{}{}
				return model.ChatResponse{Content: "I hear"}, true
			}
			return model.ChatResponse{Content: "I wait"}, true
		}
		eng := h.newEngine()
		stop := startEngine(t, eng)
		if _, err := eng.SendUserMessage(ctx, peer.ID, "ryan", "ask b"); err != nil {
			t.Fatal(err)
		}
		<-works
		waitFor(t, func() bool { return !h.isRunning(eng, peer.ID) }, "the peer to wait")
		release := eng.EndBot(bot.ID)
		archiveBot(t, h.st, bot.ID, true)
		release()
		close(block)
		if restart {
			stop()
			eng = h.newEngine()
			startEngine(t, eng)
		} else {
			eng.WakePendingForPod(ctx, bot.PodID)
		}
		waitFor(t, func() bool { l := h.log(t, peer.ID); return l[len(l)-1].Content == "I hear" }, "the peer to go on")
		waitFor(t, func() bool { return !h.isRunning(eng, peer.ID) }, "its turn to end")
		if n := countMessages(h.log(t, peer.ID), note); n != 1 || len(heard) != 1 {
			t.Errorf("restart %v: the peer is told %d times, and answers %d times", restart, n, len(heard))
		}
		if n := countMessages(h.log(t, bot.ID), "late"); n != 0 {
			t.Errorf("restart %v: the archived bot answers", restart)
		}
		h.noQueued(t, peer.ID)
	}
}

// startArchiveStore archives the bot of a task between the task's storing and its start.
type startArchiveStore struct {
	*store.SQLiteStore
	t     *testing.T
	botID string
}

func (s *startArchiveStore) RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error {
	archiveBot(s.t, s.SQLiteStore, s.botID, true)
	return s.SQLiteStore.RecordTaskChain(ctx, chainID, taskID, podID)
}

// TestArchiveBeforeTaskStarts: a task that a bot started, and whose first message comes too
// late, is closed. One of the user's stays as it is.
func TestArchiveBeforeTaskStarts(t *testing.T) {
	for _, c := range []struct {
		name, mode string
		hop        int
		closed     bool
	}{
		{"one-off", model.TaskModeOneOff, 1, true},
		{"open-ended", model.TaskModeOpenEnded, 1, false},
		{"user's", model.TaskModeOneOff, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h, bot := newArchiveHarness(t)
			eng := h.newEngine()
			eng.deps.Store = &startArchiveStore{h.st, t, bot.ID}
			task, err := eng.CreateTaskWithMode(ctx, bot.ID, "t", "d", "do it", c.mode, c.hop)
			if !errors.Is(err, model.ErrBotArchived) {
				t.Fatalf("started all the same: %v", err)
			}
			got, err := h.st.GetBot(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if closed := got.TaskStatus == model.TaskStatusClosed; closed != c.closed || closed != (got.TaskResult == model.ArchivedTaskResult) {
				t.Errorf("closed: %v, want %v; result %q", closed, c.closed, got.TaskResult)
			}
			want := 0
			if c.closed {
				want = 1
			}
			for _, id := range []string{bot.ID, task.ID} {
				if n := countMessages(h.log(t, id), model.ArchivedTaskResult); n != want {
					t.Errorf("the log shows the end %d times, want %d", n, want)
				}
			}
			h.noQueued(t, task.ID)
		})
	}
}

// TestArchiveAnswersPeerAtHopLimit: a message that was parked at the hop limit is answered
// at the hop of the turn that sent it. That turn still runs, and sends nothing further.
func TestArchiveAnswersPeerAtHopLimit(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	newBot := func(name string) model.Bot {
		b, err := h.st.CreateBot(ctx, model.Bot{PodID: bot.PodID, Name: name, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	peer, third := newBot("peer"), newBot("third")
	h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		to := "b"
		switch last := req.Messages[len(req.Messages)-1]; {
		case last.Role == "tool":
			return model.ChatResponse{Content: "sent"}, true
		case strings.Contains(last.Content, "was archived before"):
			to = "third"
		}
		return model.ChatResponse{ToolCalls: []model.ToolCall{toolCall("send_bot_message", `{"to_bot":"`+to+`","message":"please"}`)}}, true
	}
	eng := h.newEngine()
	limit := eng.maxHops()
	if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: peer.ID, EventType: model.EventBotMessage, ChainID: "c", HopCount: limit, Payload: []byte(`{"content":"ask b"}`)}); err != nil {
		t.Fatal(err)
	}
	startEngine(t, eng)
	parked := func(id string) bool {
		evs, err := h.st.ListPausedMailbox(ctx, id)
		return err == nil && len(evs) == 1 && evs[0].HopCount == limit+1
	}
	waitFor(t, func() bool { return parked(bot.ID) && !h.isRunning(eng, peer.ID) }, "the message to be parked")
	eng.EndBot(bot.ID)()
	archiveBot(t, h.st, bot.ID, true)
	eng.WakePendingForPod(ctx, bot.PodID)
	waitFor(t, func() bool { return parked(third.ID) && !h.isRunning(eng, peer.ID) }, "the peer to go on, and its next message to be parked")
	for _, m := range h.log(t, peer.ID) {
		if m.HopCount > limit {
			t.Errorf("a message at hop %d of %d: %+v", m.HopCount, limit, m)
		}
	}
	h.noQueued(t, peer.ID)
}
