package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const parkedEventsCheck = "parked-events"

// parkedEventsDoctorChecks counts the events that an older version left waiting for the end
// of a budget pause that is over. It opens the database to read, and changes nothing.
func parkedEventsDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	line := func(status, detail string) []doctorCheck {
		return []doctorCheck{{parkedEventsCheck, status, oneLine(detail)}}
	}
	const skipped = "check for events that nothing resumes skipped: "
	st, err := store.OpenReadOnly(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		return line("INFO", skipped+"no database yet")
	} else if err != nil {
		return line("INFO", skipped+err.Error())
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(ctx, orphanRowsTimeout)
	defer cancel()
	events, bots, err := st.CountStrandedBudgetEvents(ctx)
	if err != nil {
		return line("INFO", skipped+err.Error())
	}
	if events == 0 {
		return line("PASS", "no event waits for a budget pause that is over")
	}
	return line("WARN", fmt.Sprintf("%s of %s: waiting for the end of a budget pause that is over, so not answered. Ratchet does not run old events by itself (see \"Events left by a budget pause\" in docs/setup.md)",
		plural(events, "event"), plural(bots, "bot")))
}
