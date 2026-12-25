package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// fillEveryTable puts a row in each table that has a parent, for the Pod podID with the
// bot podID-bot and its task podID-task, and rows of both where a bot is the parent.
// It takes the tables from the schema, so that a new one is not forgotten.
func fillEveryTable(t *testing.T, db *sql.DB, links map[string][]rowLink, podID string) {
	t.Helper()
	insert := func(table, id string, set map[string]string) {
		t.Helper()
		rows, err := db.Query(`SELECT name, type FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL OR name = 'id' AND type = 'TEXT'`, table)
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]string{}
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				t.Fatal(err)
			}
			values[name] = "1"
			if typ == "TEXT" {
				values[name] = id
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if table == "task_chains" {
			values["chain_id"] = id
		}
		for k, v := range set {
			values[k] = v
		}
		var names, marks []string
		var args []any
		for k, v := range values {
			names, marks, args = append(names, k), append(marks, "?"), append(args, v)
		}
		if _, err := db.Exec(`INSERT INTO `+table+` (`+strings.Join(names, ",")+`) VALUES (`+strings.Join(marks, ",")+`)`, args...); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	insert("pods", podID, nil)
	insert("users", podID+"-user", nil)
	insert("bots", podID+"-bot", map[string]string{"pod_id": podID, "name": "b"})
	insert("bots", podID+"-task", map[string]string{"pod_id": podID, "name": "b--t1", "kind": "task", "parent_bot_id": podID + "-bot"})
	for table, ls := range links {
		if table == "bots" {
			continue
		}
		for _, bot := range []string{"-bot", "-task"} {
			set, hasBot := map[string]string{}, false
			for _, l := range ls {
				switch l.parent {
				case "pods":
					set[l.column] = podID
				case "bots":
					set[l.column], hasBot = podID+bot, true
				case "users":
					set[l.column] = podID + "-user"
				default:
					set[l.column] = podID + "-bot-" + l.parent
				}
			}
			if hasBot || bot == "-bot" {
				insert(table, podID+bot+"-"+table, set)
			}
		}
	}
}

func orphanFixture(t *testing.T) (*SQLiteStore, *sql.DB, map[string][]rowLink) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	db, err := sql.Open("sqlite", path) // without foreign keys
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	links, skipped, err := rowLinks(context.Background(), tx)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("skipped %q, %v", skipped, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	fillEveryTable(t, db, links, "kept")
	fillEveryTable(t, db, links, "gone")
	return s, db, links
}

func findOrphans(t *testing.T, s *SQLiteStore) []OrphanRows {
	t.Helper()
	found, _, err := s.FindOrphanRows(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestFindOrphanRowsOfPod(t *testing.T) {
	s, db, _ := orphanFixture(t)
	if found := findOrphans(t, s); len(found) != 0 {
		t.Fatalf("nothing is deleted, found %+v", found)
	}
	mustExec(t, db, `UPDATE messages SET sender_pod_id = 'gone' WHERE bot_id = 'kept-task'`)
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
	want := []OrphanRows{}
	for _, c := range []struct {
		table string
		rows  int
	}{
		{"bash_approvals", 2}, {"bot_budget_pauses", 2}, {"bots", 2}, {"cached_bot_memory", 2}, {"cached_pod_skills", 1},
		{"checkpoints", 2}, {"mailbox_events", 2}, {"matrix_pods", 1}, {"matrix_rooms", 2}, {"messages", 2}, {"pod_boot_files", 1},
		{"pod_members", 1}, {"pod_preview_bookmarks", 1}, {"schedules", 2}, {"skill_sources", 1}, {"speech_events", 2},
		{"task_chains", 2}, {"webhooks", 2},
	} {
		want = append(want, OrphanRows{Table: c.table, Rows: c.rows, Parent: "pods", Parents: 1})
		if c.table == "messages" {
			want = append(want, OrphanRows{Table: "messages", Rows: 1, Parent: "pods", Parents: 1, Sender: true})
		}
	}
	found := findOrphans(t, s)
	if !reflect.DeepEqual(found, want) {
		t.Errorf("found\n%+v\nwant\n%+v", found, want)
	}

	// SQLite's own check finds no row more.
	count := map[string]int{}
	for _, o := range found {
		count[o.Table] += o.Rows
	}
	rows, err := db.Query(`SELECT "table", count(DISTINCT rowid) FROM pragma_foreign_key_check GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := 0
	for rows.Next() {
		var table string
		var n int
		if err := rows.Scan(&table, &n); err != nil {
			t.Fatal(err)
		}
		if tables++; n > count[table] {
			t.Errorf("%s: SQLite finds %d rows, we %d", table, n, count[table])
		}
	}
	if err := rows.Err(); err != nil || tables < 10 {
		t.Errorf("SQLite finds rows in %d tables, %v", tables, err)
	}
}

// The parent that a row counts for: the bot if only that is gone, the Pod if both are.
func TestFindOrphanRowsOfBotAndOthers(t *testing.T) {
	s, db, _ := orphanFixture(t)
	mustExec(t, db, `DELETE FROM bots WHERE id = 'gone-bot'`)
	of := func(parent string) map[string]int {
		out := map[string]int{}
		for _, o := range findOrphans(t, s) {
			if o.Parent == parent {
				out[o.Table] = o.Rows
			}
		}
		return out
	}
	if got := of("bots"); got["bots"] != 1 || got["messages"] != 2 || got["schedules"] != 2 || got["matrix_rooms"] != 2 || got["pod_members"] != 0 {
		t.Errorf("without the bot: %v; want its task, and the rows of both", got)
	}
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
	if got := of("pods"); got["messages"] != 2 || got["bots"] != 1 || got["pod_members"] != 1 {
		t.Errorf("without the Pod too: %v of the Pod", got)
	}

	mustExec(t, db, `DELETE FROM llm_endpoints WHERE id = 'gone-bot-llm_endpoints'`)
	if got := of("llm_endpoints"); got["llm_models"] != 1 || got["user_llm_grants"] != 1 {
		t.Errorf("without the endpoint: %v, want its model and the grant of that", got)
	}
	mustExec(t, db, `UPDATE bots SET parent_bot_id = id WHERE id = 'kept-task'`) // a loop
	findOrphans(t, s)
}

// Keys that Ratchet's schema does not have yet: each is followed as declared, or skipped.
func TestFindOrphanRowsOddKeys(t *testing.T) {
	s, db, _ := orphanFixture(t)
	for _, q := range []string{
		// To a column other than id, to the primary key without its name, through a
		// table with quotes in its name, and to a table and column in another case.
		`CREATE TABLE par (id TEXT PRIMARY KEY, code TEXT UNIQUE, pod_id TEXT REFERENCES pods(id))`,
		`INSERT INTO par VALUES ('i1', 'c1', 'kept'), ('i2', 'c2', 'gone')`,
		`CREATE TABLE by_code (code TEXT REFERENCES PAR(CODE))`,
		`INSERT INTO by_code VALUES ('c1'), ('c2'), ('i1'), (NULL)`,
		`CREATE TABLE natural (code TEXT PRIMARY KEY, id TEXT)`,
		`INSERT INTO natural VALUES ('n1', 'x')`,
		`CREATE TABLE by_default (code TEXT REFERENCES natural)`,
		`INSERT INTO by_default VALUES ('n1'), ('x')`,
		`CREATE TABLE "a""b" ("c""d" TEXT PRIMARY KEY REFERENCES pods(id))`,
		`INSERT INTO "a""b" VALUES ('kept'), ('gone')`,
		`CREATE TABLE below_quotes (ab TEXT REFERENCES "a""b"("c""d"))`,
		`INSERT INTO below_quotes VALUES ('kept'), ('gone')`,
		// The bot is said to be missing, not the user.
		`CREATE TABLE both (user_id TEXT REFERENCES users(id), bot_id TEXT REFERENCES bots(id))`,
		`INSERT INTO both VALUES ('no-user', 'no-bot')`,
		// Skipped. No row lacks its parent, but each looks so if compared as text by id.
		`CREATE TABLE two (id TEXT, a TEXT, b TEXT, PRIMARY KEY (a, b))`,
		`INSERT INTO two VALUES ('x', 'a1', 'b1')`,
		`CREATE TABLE skip_composite (a TEXT, b TEXT, bot_id TEXT REFERENCES bots(id), FOREIGN KEY (a, b) REFERENCES two(a, b))`,
		`INSERT INTO skip_composite VALUES ('a1', 'b1', 'kept-bot'), ('a1', 'b1', 'no-bot')`,
		`CREATE TABLE skip_composite_default (a TEXT, b TEXT, FOREIGN KEY (a, b) REFERENCES two)`,
		`INSERT INTO skip_composite_default VALUES ('a1', 'b1')`,
		`CREATE TABLE nocase (id TEXT COLLATE NOCASE PRIMARY KEY)`,
		`INSERT INTO nocase VALUES ('abc')`,
		`CREATE TABLE skip_nocase (n TEXT REFERENCES nocase(id))`,
		`INSERT INTO skip_nocase VALUES ('ABC')`,
		`CREATE TABLE number (id INTEGER PRIMARY KEY)`,
		`INSERT INTO number VALUES (1)`,
		`CREATE TABLE skip_type (n TEXT REFERENCES number(id))`,
		`INSERT INTO skip_type VALUES ('01')`,
	} {
		mustExec(t, db, q)
	}
	rows, err := db.Query(`SELECT "table" FROM pragma_foreign_key_check WHERE "table" LIKE 'skip_%' AND parent <> 'bots'`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Error("SQLite finds a row without its parent in a table made to have none")
	}
	rows.Close()
	// Not even the parent table, or its column, is there, or the primary key has a column
	// more. SQLite's own check fails for the last two.
	mustExec(t, db, `CREATE TABLE skip_no_table (n TEXT REFERENCES nowhere(id))`)
	mustExec(t, db, `INSERT INTO skip_no_table VALUES ('1')`)
	mustExec(t, db, `CREATE TABLE skip_no_column (n TEXT REFERENCES natural(absent))`)
	mustExec(t, db, `INSERT INTO skip_no_column VALUES ('1')`)
	mustExec(t, db, `CREATE TABLE skip_part (a TEXT REFERENCES two)`)
	mustExec(t, db, `INSERT INTO skip_part VALUES ('1')`)
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)

	found, skipped, err := s.FindOrphanRows(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range found {
		got[o.Table] += fmt.Sprintf("%d of %d %s;", o.Rows, o.Parents, o.Parent)
	}
	for table, want := range map[string]string{
		"par": "1 of 1 pods;", "by_code": "1 of 1 par;1 of 1 pods;", "by_default": "1 of 1 natural;", `a"b`: "1 of 1 pods;", "below_quotes": "1 of 1 pods;",
		"both": "1 of 1 bots;", "skip_composite": "1 of 1 bots;", "skip_composite_default": "", "skip_nocase": "", "skip_type": "", "skip_no_table": "", "skip_no_column": "", "skip_part": "",
	} {
		if got[table] != want {
			t.Errorf("%s: %q, want %q", table, got[table], want)
		}
	}
	if want := []string{"skip_composite", "skip_composite_default", "skip_no_column", "skip_no_table", "skip_nocase", "skip_part", "skip_type"}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped %q, want %q", skipped, want)
	}
}

// Open keeps the left-over messages of a deleted bot whose Pod exists out of the search
// index, and takes out what an older version put there.
func TestSearchFindsNoMessagesOfDeletedBot(t *testing.T) {
	ctx := context.Background()
	s, db, _ := orphanFixture(t)
	mustExec(t, db, `UPDATE messages SET content = 'zebra'`)
	mustExec(t, db, `DELETE FROM bots WHERE id = 'gone-bot'`)
	indexed := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra' AND bot_id = 'gone-bot'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(when string, wantAdded, wantRemoved int64) {
		t.Helper()
		added, removed, err := s.repairSearchIndex(ctx)
		if err != nil || added != wantAdded || removed != wantRemoved {
			t.Errorf("%s: %d added, %d removed, %v; want %d and %d", when, added, removed, err, wantAdded, wantRemoved)
		}
		if n := indexed(); n != 0 {
			t.Errorf("%s: %d messages of the deleted bot in the index", when, n)
		}
		for bot, want := range map[string]int{"gone-bot": 0, "kept-bot": 1} {
			if found, err := s.SearchMessagesFTS(ctx, bot, "zebra", 10); err != nil || len(found) != want {
				t.Errorf("%s: %s: %d found, %v; want %d", when, bot, len(found), err, want)
			}
		}
	}
	if indexed() == 0 {
		t.Fatal("the messages of the deleted bot are not in the index to begin with")
	}
	mustExec(t, db, `DELETE FROM messages_fts WHERE bot_id = 'kept-bot'`)
	check("copies there", 1, 1)
	check("again", 0, 0)
	mustExec(t, db, `DELETE FROM messages_fts`)
	check("empty index", 3, 0)
}

// While a server makes and deletes Pods, none of their rows look left over.
func TestFindOrphanRowsBesideAServer(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { done <- n }()
		for ; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			pod, err := s.CreatePod(ctx, model.Pod{Slug: fmt.Sprintf("p%d", n)})
			if err != nil {
				t.Error(err)
				return
			}
			bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b"})
			if err == nil {
				_, err = s.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "hi"})
			}
			if err == nil {
				err = s.DeletePod(ctx, pod.ID)
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	}()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	checks := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); checks++ {
		if found := findOrphans(t, ro); len(found) != 0 {
			t.Fatalf("check %d found %+v", checks, found)
		}
	}
	close(stop)
	if n := <-done; n < 5 || checks < 5 {
		t.Errorf("only %d Pods and %d checks", n, checks)
	}
}
