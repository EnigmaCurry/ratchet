package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const dbUsage = `Usage: ratchet db clean-orphans [--apply [--yes]]

Lists the rows that stayed in the database when the Pod, bot or other thing they
belong to was deleted: the same counts as the db-orphans line of ratchet doctor.
Without --apply it changes nothing, and can run beside the server.

  --apply   Delete these rows, after a confirmation. Stop the Ratchet server
            yourself first, whatever its version: --apply refuses if it sees that
            another program has the database open, but it does not always notice
            a server of an older version.
  --yes     Do not ask for the confirmation (for scripts)

See "Left-over database rows" in docs/setup.md.
`

func runDB(args []string) int {
	return dbCommand(context.Background(), args, os.Stdin, isatty.IsTerminal(os.Stdin.Fd()), os.Stdout, os.Stderr)
}

func dbCommand(ctx context.Context, args []string, stdin io.Reader, terminal bool, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, dbUsage)
		return 0
	}
	if len(args) == 0 || args[0] != "clean-orphans" {
		fmt.Fprint(stderr, dbUsage)
		return 2
	}
	fs := flag.NewFlagSet("db clean-orphans", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	apply := fs.Bool("apply", false, "")
	yes := fs.Bool("yes", false, "")
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, dbUsage)
		return 0
	} else if err != nil || fs.NArg() > 0 || *yes && !*apply {
		fmt.Fprint(stderr, dbUsage)
		return 2
	}
	if err := cleanOrphans(ctx, config.FromEnv().DBPath, *apply, *yes, stdin, terminal, stdout); err != nil {
		fmt.Fprintf(stderr, "ratchet db clean-orphans: %v\n", err)
		return 1
	}
	return 0
}

func cleanOrphans(ctx context.Context, dbPath string, apply, yes bool, stdin io.Reader, terminal bool, out io.Writer) error {
	fmt.Fprintf(out, "Database: %s\n", dbPath)
	st, err := store.OpenReadOnly(dbPath)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("there is no such database")
	} else if err != nil {
		return err
	}
	defer st.Close()
	found, skipped, err := st.FindOrphanRows(ctx)
	if err != nil {
		return err
	}
	if !printOrphans(out, found, skipped) {
		fmt.Fprintln(out, "Nothing to clean; nothing was changed.")
		return nil
	}
	if !apply {
		if err := st.CheckSchema(ctx); err != nil {
			fmt.Fprintf(out, "\nNothing was changed. --apply would refuse: %v\n", err)
			return nil
		}
		for _, o := range found {
			if o.EmptyKey != "" {
				fmt.Fprintln(out, "\nNothing was changed. --apply would refuse while there are rows with an empty key.")
				return nil
			}
		}
		fmt.Fprintln(out, "\nNothing was changed. To delete the left-over rows, stop the Ratchet server and run\n`ratchet db clean-orphans --apply`.")
		return nil
	}
	for _, o := range found {
		if o.EmptyKey != "" {
			return errors.New("--apply refuses while there are rows with an empty key (see above), as it could not check its result. Nothing was changed")
		}
	}
	if !yes && !terminal {
		return errors.New("--apply asks for a confirmation, but the input is no terminal; add --yes to delete without one. Nothing was changed")
	}

	st.Close()
	x, err := store.OpenExclusive(dbPath)
	if errors.Is(err, store.ErrInUse) {
		return errors.New("another program has the database open, such as the Ratchet server: stop it and try again. Nothing was changed")
	} else if err != nil {
		return fmt.Errorf("%w. Nothing was changed", err)
	}
	defer x.Close()
	// From here on nobody else can write.
	if now, _, err := x.FindOrphanRows(ctx); err != nil {
		return err
	} else if !reflect.DeepEqual(now, found) {
		return errors.New("the database has changed since these rows were counted: run the command again. Nothing was changed")
	}
	fmt.Fprintf(out, `
--apply deletes the left-over rows counted above, for good. The rest stays:
  - Matrix: the rooms stay on the homeserver, with what was written there. When Ratchet
    next runs with the Matrix bridge on, its bots leave the rooms of the deleted Pods and
    bots and remove the owner from them, as after every delete of a Pod.
  - files of the deleted Pods in the data directory, and their containers, networks and
    volumes in the container engine (`+"`ratchet doctor`"+` looks for those)
  - backups. Deleted text can also stay in unused parts of the database file, which does
    not get smaller, until something overwrites it.

Before you go on:
  1. Stop the Ratchet server first. This command does not always notice a server of an
     older version. If one still runs, cancel now.
  2. If you have no copy of the database, cancel now and make one while the server is
     stopped: of %s, and of %[1]s-wal if there is one.
`, dbPath)
	if !yes {
		fmt.Fprint(out, "\nType \"delete\" to delete the rows: ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(line) != "delete" {
			return errors.New("canceled; nothing was changed")
		}
	}
	deletedRows, err := x.DeleteOrphanRows(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "\nDeleted:")
	printCounts(out, deletedRows)
	return nil
}

// printOrphans prints what FindOrphanRows returned, and reports whether any row of it is
// left over.
func printOrphans(out io.Writer, found []store.OrphanRows, skipped []string) bool {
	var left, inUse, empty []store.OrphanRows
	for _, o := range found {
		switch {
		case o.LeftOver():
			left = append(left, o)
		case o.Sender:
			inUse = append(inUse, o)
		default:
			empty = append(empty, o)
		}
	}
	if len(left) > 0 {
		fmt.Fprintln(out, "Left over from what was deleted:")
		printCounts(out, left)
	}
	if len(inUse) > 0 {
		fmt.Fprintln(out, "In use, never deleted here (rows of Pods that exist, sent from a deleted one):")
		printCounts(out, inUse)
	}
	for _, o := range empty {
		fmt.Fprintf(out, "%s: not removed by this command\n", emptyKey(o))
	}
	if len(skipped) > 0 {
		fmt.Fprintf(out, "Not checked in full, as they have a foreign key of a kind that this command does not know: %s\n", strings.Join(skipped, ", "))
	}
	return len(left) > 0
}

func printCounts(out io.Writer, rows []store.OrphanRows) {
	total := 0
	for _, o := range rows {
		fmt.Fprintf(out, "  %-22s %s of %s\n", o.Table, plural(o.Rows, "row"), deleted(o))
		total += o.Rows
	}
	fmt.Fprintf(out, "  %-22s %s\n", "total", plural(total, "row"))
}
