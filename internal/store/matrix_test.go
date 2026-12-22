package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Databases from before the bridge gain the message origin on open.
func TestMessageOriginMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ratchet.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "web"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", EventType: model.EventUserMessage, Content: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `ALTER TABLE messages DROP COLUMN origin`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", EventType: model.EventUserMessage, Content: "new", Origin: model.MessageOriginMatrix}); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessages(ctx, bot.ID, 0, 10)
	if err != nil || len(msgs) != 2 || msgs[0].Origin != "" || msgs[1].Origin != model.MessageOriginMatrix {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
}
