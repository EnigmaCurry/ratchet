package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func schemaVersion(t *testing.T, s *SQLiteStore) int { return countRows(t, s, `PRAGMA schema_version`) }

// noIndexGaps checks that each message is in the search index once, and nothing else.
func noIndexGaps(t *testing.T, s *SQLiteStore, messages int) {
	t.Helper()
	if n := countRows(t, s, `SELECT count(*) FROM messages`); n != messages {
		t.Errorf("%d messages, want %d", n, messages)
	}
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts`); n != messages {
		t.Errorf("%d in the search index, want %d", n, messages)
	}
	if n := countRows(t, s, `SELECT count(*) FROM messages m JOIN messages_fts f ON f.rowid = m.seq AND f.content = m.content AND f.bot_id = m.bot_id AND f.seq = m.seq`); n != messages {
		t.Errorf("%d messages are in the search index as they are, want %d", n, messages)
	}
	if _, err := s.db.Exec(`INSERT INTO messages_fts(messages_fts) VALUES ('integrity-check')`); err != nil {
		t.Errorf("the search index is broken: %v", err)
	}
}

// A server writes all the time while others open the database.
func TestOpenBesideWriterLosesNoSearchEntries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	server, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	pod := mustCreatePod(t, server, "p")
	bot := mustCreateBot(t, server, pod.ID, "b")
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { done <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := server.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "zebra"}); err != nil {
				t.Errorf("the server's write failed: %v", err)
				return
			}
			n++
		}
	}()
	version := schemaVersion(t, server)
	opened := 0
	for i := range 40 {
		st, err := Open(path)
		if err != nil {
			// migrateMatrixMXIDs can find the database locked; that loses nothing.
			if !strings.Contains(err.Error(), "SQLITE_BUSY") {
				t.Errorf("open %d: %v", i, err)
			}
			continue
		}
		opened++
		// The trigger of another version, replaced beside the writer by the next Open.
		if i%4 == 0 {
			if _, err := st.db.Exec(`BEGIN IMMEDIATE; DROP TRIGGER messages_ai; ` + strings.Replace(searchTriggers[0].sql, "\tVALUES", "\t/* old */ VALUES", 1) + `; COMMIT`); err != nil {
				t.Errorf("old trigger: %v", err)
			}
		}
		st.Close()
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	n := <-done
	if n < 40 || opened < 20 {
		t.Fatalf("%d messages beside %d opens: that tests nothing", n, opened)
	}
	if schemaVersion(t, server) == version {
		t.Error("no trigger was replaced")
	}
	noIndexGaps(t, server, n) // before any repair by another Open
}

// Open leaves triggers alone that are right already, and replaces others.
func TestOpenSearchTriggers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	open := func() *SQLiteStore {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	version := schemaVersion(t, s)
	s.Close()
	s = open()
	if v := schemaVersion(t, s); v != version {
		t.Errorf("a second Open changed the schema: version %d, was %d", v, version)
	}

	// The text that earlier versions gave SQLite: the same triggers.
	for _, trg := range searchTriggers {
		if _, err := s.db.Exec(`DROP TRIGGER ` + trg.name + `; ` + strings.Replace(trg.sql, "CREATE TRIGGER", "CREATE TRIGGER IF NOT EXISTS", 1) + `;`); err != nil {
			t.Fatal(err)
		}
	}
	version = schemaVersion(t, s)
	s.Close()
	s = open()
	if v := schemaVersion(t, s); v != version {
		t.Errorf("triggers of the version before were made anew: version %d, was %d", v, version)
	}

	for name, change := range map[string]string{
		"from before encrypted Pods": `DROP TRIGGER messages_ai; CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, content, bot_id, seq) VALUES (new.seq, new.content, new.bot_id, new.seq); END`,
		"for a contentless index": `DROP TRIGGER messages_ad; CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content, bot_id, seq) VALUES ('delete', old.seq, old.content, old.bot_id, old.seq); END`,
		"missing": `DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au`,
	} {
		if _, err := s.db.Exec(change); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = open()
		if ok, err := searchTriggersInSync(context.Background(), s.db); !ok || err != nil {
			t.Errorf("%s: not replaced (%v)", name, err)
		}
	}
	defer s.Close()
	appendMsg(t, s, bot.ID, pod.ID, "one")
	noIndexGaps(t, s, 1)
}

func TestOpenRepairsSearchIndex(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	secret, err := s.CreatePod(ctx, model.Pod{Slug: "secret", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	secretBot := mustCreateBot(t, s, secret.ID, "sb")
	appendMsg(t, s, bot.ID, pod.ID, "indexed kept")
	appendMsg(t, s, bot.ID, pod.ID, "indexed deleted")
	// What a server wrote while the triggers were gone, more than one batch of it.
	const lost = 2*repairBatch + 3
	if _, err := s.db.Exec(`DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au;
		DELETE FROM messages WHERE content = 'indexed deleted'`); err != nil {
		t.Fatal(err)
	}
	insert := func(botID, podID, content string) {
		t.Helper()
		if _, err := s.db.Exec(`INSERT INTO messages (bot_id, pod_id, role, content) VALUES (?, ?, 'user', ?)`, botID, podID, content); err != nil {
			t.Fatal(err)
		}
	}
	for i := range lost {
		insert(bot.ID, pod.ID, fmt.Sprintf("lost number%d", i))
	}
	insert(bot.ID, pod.ID, "") // an empty message has a row too
	s.Close()

	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	noIndexGaps(t, s, lost+2)
	for _, word := range []string{"number0", fmt.Sprint("number", lost-1), "kept"} {
		if hits, err := s.SearchMessagesFTS(ctx, bot.ID, word, 10); err != nil || len(hits) != 1 {
			t.Errorf("search for %s: %d hits, %v", word, len(hits), err)
		}
	}
	if added, removed, err := s.repairSearchIndex(ctx); added != 0 || removed != 0 || err != nil {
		t.Errorf("a second repair: %d, %d, %v", added, removed, err)
	}

	// Never what is encrypted, or should be.
	if _, err := s.db.Exec(`DROP TRIGGER messages_ai`); err != nil {
		t.Fatal(err)
	}
	insert(secretBot.ID, secret.ID, "plain text of an encrypted Pod")
	insert(secretBot.ID, secret.ID, "enc:v1:abc")
	insert(bot.ID, pod.ID, "enc:v1:abc")
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts`); n != lost+2 {
		t.Errorf("%d in the search index, want %d", n, lost+2)
	}
}
