package actor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestEngineWaitConcurrentWakeRace verifies that concurrent SendUserMessage /
// wake() calls racing with cancel() + Engine.Wait() neither trigger a data
// race nor panic with "sync: WaitGroup is reused before previous Wait has
// returned".
func TestEngineWaitConcurrentWakeRace(t *testing.T) {
	store := newFakeStore()
	llm := newFakeLLM()
	eng := NewEngine(Deps{
		Cfg:       config.Config{MaxBotHops: 4},
		Store:     store,
		Sandbox:   newFakeSandbox(),
		LLM:       llm,
		Searcher:  &fakeSearcher{},
		Fetcher:   &fakeFetcher{},
		Skills:    &fakeSkills{},
		Blobs:     newFakeBlobs(),
		Compactor: &fakeCompactor{},
		Hub:       NewEventHub(),
	})
	pod := model.Pod{ID: "pod-wait", Slug: "wait", DisplayName: "wait"}
	if _, err := store.CreatePod(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	bot := model.Bot{ID: "bot-wait", PodID: pod.ID, Name: "w", Model: "w-model"}
	if _, err := store.CreateBot(context.Background(), bot); err != nil {
		t.Fatal(err)
	}
	llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		return model.ChatResponse{Content: "ok"}, true
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	stopSenders := make(chan struct{})
	var senders sync.WaitGroup
	for i := 0; i < 4; i++ {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for {
				select {
				case <-stopSenders:
					return
				default:
					_, _ = eng.SendUserMessage(context.Background(), bot.ID, "ryan", "ping")
					eng.wake(bot.ID)
				}
			}
		}()
	}

	cancel()
	eng.Wait()
	close(stopSenders)
	senders.Wait()

	// Post-Wait wake must remain a no-op (never re-adds to closed tracker).
	eng.wake(bot.ID)
}

// TestEngineWaitTimeoutBoundsShutdown verifies Engine.Wait returns within
// engineWaitTimeout even if an admitted goroutine is stuck.
func TestEngineWaitTimeoutBoundsShutdown(t *testing.T) {
	old := engineWaitTimeout
	engineWaitTimeout = 40 * time.Millisecond
	t.Cleanup(func() { engineWaitTimeout = old })

	eng := NewEngine(Deps{})
	if !eng.wg.TryAdd() {
		t.Fatal("expected TryAdd before Wait to succeed")
	}
	release := make(chan struct{})
	go func() {
		<-release
		eng.wg.Done()
	}()
	defer close(release)

	start := time.Now()
	eng.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Engine.Wait did not honor timeout bound (elapsed %s)", elapsed)
	}
	if eng.wg.TryAdd() {
		t.Fatal("TryAdd succeeded after Engine.Wait closed admission")
	}
}
