package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// bothPods runs test with a plain Pod and with an encrypted one.
func bothPods(t *testing.T, test func(t *testing.T, s *SQLiteStore, pod model.Pod)) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted %v", encrypted), func(t *testing.T) {
			s := newTestStore(t)
			kr := vault.New()
			s.SetKeyring(kr)
			pod, err := s.CreatePod(context.Background(), model.Pod{Slug: "p", DisplayName: "P", Encrypted: encrypted, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
			if err != nil {
				t.Fatal(err)
			}
			if encrypted {
				kr.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
			}
			test(t, s, pod)
		})
	}
}

// checkPayload fails unless the event's payload says that its message is in the log
// under seq, keeps the rest, and is sealed if the Pod is encrypted.
func checkPayload(t *testing.T, s *SQLiteStore, pod model.Pod, botID string, seq int64) {
	t.Helper()
	var raw string
	if err := s.db.QueryRow(`SELECT payload_json FROM mailbox_events WHERE bot_id = ?`, botID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if vault.IsEncryptedPodText(raw) != pod.Encrypted {
		t.Errorf("stored payload %q, encrypted Pod: %v", raw, pod.Encrypted)
	}
	ev, err := s.ClaimNextMailbox(context.Background(), botID)
	if err != nil || ev == nil {
		t.Fatalf("claim = %v, %v", ev, err)
	}
	var p struct {
		Content  string      `json:"content"`
		Appended bool        `json:"already_appended"`
		Seq      int64       `json:"message_seq"`
		Other    json.Number `json:"other"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.Content != "<hi> & bye" || !p.Appended || p.Seq != seq || p.Other != "9007199254740993" {
		t.Errorf("payload = %s, want it marked with seq %d and otherwise unchanged", ev.Payload, seq)
	}
}

const testPayload = `{"content":"<hi> & bye","other":9007199254740993}`

func TestAppendMessageMarksItsEvent(t *testing.T) {
	bothPods(t, func(t *testing.T, s *SQLiteStore, pod model.Pod) {
		ctx := context.Background()
		bot := mustCreateBot(t, s, pod.ID, "b")
		ev, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, Payload: []byte(testPayload)})
		if err != nil {
			t.Fatal(err)
		}
		saved, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", Content: "hi", OfEvent: ev.ID})
		if err != nil {
			t.Fatal(err)
		}
		checkPayload(t, s, pod, bot.ID, saved.Seq)
		if _, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", Content: "hi", OfEvent: "gone"}); err == nil || len(logOf(t, s, bot.ID)) != 1 {
			t.Errorf("message of an event that is gone: %v, want an error and nothing stored", err)
		}
	})
}
