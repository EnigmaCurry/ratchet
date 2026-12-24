package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// TestIsStoreError: the text says it only as a word of its own at the start of an error, or
// of one within it.
func TestIsStoreError(t *testing.T) {
	st := openBudgetTestStore(t)
	_, constraint := st.db.ExecContext(context.Background(), `INSERT INTO pods (id) VALUES (NULL)`)
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{constraint, constraint != nil},
		{fmt.Errorf("save the Pod: %w", constraint), constraint != nil},
		{errors.New("store: no such setting"), true},
		{sql.ErrConnDone, true},
		{fmt.Errorf("save the Pod: %w", sql.ErrConnDone), true},
		{errors.New("copy: restore: no space left"), false},
		{errors.New("mysql: access denied"), false},
		{errors.New("docker: the datastore: read-only"), false},
		{errors.New("store:8080: connection refused"), false},
		{context.Canceled, false},
	} {
		if got := IsStoreError(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
	if constraint == nil {
		t.Error("SQLite took a Pod without an id")
	}
}
