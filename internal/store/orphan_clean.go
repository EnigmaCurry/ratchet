package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrInUse is OpenExclusive's for a database that something else has open.
var ErrInUse = errors.New("store: another program has the database open")

// OpenExclusive opens the database at dbPath so that nobody else can have it open: it
// fails with ErrInUse if a server or command has, and
// until Close no other can open it. That is SQLite's own lock on the file, so it works only
// between processes on one machine. It does not always notice a server from before Open
// kept a connection for this (SQLiteStore.hold): that has none between a cancelled call and
// the next one. It makes and migrates nothing, and fails with
// ErrOtherSchema unless the schema is that of this version (CheckSchema).
func OpenExclusive(dbPath string) (*SQLiteStore, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=rw&_txlock=exclusive&_pragma=busy_timeout(1000)&_pragma=locking_mode(EXCLUSIVE)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &SQLiteStore{db: db, activePrivileged: map[string]bool{}}
	// The locks are taken here, and stay with the connection when the transaction ends.
	tx, err := db.Begin()
	if err == nil {
		err = tx.Rollback()
	}
	var busy *sqlite.Error
	if errors.As(err, &busy) && busy.Code()&0xff == sqlite3.SQLITE_BUSY {
		err = ErrInUse
	} else if err != nil {
		err = fmt.Errorf("store: lock the database: %w", err)
	} else {
		err = s.CheckSchema(context.Background())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

var wantedTriggers = sync.OnceValues(func() (map[string]bool, error) {
	s, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.triggers()
})

func (s *SQLiteStore) triggers() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger'`)
	if err != nil {
		return nil, fmt.Errorf("store: read the schema: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("store: read the schema: %w", err)
		}
		out["trigger "+name] = true
	}
	return out, rows.Err()
}

// CheckSchema fails with ErrOtherSchema if a table, column or trigger of this version is
// missing, or, unlike OpenReadOnly, if there is one that it does not know: a newer
// version may have rows there that belong to others in a way this one cannot see.
func (s *SQLiteStore) CheckSchema(ctx context.Context) error {
	for _, c := range []struct {
		want, have func() (map[string]bool, error)
	}{
		{wantedColumns, s.columns}, {wantedTriggers, s.triggers},
	} {
		want, err := c.want()
		if err != nil {
			return err
		}
		have, err := c.have()
		if err != nil {
			return err
		}
		for name := range want {
			if !have[name] {
				return fmt.Errorf("%w (it has no %s)", ErrOtherSchema, name)
			}
		}
		for name := range have {
			if !want[name] && !strings.HasPrefix(name, "sqlite_") { // such as those of ANALYZE
				return fmt.Errorf("%w (this version does not know its %s)", ErrOtherSchema, name)
			}
		}
	}
	if ok, err := searchTriggersInSync(ctx, s.db); err != nil {
		return fmt.Errorf("store: read the schema: %w", err)
	} else if !ok {
		return fmt.Errorf("%w (its search triggers differ)", ErrOtherSchema)
	}
	return nil
}

// orphanGroup is n rows with the same values in the columns of links.
type orphanGroup struct {
	links  []rowLink
	values []string
	n      int
}

// DeleteOrphanRows deletes the rows that FindOrphanRows counts as LeftOver, and
// returns them so counted. It needs a store of OpenExclusive. All is one
// transaction, which is rolled back unless every table then has exactly that many rows
// fewer, no such row is left, and no foreign key is broken that is not one of Sender. So
// it fails as long as there are rows with an EmptyKey.
// The triggers do what they do at every delete: they take messages out of the search
// index, and note in matrix_cleanup the rooms that the bridge has to leave.
func (s *SQLiteStore) DeleteOrphanRows(ctx context.Context) ([]OrphanRows, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: delete orphan rows: %w", err)
	}
	defer tx.Rollback()
	var mode string
	var foreignKeys bool
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT locking_mode FROM pragma_locking_mode), (SELECT foreign_keys FROM pragma_foreign_keys)`).Scan(&mode, &foreignKeys); err != nil {
		return nil, fmt.Errorf("store: delete orphan rows: %w", err)
	}
	if mode != "exclusive" || !foreignKeys {
		return nil, fmt.Errorf("store: delete orphan rows: the database is not open for this (locking mode %s, foreign keys %v)", mode, foreignKeys)
	}

	plan := map[string]map[string]*orphanGroup{} // by table and values
	found, _, err := findOrphanRows(ctx, tx, func(table string, links []rowLink, values []string, n int) {
		if plan[table] == nil {
			plan[table] = map[string]*orphanGroup{}
		}
		key := fmt.Sprintf("%q", values)
		if plan[table][key] == nil { // NULL and "" are two groups there
			plan[table][key] = &orphanGroup{links: links, values: values}
		}
		plan[table][key].n += n
	})
	if err != nil {
		return nil, err
	}
	var left, others []OrphanRows
	for _, o := range found {
		if o.LeftOver() {
			left = append(left, o)
		} else {
			others = append(others, o)
		}
	}
	if len(left) == 0 {
		return nil, nil
	}
	want, err := rowCounts(ctx, tx)
	if err != nil {
		return nil, err
	}

	for _, table := range childrenFirst(plan) {
		for _, g := range plan[table] {
			var where []string
			var args []any
			for i, l := range g.links {
				if c := quoteName(l.column); g.values[i] == "" {
					where = append(where, `(`+c+` IS NULL OR `+c+` = '')`)
				} else {
					where, args = append(where, c+` = ?`), append(args, g.values[i])
				}
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM `+quoteName(table)+` WHERE `+strings.Join(where, ` AND `), args...)
			if err != nil {
				return nil, fmt.Errorf("store: delete orphan rows of %s: %w", table, err)
			}
			if n, err := res.RowsAffected(); err != nil {
				return nil, fmt.Errorf("store: delete orphan rows of %s: %w", table, err)
			} else if n != int64(g.n) {
				return nil, fmt.Errorf("store: delete orphan rows of %s: %d rows instead of %d; nothing was changed", table, n, g.n)
			}
			want[table] -= g.n
		}
	}

	have, err := rowCounts(ctx, tx)
	if err != nil {
		return nil, err
	}
	for table, n := range want {
		if have[table] != n {
			return nil, fmt.Errorf("store: delete orphan rows: %s would have %d rows instead of %d; nothing was changed", table, have[table], n)
		}
	}
	if still, _, err := findOrphanRows(ctx, tx, nil); err != nil {
		return nil, err
	} else if len(still)+len(others) > 0 && !reflect.DeepEqual(still, others) {
		return nil, fmt.Errorf("store: delete orphan rows: others would be left over after it; nothing was changed")
	}
	var broken []string
	if err := eachRow(ctx, tx, `SELECT v."table" || '.' || f."from", count(*) FROM pragma_foreign_key_check v
		JOIN pragma_foreign_key_list(v."table") f ON f.id = v.fkid AND f.seq = 0
		WHERE f.on_delete <> 'SET NULL' GROUP BY 1 ORDER BY 1`, 1, func(v []string, n int) {
		broken = append(broken, fmt.Sprintf("%s (rows: %d)", v[0], n))
	}); err != nil {
		return nil, err
	} else if len(broken) > 0 {
		return nil, fmt.Errorf("store: delete orphan rows: foreign keys would be broken after it: %s; nothing was changed", strings.Join(broken, ", "))
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: delete orphan rows: %w", err)
	}
	return left, nil
}

// childrenFirst orders the tables of plan so that each comes before those it links to:
// then no delete cascades, as the rows below are gone already.
func childrenFirst(plan map[string]map[string]*orphanGroup) []string {
	var tables, out []string
	below := map[string][]string{}
	for table, groups := range plan {
		tables = append(tables, table)
		for _, g := range groups {
			for _, l := range g.links {
				below[l.parent] = append(below[l.parent], table)
			}
			break // all have the same links
		}
	}
	sort.Strings(tables)
	seen := map[string]bool{}
	var visit func(table string)
	visit = func(table string) {
		if seen[table] {
			return
		}
		seen[table] = true
		for _, child := range below[table] {
			visit(child)
		}
		out = append(out, table)
	}
	for _, table := range tables {
		visit(table)
	}
	return out
}

// rowCounts returns the number of rows of every table but those that the triggers of a
// delete write to.
func rowCounts(ctx context.Context, tx *sql.Tx) (map[string]int, error) {
	counts := map[string]int{}
	var tables []string
	if err := eachRow(ctx, tx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name <> 'matrix_cleanup' AND name NOT LIKE 'messages\_fts%' ESCAPE '\'`, 1, func(v []string, _ int) {
		tables = append(tables, v[0])
	}); err != nil {
		return nil, err
	}
	for _, table := range tables {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteName(table)).Scan(&n); err != nil {
			return nil, fmt.Errorf("store: count the rows of %s: %w", table, err)
		}
		counts[table] = n
	}
	return counts, nil
}
