package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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
	// Longer than Open has it: what a loaded machine's disk takes is not the point here.
	if _, err := server.db.Exec(`PRAGMA busy_timeout = 60000`); err != nil {
		t.Fatal(err)
	}
	pod := mustCreatePod(t, server, "p")
	bot := mustCreateBot(t, server, pod.ID, "b")
	stop, done := make(chan struct{}), make(chan struct{})
	var written atomic.Int64
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			// It writes half of the time. SQLite does not queue those that wait for the
			// write lock, and beside one that never pauses they can wait in vain.
			at := time.Now()
			if _, err := server.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "zebra"}); err != nil {
				t.Errorf("the server's write failed: %v", err)
				return
			}
			time.Sleep(time.Since(at))
			written.Add(1)
		}
	}()
	version := schemaVersion(t, server)
	for i := 0; i < 40 || written.Load() < 40 && !t.Failed(); i++ {
		st, err := Open(path)
		if err != nil {
			t.Errorf("open %d: %v", i, err)
			continue
		}
		// The trigger of another version, replaced beside the writer by the next Open.
		if i%4 == 0 {
			if _, err := st.db.Exec(`PRAGMA busy_timeout = 60000; BEGIN IMMEDIATE; DROP TRIGGER messages_ai; ` + strings.Replace(searchTriggers[0].sql, "\tVALUES", "\t/* old */ VALUES", 1) + `; COMMIT`); err != nil {
				t.Errorf("old trigger: %v", err)
			}
		}
		st.Close()
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	<-done
	if schemaVersion(t, server) == version {
		t.Error("no trigger was replaced")
	}
	noIndexGaps(t, server, int(written.Load())) // before any repair by another Open
}

// Open replaces the triggers all at once: if one cannot be made, the old ones are still
// there, as they are for whoever writes in the meantime.
func TestSearchTriggersReplacedInOneTransaction(t *testing.T) {
	s := newTestStore(t)
	version := schemaVersion(t, s)
	old := searchTriggers
	defer func() { searchTriggers = old }()
	searchTriggers = slices.Clone(old)
	searchTriggers[len(old)-1].sql = `CREATE TRIGGER of nonsense`
	if err := s.syncSearchTriggers(context.Background()); err == nil {
		t.Fatal("a trigger that cannot be made was made")
	}
	searchTriggers = old
	if ok, err := searchTriggersInSync(context.Background(), s.db); !ok || err != nil {
		t.Errorf("the old triggers are gone (%v)", err)
	}
	if v := schemaVersion(t, s); v != version {
		t.Errorf("schema version %d, was %d", v, version)
	}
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
	for i := range lost {
		insertMsg(t, s, bot.ID, pod.ID, fmt.Sprintf("lost number%d", i))
	}
	insertMsg(t, s, bot.ID, pod.ID, "") // an empty message has a row too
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
	insertMsg(t, s, secretBot.ID, secret.ID, "plain text of an encrypted Pod")
	insertMsg(t, s, secretBot.ID, pod.ID, "plain text of a bot in an encrypted Pod")
	insertMsg(t, s, bot.ID, secret.ID, "plain text in an encrypted Pod of a bot elsewhere")
	insertMsg(t, s, secretBot.ID, secret.ID, "enc:v1:abc")
	insertMsg(t, s, bot.ID, pod.ID, "enc:v1:abc")
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts`); n != lost+2 {
		t.Errorf("%d in the search index, want %d", n, lost+2)
	}
	if added, removed, err := s.repairSearchIndex(ctx); added != 0 || removed != 0 || err != nil {
		t.Errorf("a repair with nothing to index: %d, %d, %v", added, removed, err)
	}
}

// A batch of the repair ends at a number of bytes too, so that large messages do not
// keep a running server from writing for long.
func TestRepairBatchesAreBoundedByBytes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	if _, err := s.db.Exec(`DROP TRIGGER messages_ai; DROP TRIGGER messages_ad`); err != nil {
		t.Fatal(err)
	}
	// Four of a third of the bound, one above it, and a small one: seq 1 to 6.
	const third = repairBatchBytes / 3
	for _, size := range []int{third, third, third, third, 2 * repairBatchBytes, 1} {
		appendMsg(t, s, bot.ID, pod.ID, strings.Repeat("a ", size)[:size])
	}
	ends := func(find string) (ends []int64) {
		t.Helper()
		for after := int64(0); ; {
			last, err := s.repairBatchEnd(ctx, find, after)
			if err != nil {
				t.Fatal(err)
			}
			if last == after {
				return ends
			}
			ends, after = append(ends, last), last
		}
	}
	want := []int64{3, 4, 5, 6}
	if got := ends(findUnindexed); !slices.Equal(got, want) {
		t.Errorf("batches to add end at %v, want %v", got, want)
	}
	if added, _, err := s.repairSearchIndex(ctx); added != 6 || err != nil {
		t.Fatalf("%d added, %v", added, err)
	}
	noIndexGaps(t, s, 6)
	if _, err := s.db.Exec(`DELETE FROM messages`); err != nil {
		t.Fatal(err)
	}
	if got := ends(findIndexedWithoutMessage); !slices.Equal(got, want) {
		t.Errorf("batches to remove end at %v, want %v", got, want)
	}
	if _, removed, err := s.repairSearchIndex(ctx); removed != 6 || err != nil {
		t.Fatalf("%d removed, %v", removed, err)
	}
	noIndexGaps(t, s, 0)
}

// insertMsg stores a message as it is, also one that AppendMessage refuses because the
// Pod is locked.
func insertMsg(t *testing.T, s *SQLiteStore, botID, podID, content string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO messages (bot_id, pod_id, role, content) VALUES (?, ?, 'user', ?)`, botID, podID, content); err != nil {
		t.Fatal(err)
	}
}

// Neither the text of an encrypted Pod nor ciphertext gets into the search index, by an
// insert or by an update.
func TestSearchTriggersKeepEncryptedPodsOut(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	secret, err := s.CreatePod(ctx, model.Pod{Slug: "secret", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	secretBot := mustCreateBot(t, s, secret.ID, "sb")
	for _, c := range []struct {
		name, bot, pod, content string
		want                    int
	}{
		{"plain text", bot.ID, pod.ID, "zebra", 1},
		{"ciphertext", bot.ID, pod.ID, "enc:v1:zebra", 0},
		{"plain text of an encrypted Pod", secretBot.ID, secret.ID, "zebra", 0},
		{"ciphertext of an encrypted Pod", secretBot.ID, secret.ID, "enc:v1:zebra", 0},
	} {
		check := func(how string) {
			t.Helper()
			if n := countRows(t, s, `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra'`); n != c.want {
				t.Errorf("%s, %s: %d in the search index, want %d", c.name, how, n, c.want)
			}
			if _, err := s.db.Exec(`DELETE FROM messages; DELETE FROM messages_fts`); err != nil {
				t.Fatal(err)
			}
		}
		insertMsg(t, s, c.bot, c.pod, c.content)
		check("inserted")
		insertMsg(t, s, c.bot, c.pod, "before")
		if _, err := s.db.Exec(`UPDATE messages SET content = ?`, c.content); err != nil {
			t.Fatal(err)
		}
		check("updated")
	}
}

// Versions before the triggers of today put the text of encrypted Pods into the index.
func TestOpenScrubsEncryptedPodsFromSearchIndex(t *testing.T) {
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
	appendMsg(t, s, bot.ID, pod.ID, "zebra")
	insertMsg(t, s, secretBot.ID, secret.ID, "zebra")
	insertMsg(t, s, bot.ID, secret.ID, "zebra") // of a bot elsewhere
	if _, err := s.db.Exec(`INSERT INTO messages_fts(rowid, content, bot_id, seq)
		SELECT seq, content, bot_id, seq FROM messages WHERE pod_id = ?`, secret.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra'`); n != 3 {
		t.Fatalf("%d in the search index before Open, want 3", n)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts WHERE bot_id = ?`, bot.ID); n != 1 {
		t.Errorf("%d of the plain Pod in the search index, want 1", n)
	}
	if n := countRows(t, s, `SELECT count(*) FROM messages_fts`); n != 1 {
		t.Errorf("%d in the search index, want 1: the text of an encrypted Pod is still there", n)
	}
}
