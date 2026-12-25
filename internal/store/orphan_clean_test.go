package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// dump returns every row of every table as text, sorted.
func dump(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	list := func(query string) (out []string) {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			values, dest := make([]any, len(cols)), make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%#v", values))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(out)
		return out
	}
	out := map[string][]string{"schema": list(`SELECT type, name, sql FROM sqlite_master`)}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	for _, name := range tables {
		out[name] = list(`SELECT * FROM ` + quoteName(name))
	}
	return out
}

// deleteBySQLite deletes the left-over rows of db in another way than DeleteOrphanRows:
// what PRAGMA foreign_key_check and the undeclared links name, until there is no more.
// The triggers fire here as well.
func deleteBySQLite(t *testing.T, db *sql.DB) {
	t.Helper()
	for again := true; again; {
		again = false
		rows, err := db.Query(`SELECT DISTINCT v."table", v.rowid FROM pragma_foreign_key_check v WHERE v.fkid IN
			(SELECT f.id FROM pragma_foreign_key_list(v."table") f WHERE f.on_delete = 'CASCADE')`)
		if err != nil {
			t.Fatal(err)
		}
		var deletes []string
		for rows.Next() {
			var table string
			var row int64
			if err := rows.Scan(&table, &row); err != nil {
				t.Fatal(err)
			}
			deletes = append(deletes, fmt.Sprintf(`DELETE FROM %s WHERE rowid = %d`, table, row))
		}
		rows.Close()
		for _, q := range append(deletes,
			`DELETE FROM bots WHERE parent_bot_id <> '' AND parent_bot_id NOT IN (SELECT id FROM bots)`,
			`DELETE FROM task_chains WHERE pod_id <> '' AND pod_id NOT IN (SELECT id FROM pods)`,
			`DELETE FROM cached_bot_memory WHERE bot_id NOT IN (SELECT id FROM bots)`,
			`DELETE FROM cached_pod_skills WHERE pod_id NOT IN (SELECT id FROM pods)`,
		) {
			res, err := db.Exec(q)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				again = true
			}
		}
	}
}

func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path) // without foreign keys
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func pick(r *rand.Rand, of []string) string { return of[r.Intn(len(of))] }

// randomOrphanDB makes a closed database at path with some Pods, of which some, and some
// bots, users and models, were deleted with the foreign keys on or off.
func randomOrphanDB(t *testing.T, r *rand.Rand, path string) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	links, _, err := rowLinks(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	db := rawDB(t, path)
	defer db.Close()
	for _, db := range []*sql.DB{db, s.db} {
		mustExec(t, db, `PRAGMA synchronous = OFF`) // many small writes
	}
	var pods, bots []string
	for i := range 3 + r.Intn(4) {
		id := fmt.Sprintf("p%d", i)
		pods, bots = append(pods, id), append(bots, id+"-bot", id+"-task")
		fillEveryTable(t, db, links, id)
		if r.Intn(3) == 0 {
			mustExec(t, db, `UPDATE pods SET encrypted = 1 WHERE id = ?`, id)
			mustExec(t, db, `UPDATE messages SET content = 'enc:v1:x' WHERE pod_id = ?`, id)
		}
	}
	for i := range 40 { // also in a Pod that is not the bot's, and sent from any
		var sender any
		if r.Intn(2) == 0 {
			sender = pick(r, pods)
		}
		mustExec(t, db, `INSERT INTO messages (bot_id, pod_id, sender_pod_id, role, content, created_at) VALUES (?, ?, ?, 'user', ?, 1)`, pick(r, bots), pick(r, pods), sender, fmt.Sprintf("zebra %d", i))
	}
	for range 4 {
		mustExec(t, db, `UPDATE bots SET parent_bot_id = ? WHERE id = ?`, pick(r, bots), pick(r, bots))
		mustExec(t, db, `UPDATE webhooks SET pod_id = ? WHERE target_bot_id = ?`, pick(r, pods), pick(r, bots))
		mustExec(t, db, `UPDATE task_chains SET pod_id = ? WHERE task_id = ?`, []string{"", pick(r, pods)}[r.Intn(2)], pick(r, bots))
	}
	for range 1 + r.Intn(5) {
		on := []*sql.DB{db, db, db, s.db}[r.Intn(4)]
		switch r.Intn(6) {
		case 0, 1, 2:
			mustExec(t, on, `DELETE FROM pods WHERE id = ?`, pick(r, pods))
		case 3:
			mustExec(t, on, `DELETE FROM bots WHERE id = ?`, pick(r, bots))
		case 4:
			mustExec(t, on, `DELETE FROM users WHERE id = ?`, pick(r, pods)+"-user")
		case 5:
			mustExec(t, on, `DELETE FROM llm_endpoints WHERE id = ?`, pick(r, pods)+"-bot-llm_endpoints")
		}
	}
	s.Close()
	// Opened again, as after the restart that ended the fault.
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err == nil {
		err = os.WriteFile(to, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func openExclusive(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	s, err := OpenExclusive(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// On random databases: what is deleted is what was counted, table by table, and what
// remains is, byte for byte, what SQLite's own check leaves.
func TestDeleteOrphanRowsRandom(t *testing.T) {
	ctx := context.Background()
	cleaned := 0
	for seed := range int64(40) {
		r := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		path, other := filepath.Join(dir, "r.db"), filepath.Join(dir, "other.db")
		randomOrphanDB(t, r, path)
		copyFile(t, path, other)

		ro, err := OpenReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		found := findOrphans(t, ro)
		ro.Close()
		want := map[string]int{}
		var left, inUse []OrphanRows
		for _, o := range found {
			if o.Sender {
				inUse = append(inUse, o)
			} else {
				left = append(left, o)
				want[o.Table] += o.Rows
			}
		}

		s := openExclusive(t, path)
		before := dump(t, s.db)
		deleted, err := s.DeleteOrphanRows(ctx)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !reflect.DeepEqual(deleted, left) {
			t.Errorf("seed %d: deleted\n%+v\nwant\n%+v", seed, deleted, left)
		}
		if len(left) > 0 {
			cleaned++
		}
		after := dump(t, s.db)
		for table, rows := range before {
			if n := len(rows) - len(after[table]); n != want[table] && table != "matrix_cleanup" && !strings.HasPrefix(table, "messages_fts") {
				t.Errorf("seed %d: %s has %d rows fewer, want %d", seed, table, n, want[table])
			}
		}
		db := rawDB(t, other)
		mustExec(t, db, `PRAGMA synchronous = OFF`)
		deleteBySQLite(t, db)
		for table, rows := range dump(t, db) {
			if !strings.HasPrefix(table, "messages_fts_") && !slices.Equal(after[table], rows) { // FTS5's own tables depend on the order
				t.Errorf("seed %d: %s has\n%s\nwant\n%s", seed, table, strings.Join(after[table], "\n"), strings.Join(rows, "\n"))
			}
		}
		db.Close()

		if again, err := s.DeleteOrphanRows(ctx); err != nil || len(again) != 0 {
			t.Errorf("seed %d: the second time %+v, %v", seed, again, err)
		}
		if got := findOrphans(t, s); len(got)+len(inUse) > 0 && !reflect.DeepEqual(got, inUse) {
			t.Errorf("seed %d: found after it %+v, want %+v", seed, got, inUse)
		}
		s.Close()

		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if got := dump(t, s.db); !reflect.DeepEqual(got, after) { // with the index
			t.Errorf("seed %d: Open had something to change", seed)
		}
		if _, err := s.db.Exec(`INSERT INTO messages_fts(messages_fts) VALUES ('integrity-check')`); err != nil {
			t.Errorf("seed %d: search index: %v", seed, err)
		}
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra' AND bot_id NOT IN (SELECT id FROM bots)`).Scan(&n); err != nil || n != 0 {
			t.Errorf("seed %d: %d deleted messages in the index, %v", seed, n, err)
		}
		s.Close()
		if t.Failed() {
			return
		}
	}
	if cleaned < 25 {
		t.Errorf("only %d databases with left-over rows", cleaned)
	}
}

// A delete that goes wrong after others, or takes another row with it, changes nothing.
func TestDeleteOrphanRowsRollsBack(t *testing.T) {
	for name, c := range map[string]struct{ trigger, err string }{
		"fails":                {`BEFORE DELETE ON bots BEGIN SELECT RAISE(ABORT, 'forced'); END`, "forced"},
		"keeps a row":          {`BEFORE DELETE ON bots WHEN old.id = 'gone-bot' BEGIN SELECT RAISE(IGNORE); END`, "of bots: 0 rows instead of 1"},
		"deletes a live row":   {`AFTER DELETE ON bots BEGIN DELETE FROM webhooks WHERE pod_id = 'kept'; END`, "webhooks would have"},
		"makes a new orphan":   {`AFTER DELETE ON bots BEGIN UPDATE task_chains SET pod_id = 'none' WHERE pod_id = 'kept'; END`, "others would be left over"},
		"breaks a foreign key": {`AFTER DELETE ON bots BEGIN DELETE FROM odd_parent; END`, "foreign keys would be broken after it: odd.a (rows: 1); nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, _ := orphanFixture(t)
			var path string
			if err := db.QueryRow(`SELECT file FROM pragma_database_list`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
			s.Close()
			db.Close()
			s = openExclusive(t, path)
			if name == "breaks a foreign key" {
				// Of two columns, which only SQLite's check knows, and checked at the commit.
				mustExec(t, s.db, `CREATE TABLE odd_parent (a TEXT, b TEXT, PRIMARY KEY (a, b))`)
				mustExec(t, s.db, `CREATE TABLE odd (a TEXT, b TEXT, FOREIGN KEY (a, b) REFERENCES odd_parent DEFERRABLE INITIALLY DEFERRED)`)
				mustExec(t, s.db, `INSERT INTO odd_parent VALUES ('a', 'b')`)
				mustExec(t, s.db, `INSERT INTO odd VALUES ('a', 'b')`)
				c.trigger = strings.Replace(c.trigger, "END", "INSERT INTO odd_parent VALUES (old.id, ''); END", 1)
			}
			mustExec(t, s.db, `CREATE TRIGGER forced `+c.trigger)
			before := dump(t, s.db)
			deleted, err := s.DeleteOrphanRows(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.err) || deleted != nil {
				t.Errorf("deleted %+v, %v", deleted, err)
			}
			if !reflect.DeepEqual(dump(t, s.db), before) {
				t.Error("the database has changed")
			}
			mustExec(t, s.db, `DROP TRIGGER forced`)
			if deleted, err := s.DeleteOrphanRows(context.Background()); err != nil || len(deleted) < 10 {
				t.Errorf("without the trigger: %+v, %v", deleted, err)
			}
		})
	}
}

// Rows with NULL and with "" in a link column are both without that parent.
func TestDeleteOrphanRowsNullAndEmpty(t *testing.T) {
	s, db, _ := orphanFixture(t)
	mustExec(t, db, `UPDATE messages SET sender_pod_id = '' WHERE bot_id = 'gone-bot'`)
	mustExec(t, db, `UPDATE messages SET bot_id = 'gone-bot', sender_pod_id = NULL WHERE bot_id = 'gone-task'`)
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
	mustExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	path := filepath.Join(t.TempDir(), "copy.db")
	mustExec(t, s.db, `VACUUM INTO ?`, path)
	x := rawDB(t, path)
	mustExec(t, x, `PRAGMA journal_mode = WAL`)
	x.Close()
	deleted, err := openExclusive(t, path).DeleteOrphanRows(context.Background())
	if err != nil || !slices.Contains(deleted, OrphanRows{Table: "messages", Rows: 2, Parent: "pods", Parents: 1}) {
		t.Errorf("%+v, %v", deleted, err)
	}

	// Not through a store that a server could have.
	if _, err := s.DeleteOrphanRows(context.Background()); err == nil {
		t.Error("deleted through the store of Open")
	}
	if len(findOrphans(t, s)) == 0 {
		t.Error("the rows are gone")
	}
}

// A "" in a foreign key is counted apart, never deleted, and named when it is in the way.
func TestOrphanRowsEmptyKey(t *testing.T) {
	s, db, _ := orphanFixture(t)
	path := filepath.Join(t.TempDir(), "copy.db")
	mustExec(t, db, `UPDATE messages SET pod_id = '' WHERE bot_id IN ('kept-bot', 'kept-task', 'gone-bot')`)
	mustExec(t, db, `UPDATE messages SET sender_pod_id = '' WHERE bot_id = 'kept-bot'`) // no parent, as with NULL
	mustExec(t, db, `UPDATE webhooks SET target_bot_id = '' WHERE target_bot_id = 'kept-bot'`)
	mustExec(t, db, `UPDATE task_chains SET pod_id = '' WHERE task_id = 'kept-bot'`) // not declared: allowed
	empty := []OrphanRows{
		{Table: "messages", Rows: 2, Parent: "pods", Parents: 1, EmptyKey: "pod_id"},
		{Table: "webhooks", Rows: 1, Parent: "bots", Parents: 1, EmptyKey: "target_bot_id"},
	}
	others := func(s *SQLiteStore) (out []OrphanRows) {
		for _, o := range findOrphans(t, s) {
			if !o.LeftOver() {
				out = append(out, o)
			}
		}
		return out
	}
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
	// The message of the deleted bot is left over, whatever its Pod.
	if got := others(s); !reflect.DeepEqual(got, empty) {
		t.Errorf("found %+v, want %+v", got, empty)
	}
	mustExec(t, s.db, `VACUUM INTO ?`, path)
	x := openExclusive(t, path)
	before := dump(t, x.db)
	deleted, err := x.DeleteOrphanRows(context.Background())
	if want := "broken after it: messages.pod_id (rows: 2), webhooks.target_bot_id (rows: 1); nothing was changed"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("deleted %+v, %v; want %q", deleted, err, want)
	}
	if !reflect.DeepEqual(dump(t, x.db), before) {
		t.Error("the database has changed")
	}
	mustExec(t, x.db, `UPDATE messages SET pod_id = 'kept' WHERE bot_id LIKE 'kept-%'`)
	mustExec(t, x.db, `UPDATE webhooks SET target_bot_id = 'kept-bot' WHERE target_bot_id = ''`)
	if _, err := x.DeleteOrphanRows(context.Background()); err != nil {
		t.Error(err)
	}
	if got := findOrphans(t, x); len(got) != 0 {
		t.Errorf("afterwards %+v", got)
	}
}

// No schema of this version has a key that a delete of left-over rows could follow to a
// row in use: one that is skipped, or that sets NULL below a table that itself has a
// parent. DeleteOrphanRows would not see the second.
func TestSchemaHasNoKeyBeyondOrphans(t *testing.T) {
	_, _, links := orphanFixture(t) // fails if one is skipped
	for table, ls := range links {
		for _, l := range ls {
			if l.setNull && len(links[l.parent]) > 0 {
				t.Errorf("%s.%s is set to NULL when a row of %s is deleted, which can be left over: have DeleteOrphanRows check that", table, l.column, l.parent)
			}
		}
	}
	_, db, _ := orphanFixture(t)
	var other int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f.on_delete NOT IN ('CASCADE', 'SET NULL')`).Scan(&other); err != nil || other != 0 {
		t.Errorf("%d foreign keys with another ON DELETE, %v", other, err)
	}
}

func TestOpenExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	if _, err := OpenExclusive(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("it made one")
	}
	inUse := func(what string) {
		t.Helper()
		if s, err := OpenExclusive(path); !errors.Is(err, ErrInUse) {
			t.Errorf("%s: %v", what, err)
			if err == nil {
				s.Close()
			}
		}
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	inUse("an idle store")
	// While its connection is replaced, as after a call that was cancelled.
	main := s.db
	main.Close()
	inUse("a store without its connection")
	s.hold.Close()

	old := rawDB(t, path) // a server of an older version has only one
	mustExec(t, old, `UPDATE pods SET slug = slug`)
	inUse("an older server")
	old.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	inUse("a reader")
	ro.Close()

	x := openExclusive(t, path)
	inUse("another one")
	other := rawDB(t, path)
	if err := other.QueryRow(`SELECT count(*) FROM pods`).Scan(new(int)); err == nil {
		t.Error("another can read meanwhile")
	}
	x.Close()
	if err := other.QueryRow(`SELECT count(*) FROM pods`).Scan(new(int)); err != nil {
		t.Errorf("afterwards: %v", err)
	}

	for _, c := range []struct{ change, undo string }{
		{`ALTER TABLE pods ADD COLUMN later TEXT`, `ALTER TABLE pods DROP COLUMN later`},
		{`CREATE TABLE later (id TEXT)`, `DROP TABLE later`},
		{`ALTER TABLE pods RENAME COLUMN slug TO slag`, `ALTER TABLE pods RENAME COLUMN slag TO slug`},
		{`CREATE TRIGGER later AFTER DELETE ON bots BEGIN SELECT 1; END`, `DROP TRIGGER later`},
		{`DROP TRIGGER matrix_pods_ad`, ``},
	} {
		mustExec(t, other, `ANALYZE`) // its tables are no matter
		mustExec(t, other, c.change)
		other.Close()
		if x, err := OpenExclusive(path); !errors.Is(err, ErrOtherSchema) {
			t.Errorf("%s: %v", c.change, err)
			if err == nil {
				x.Close()
			}
		} else {
			t.Log(err)
		}
		other = rawDB(t, path)
		if c.undo != "" {
			mustExec(t, other, c.undo)
			other.Close()
			openExclusive(t, path).Close()
			other = rawDB(t, path)
		}
	}
	if err := os.WriteFile(path+"-text", []byte(strings.Repeat("no database ", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExclusive(path + "-text"); err == nil {
		t.Error("opened a text file")
	}
}

// However often calls on the store are cancelled, the database is never free.
func TestOpenExclusiveBesideCancelledCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		cancelled := 0
		defer func() { done <- cancelled }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Millisecond)
			var n int
			if s.db.QueryRowContext(ctx, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 100000000) SELECT count(*) FROM c`).Scan(&n) != nil {
				cancelled++
			}
			cancel()
		}
	}()
	for range 3 { // each tries for a second
		if x, err := OpenExclusive(path); !errors.Is(err, ErrInUse) {
			t.Errorf("%v", err)
			if err == nil {
				x.Close()
			}
		}
	}
	close(stop)
	if n := <-done; n < 50 {
		t.Errorf("only %d cancelled", n)
	}
}

// Set RATCHET_TEST_LARGE to run it: 600,000 messages, half of them left over.
func TestDeleteOrphanRowsLarge(t *testing.T) {
	if os.Getenv("RATCHET_TEST_LARGE") == "" {
		t.Skip("RATCHET_TEST_LARGE is not set")
	}
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"kept", "gone"} {
		if _, err := s.CreatePod(ctx, model.Pod{ID: id, Slug: id}); err != nil {
			t.Fatal(err)
		}
		for i := range 10 {
			bot := fmt.Sprintf("%s-%d", id, i)
			if _, err := s.CreateBot(ctx, model.Bot{ID: bot, PodID: id, Name: bot}); err != nil {
				t.Fatal(err)
			}
			mustExec(t, s.db, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 30000)
				INSERT INTO messages (bot_id, pod_id, role, content, created_at) SELECT ?, ?, 'user', 'message ' || x || ' about the weather in town ' || (x * 7919 % 10007) || hex(randomblob(150)), x FROM c`, bot, id)
		}
	}
	s.Close()
	db := rawDB(t, path)
	mustExec(t, db, `DELETE FROM pods WHERE id = 'gone'`)
	db.Close()
	fi, _ := os.Stat(path)
	x := openExclusive(t, path)
	began := time.Now()
	findOrphans(t, x)
	counted := time.Since(began)
	began = time.Now()
	deleted, err := x.DeleteOrphanRows(ctx)
	took := time.Since(began)
	began = time.Now()
	x.Close()
	t.Logf("%d MB: counted in %v, deleted %+v, %v in %v, closed in %v", fi.Size()>>20, counted, deleted, err, took, time.Since(began))
	if err != nil || !maps.Equal(map[string]int{"bots": 10, "messages": 300000}, func() map[string]int {
		m := map[string]int{}
		for _, o := range deleted {
			m[o.Table] = o.Rows
		}
		return m
	}()) {
		t.Error("not what was left over")
	}
}
