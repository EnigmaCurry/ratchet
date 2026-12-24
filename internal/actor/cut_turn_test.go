package actor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func countMessages(msgs []model.Message, text string) (n int) {
	for _, m := range msgs {
		n += strings.Count(m.Content, text)
	}
	return n
}

// TestResumedMessageStoredOnce: a message that waited for "resume hops" is put in the
// log by the turn that takes it in. If that turn is cut, by a restart or by an archive
// that fails, the message is not put there again, and the bot acts on it once more
// only.
func TestResumedMessageStoredOnce(t *testing.T) {
	const text = "PLEASE-DO-IT"
	for _, how := range []string{"restart", "failed archive"} {
		for _, when := range []string{"starts the turn", "comes midway"} {
			t.Run(how+", "+when, func(t *testing.T) {
				ctx := context.Background()
				h, bot := newArchiveHarness(t)
				pod, _ := h.st.GetPod(ctx, bot.PodID)
				eng := h.newEngine()
				stop := startEngine(t, eng)
				resume := func() {
					if err := eng.pauseHop(ctx, pod, bot, deliverSpec{eventType: model.EventBotMessage, content: text, sender: "peer", chainID: newChainID()}, 13); err != nil {
						t.Error(err)
					}
					if _, err := eng.ResumeBotHops(ctx, bot.ID); err != nil {
						t.Error(err)
					}
				}
				seen, goOn := make(chan struct{}), make(chan struct{})
				h.llm.onCall = func(call int, req model.ChatRequest) {
					switch {
					case when == "comes midway" && call == 1:
						resume()
					case call == 1 || when == "comes midway" && call == 2:
						close(seen)
						<-goOn
					}
				}
				if when == "comes midway" {
					h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}}
					if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
						t.Fatal(err)
					}
				} else {
					resume()
				}
				<-seen
				if n := countMessages(h.log(t, bot.ID), text); n != 1 {
					t.Fatalf("the message is %d times in the log of the turn that has it", n)
				}
				before := h.llm.requestCount()
				if how == "restart" {
					time.AfterFunc(20*time.Millisecond, func() { close(goOn) })
					stop()
					eng = h.newEngine()
					startEngine(t, eng)
				} else {
					release := eng.EndBot(bot.ID)
					close(goOn)
					release() // the archive was not stored
				}
				waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Content == "done" }, "the answer")
				waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
				h.noQueued(t, bot.ID)
				if n := countMessages(h.log(t, bot.ID), text); n != 1 {
					t.Errorf("the message is %d times in the log, want once", n)
				}
				reqs := h.llm.requestsFor("m")[before:]
				if len(reqs) != 1 {
					t.Fatalf("%d calls of the model after the cut, want 1", len(reqs))
				}
				n := 0
				for _, m := range reqs[0].Messages {
					n += strings.Count(m.Content, text)
				}
				if n != 1 {
					t.Errorf("the model gets the message %d times, want once", n)
				}
			})
		}
	}
}
