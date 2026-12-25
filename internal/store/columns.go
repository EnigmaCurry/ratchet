package store

import (
	"context"
	"database/sql"
	"strings"
)

// columnSet collects the columns that a change names.
type columnSet struct {
	names []string
	args  []any
}

func (c *columnSet) set(column string, value any) {
	c.names, c.args = append(c.names, column), append(c.args, value)
}

// setIf sets column to what value points to, if to anything.
func setIf[T any](c *columnSet, column string, value *T) {
	if value != nil {
		c.set(column, *value)
	}
}

func setBoolIf(c *columnSet, column string, value *bool) {
	if value != nil {
		c.set(column, boolInt(*value))
	}
}

// update writes the columns to the row whose key column is id.
func (c *columnSet) update(ctx context.Context, tx *sql.Tx, table, key, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE `+table+` SET `+strings.Join(c.names, " = ?, ")+` = ? WHERE `+key+` = ?`, append(c.args, id)...)
	return err
}
