package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const orphanRowsCheck = "db-orphans"

// orphanRowsTimeout bounds the check. A variable so that a test need not wait.
var orphanRowsTimeout = 10 * time.Second

// orphanRowsDoctorChecks reports rows of the database whose Pod, bot or other parent is
// gone, as counts only. It opens the database to read, and changes nothing.
func orphanRowsDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	line := func(status, detail string) doctorCheck {
		return doctorCheck{orphanRowsCheck, status, oneLine(detail)}
	}
	const skipped = "check for rows without a parent skipped: "
	st, err := store.OpenReadOnly(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		return []doctorCheck{line("INFO", skipped+"no database yet")}
	} else if err != nil {
		return []doctorCheck{line("INFO", skipped+err.Error())}
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(ctx, orphanRowsTimeout)
	defer cancel()
	found, unknown, err := st.FindOrphanRows(ctx)
	if ctx.Err() != nil {
		return []doctorCheck{line("INFO", fmt.Sprintf("%snot done after %v (is the database very large?)", skipped, orphanRowsTimeout))}
	} else if err != nil {
		return []doctorCheck{line("INFO", skipped+err.Error())}
	}
	var left, senders, empty []string
	for _, o := range found {
		text := fmt.Sprintf("%s: %s of %s", o.Table, plural(o.Rows, "row"), deleted(o))
		switch {
		case o.LeftOver():
			left = append(left, text)
		case o.Sender:
			senders = append(senders, text)
		default:
			empty = append(empty, emptyKey(o))
		}
	}
	var checks []doctorCheck
	if len(left) == 0 {
		checks = append(checks, line("PASS", "no rows left over from deleted Pods or bots"))
	} else {
		checks = append(checks, line("WARN", strings.Join(left, "; ")+". These rows stayed in the database when what they belong to was deleted; Ratchet removes nothing of them by itself, `ratchet db clean-orphans` does (see \"Left-over database rows\" in docs/setup.md)"))
	}
	if len(senders) > 0 {
		checks = append(checks, line("INFO", "sent from deleted Pods: "+strings.Join(senders, "; ")+". These are in use: they belong to Pods that exist, and only name a deleted one as the sender"))
	}
	if len(empty) > 0 {
		checks = append(checks, line("INFO", strings.Join(empty, "; ")+": not removed by `ratchet db clean-orphans`, whose --apply refuses while there are such rows"))
	}
	if len(unknown) > 0 {
		checks = append(checks, line("INFO", "not checked in full: "+strings.Join(unknown, ", ")+". These tables have a foreign key of a kind that this check does not know"))
	}
	return checks
}

func emptyKey(o store.OrphanRows) string {
	return fmt.Sprintf("%s with an empty key in %s.%s", plural(o.Rows, "row"), o.Table, o.EmptyKey)
}

func deleted(o store.OrphanRows) string {
	kind := map[string]string{"pods": "deleted Pod", "bots": "deleted bot", "users": "deleted user", "llm_endpoints": "deleted LLM endpoint", "llm_models": "deleted LLM model"}[o.Parent]
	if kind == "" {
		return fmt.Sprintf("%d missing in %s", o.Parents, o.Parent)
	}
	return plural(o.Parents, kind)
}

func plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
