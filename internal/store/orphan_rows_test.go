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
	links, err := rowLinks(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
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
	found, err := s.FindOrphanRows(context.Background())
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
