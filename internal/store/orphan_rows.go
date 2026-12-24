package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// OrphanRows counts the rows of one table that belong to something deleted, or, with
// Sender set, those that belong to something that exists but still name a deleted Pod
// as where they came from. It holds nothing of what is in the rows.
type OrphanRows struct {
	Table   string
	Rows    int
	Parent  string // the table that the missing rows were in, such as "pods"
	Parents int    // how many different ones are missing
	Sender  bool
}

// rowLink is a column that holds the id of a row in another table.
type rowLink struct {
	table, column, parent string
	setNull               bool // only a reference: the row does not belong to the parent
}

// undeclaredLinks are the parents that the schema does not declare as foreign keys.
// Not here are references that are meant to outlive what they name (llm_usage_events,
// llm_usage_daily, llm_budget_notices, matrix_cleanup, bots.task_requester_*), settings
// that can name something gone (the llm_model_id columns, bots.active_checkpoint_id),
// users, whom Ratchet never deletes and who need no row in every auth mode, and the
// search index, which Open repairs.
var undeclaredLinks = []rowLink{
	{table: "bots", column: "parent_bot_id", parent: "bots"},
	{table: "task_chains", column: "pod_id", parent: "pods"},
	{table: "cached_bot_memory", column: "bot_id", parent: "bots"},
	{table: "cached_pod_skills", column: "pod_id", parent: "pods"},
}

// parentOrder says which missing parent a row counts for if it lacks several: the bots
// of a deleted Pod are gone because of the Pod.
var parentOrder = map[string]int{"pods": 0, "bots": 1, "users": 2, "llm_endpoints": 3, "llm_models": 4}

type missingRow struct{ table, id string }

// FindOrphanRows finds the rows whose parent is missing, by the foreign keys of the
// schema and undeclaredLinks. Unlike PRAGMA foreign_key_check it also finds the rows
// below them: a schedule whose bot is there, but not the bot's Pod. It reads the
// ids from one snapshot and changes nothing.
func (s *SQLiteStore) FindOrphanRows(ctx context.Context) ([]OrphanRows, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	links, err := rowLinks(ctx, tx)
	if err != nil {
		return nil, err
	}

	// The ids of every table that is a parent, with those of their own parents.
	parents := map[string]map[string][]string{}
	for _, ls := range links {
		for _, l := range ls {
			if parents[l.parent] != nil {
				continue
			}
			rows := map[string][]string{}
			parents[l.parent] = rows
			err := eachRow(ctx, tx, `SELECT id`+linkColumns(links[l.parent])+` FROM `+quoteName(l.parent), 1+len(links[l.parent]), func(v []string, _ int) {
				rows[v[0]] = v[1:]
			})
			if err != nil {
				return nil, err
			}
		}
	}
	// missing returns what a row with these links lacks, itself or further up.
	var missing func(ls []rowLink, ids []string, depth int) *missingRow
	missing = func(ls []rowLink, ids []string, depth int) (found *missingRow) {
		for i, l := range ls {
			if ids[i] == "" || l.setNull || depth > len(links) {
				continue
			}
			m := &missingRow{l.parent, ids[i]}
			if up, ok := parents[l.parent][ids[i]]; ok {
				m = missing(links[l.parent], up, depth+1)
			}
			if m != nil && (found == nil || parentOrder[m.table] < parentOrder[found.table]) {
				found = m
			}
		}
		return found
	}

	var out []OrphanRows
	for table, ls := range links {
		type kind struct {
			parent string
			sender bool
		}
		counts, ids := map[kind]int{}, map[kind]map[string]bool{}
		add := func(k kind, id string, n int) {
			counts[k] += n
			if ids[k] == nil {
				ids[k] = map[string]bool{}
			}
			ids[k][id] = true
		}
		columns := linkColumns(ls)[1:]
		err := eachRow(ctx, tx, `SELECT `+columns+`, count(*) FROM `+quoteName(table)+` GROUP BY `+columns, len(ls), func(v []string, n int) {
			if m := missing(ls, v, 0); m != nil {
				add(kind{m.table, false}, m.id, n)
				return
			}
			for i, l := range ls {
				if _, ok := parents[l.parent][v[i]]; l.setNull && v[i] != "" && !ok {
					add(kind{l.parent, true}, v[i], n)
				}
			}
		})
		if err != nil {
			return nil, err
		}
		for k, n := range counts {
			out = append(out, OrphanRows{Table: table, Rows: n, Parent: k.parent, Parents: len(ids[k]), Sender: k.sender})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Table != b.Table {
			return a.Table < b.Table
		}
		if a.Sender != b.Sender {
			return b.Sender
		}
		return parentOrder[a.Parent] < parentOrder[b.Parent]
	})
	return out, nil
}

// rowLinks returns the links of each table that has any.
func rowLinks(ctx context.Context, tx *sql.Tx) (map[string][]rowLink, error) {
	links := map[string][]rowLink{}
	err := eachRow(ctx, tx, `SELECT m.name, f."from", f."table", f.on_delete FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f WHERE m.type = 'table'`, 4, func(v []string, _ int) {
		links[v[0]] = append(links[v[0]], rowLink{table: v[0], column: v[1], parent: v[2], setNull: v[3] == "SET NULL"})
	})
	for _, l := range undeclaredLinks {
		links[l.table] = append(links[l.table], l)
	}
	return links, err
}

// linkColumns returns ", a, b" for the columns of ls.
func linkColumns(ls []rowLink) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(", " + quoteName(l.column))
	}
	return b.String()
}

func quoteName(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// eachRow calls fn with the first n columns of each row, NULL as "", and with the
// column after them if there is one, a count.
func eachRow(ctx context.Context, tx *sql.Tx, query string, n int, fn func(values []string, count int)) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("store: look for orphan rows: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		values, count := make([]sql.NullString, n), 0
		dest := make([]any, 0, len(cols))
		for i := range values {
			dest = append(dest, &values[i])
		}
		if len(cols) > n {
			dest = append(dest, &count)
		}
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("store: look for orphan rows: %w", err)
		}
		out := make([]string, n)
		for i, v := range values {
			out[i] = v.String
		}
		fn(out, count)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: look for orphan rows: %w", err)
	}
	return nil
}
