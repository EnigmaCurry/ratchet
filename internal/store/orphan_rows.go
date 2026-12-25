package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// OrphanRows counts the rows of one table that belong to something deleted (LeftOver).
// With Sender set it counts those that belong to something that exists but still name a
// deleted Pod as where they came from, and with EmptyKey set those with "" in that column,
// a foreign key: SQLite calls that broken, but nothing says that a parent was deleted.
// It holds nothing of what is in the rows.
type OrphanRows struct {
	Table   string
	Rows    int
	Parent  string // the table that the missing rows were in, such as "pods"
	Parents int    // how many different ones are missing
	Sender  bool

	EmptyKey string
}

// LeftOver reports whether the rows are of something deleted, so that nothing uses them.
func (o OrphanRows) LeftOver() bool { return !o.Sender && o.EmptyKey == "" }

// rowLink is a column that names a row in another table by the column key there.
type rowLink struct {
	table, column, parent, key string
	setNull                    bool // only a reference: the row does not belong to the parent
	declared                   bool // as a foreign key
}

// undeclaredLinks are the parents that the schema does not declare as foreign keys.
// Not here are references that are meant to outlive what they name (llm_usage_events,
// llm_usage_daily, llm_budget_notices, matrix_cleanup, bots.task_requester_*), settings
// that can name something gone (the llm_model_id columns, bots.active_checkpoint_id),
// users, whom Ratchet never deletes and who need no row in every auth mode, and the
// search index: Open takes out what has no message. The messages of a deleted bot in a
// plain Pod that exists it puts back in, but SearchMessagesFTS returns none of a bot
// that is gone.
var undeclaredLinks = []rowLink{
	{table: "bots", column: "parent_bot_id", parent: "bots", key: "id"},
	{table: "task_chains", column: "pod_id", parent: "pods", key: "id"},
	{table: "cached_bot_memory", column: "bot_id", parent: "bots", key: "id"},
	{table: "cached_pod_skills", column: "pod_id", parent: "pods", key: "id"},
}

// parentOrder says which missing parent a row counts for if it lacks several: the bots
// of a deleted Pod are gone because of the Pod.
var parentOrder = map[string]int{"pods": 0, "bots": 1, "users": 2, "llm_endpoints": 3, "llm_models": 4}

type missingRow struct{ table, id string }

// FindOrphanRows finds the rows whose parent is missing, by the foreign keys of the
// schema and undeclaredLinks. Unlike PRAGMA foreign_key_check it also finds the rows
// below them: a schedule whose bot is there, but not the bot's Pod. It reads the
// ids from one snapshot and changes nothing. skipped are the tables with a foreign key
// that it cannot follow (see rowLinks); it looks at their other keys only.
func (s *SQLiteStore) FindOrphanRows(ctx context.Context) (found []OrphanRows, skipped []string, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	return findOrphanRows(ctx, tx, nil)
}

// findOrphanRows is FindOrphanRows in tx. It calls orphans, if not nil, for the n rows of
// table that have these values in the columns of links and are counted as left over (not
// for others than LeftOver). A value of "" stands for NULL too.
func findOrphanRows(ctx context.Context, tx *sql.Tx, orphans func(table string, links []rowLink, values []string, n int)) (found []OrphanRows, skipped []string, err error) {
	links, skipped, err := rowLinks(ctx, tx)
	if err != nil {
		return nil, nil, err
	}

	// The keys of every table that is a parent, with those of their own parents.
	type parentKey struct{ table, column string }
	parents := map[parentKey]map[string][]string{}
	for _, ls := range links {
		for _, l := range ls {
			key := parentKey{l.parent, l.key}
			if parents[key] != nil {
				continue
			}
			rows := map[string][]string{}
			parents[key] = rows
			err := eachRow(ctx, tx, `SELECT `+quoteName(l.key)+linkColumns(links[l.parent])+` FROM `+quoteName(l.parent), 1+len(links[l.parent]), func(v []string, _ int) {
				rows[v[0]] = v[1:]
			})
			if err != nil {
				return nil, nil, err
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
			if up, ok := parents[parentKey{l.parent, l.key}][ids[i]]; ok {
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
			parent   string
			sender   bool
			emptyKey string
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
		empty := "" // whether each is "", not NULL
		for _, l := range ls {
			empty += `, ` + quoteName(l.column) + ` = ''`
		}
		err := eachRow(ctx, tx, `SELECT `+columns+empty+`, count(*) FROM `+quoteName(table)+` GROUP BY `+columns, 2*len(ls), func(v []string, n int) {
			v, isEmpty := v[:len(ls)], v[len(ls):]
			if m := missing(ls, v, 0); m != nil {
				add(kind{parent: m.table}, m.id, n)
				if orphans != nil {
					orphans(table, ls, v, n)
				}
				return
			}
			for i, l := range ls {
				if _, ok := parents[parentKey{l.parent, l.key}][v[i]]; ok {
					continue
				} else if l.setNull && v[i] != "" {
					add(kind{parent: l.parent, sender: true}, v[i], n)
				} else if l.declared && !l.setNull && isEmpty[i] == "1" {
					add(kind{parent: l.parent, emptyKey: l.column}, "", n)
				}
			}
		})
		if err != nil {
			return nil, nil, err
		}
		for k, n := range counts {
			out = append(out, OrphanRows{Table: table, Rows: n, Parent: k.parent, Parents: len(ids[k]), Sender: k.sender, EmptyKey: k.emptyKey})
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
		if a.EmptyKey != b.EmptyKey {
			return a.EmptyKey < b.EmptyKey
		}
		if x, y := parentOrder[a.Parent], parentOrder[b.Parent]; x != y {
			return x < y
		}
		return a.Parent < b.Parent
	})
	return out, skipped, nil
}

// rowLinks returns the links of each table that has any, and the tables with a foreign
// key that is left out, because to compare it as text could be wrong: a key of several
// columns, one to a table or column that is not there, one between columns of different
// types, and one to a column that does not compare byte by byte (COLLATE NOCASE).
func rowLinks(ctx context.Context, tx *sql.Tx) (links map[string][]rowLink, skipped []string, err error) {
	links = map[string][]rowLink{}
	err = eachRow(ctx, tx, `SELECT m.name, c."name", p.name, k."name", f.on_delete,
			count(*) OVER (PARTITION BY m.name, f.id) = 1
			AND k."name" IS NOT NULL AND c.type = k.type COLLATE NOCASE
			AND (f."to" IS NOT NULL OR (SELECT max(pk) FROM pragma_table_info(p.name)) = 1)
			AND NOT EXISTS (SELECT 1 FROM pragma_index_list(p.name) i JOIN pragma_index_xinfo(i.name) x
				WHERE x.name = k."name" AND x.coll <> 'BINARY')
		FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f
		LEFT JOIN pragma_table_info(m.name) c ON c."name" = f."from" COLLATE NOCASE
		LEFT JOIN sqlite_master p ON p.type = 'table' AND p.name = f."table" COLLATE NOCASE
		LEFT JOIN pragma_table_info(p.name) k ON k."name" = f."to" COLLATE NOCASE OR f."to" IS NULL AND k.pk = 1
		WHERE m.type = 'table' ORDER BY m.name`, 5, func(v []string, usable int) {
		if usable == 1 {
			links[v[0]] = append(links[v[0]], rowLink{table: v[0], column: v[1], parent: v[2], key: v[3], setNull: v[4] == "SET NULL", declared: true})
		} else if n := len(skipped); n == 0 || skipped[n-1] != v[0] {
			skipped = append(skipped, v[0])
		}
	})
	for _, l := range undeclaredLinks {
		links[l.table] = append(links[l.table], l)
	}
	return links, skipped, err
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
