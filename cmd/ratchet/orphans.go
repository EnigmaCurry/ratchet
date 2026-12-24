package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const orphanCheck = "pod-orphans"

// orphanDoctorChecks reports containers, networks and volumes that no Pod uses under
// its present name (sandbox.FindOrphans). It changes nothing on the engine or in the
// database, and never fails doctor.
func orphanDoctorChecks(ctx context.Context, cfg config.Config) (checks []doctorCheck) {
	add := func(status, detail string) {
		checks = append(checks, doctorCheck{orphanCheck, status, oneLine(detail)})
	}
	const skipped, incomplete = "check for left-over Pod resources skipped: ", "check for left-over Pod resources incomplete: "
	if _, err := os.Stat(cfg.DBPath); err != nil {
		add("INFO", skipped+"no database yet")
		return checks
	}
	dc, err := sandbox.NewDockerClient(cfg.DockerHost)
	if err != nil {
		add("INFO", skipped+err.Error())
		return checks
	}
	id, idErr := config.ReadInstanceID(cfg.DataDir, cfg.InstanceID)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var dbErr error
	orphans, err := sandbox.FindOrphans(ctx, dc, id, func(ctx context.Context) (pods []model.Pod, err error) {
		pods, dbErr = store.ReadPodNames(ctx, cfg.DBPath)
		return pods, dbErr
	})
	if dbErr != nil {
		add("INFO", fmt.Sprintf("%sdatabase %q: %v", skipped, cfg.DBPath, dbErr))
		return checks
	}
	if idErr != nil {
		add("INFO", fmt.Sprintf("resources labelled for this instance not checked: %v", idErr))
	}
	if err != nil {
		add("INFO", incomplete+clip(err.Error(), 600))
	}
	if len(orphans) == 0 {
		if err == nil {
			add("PASS", "no left-over containers, networks or volumes found for the Pods of this database")
		}
		return checks
	}
	for _, o := range orphans {
		status := "INFO"
		if o.Running && !o.HashLike {
			status = "WARN"
		}
		add(status, orphanText(o))
	}
	add("INFO", fmt.Sprintf("%d found: Ratchet does not use, move or remove them; before you change any, see \"Left-over Pod resources\" in docs/setup.md", len(orphans)))
	return checks
}

// orphanText describes o. Only what is labelled for this instance is said to be its:
// a name proves nothing.
func orphanText(o sandbox.Orphan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %q", o.Kind, o.Name)
	if o.Kind == "container" {
		b.WriteString(map[bool]string{true: " (running)", false: " (stopped)"}[o.Running])
	}
	const maybe = ". If it is left over, no quota counts the CPU and memory it uses, and Ratchet does not stop it"
	quota := ". No quota counts the CPU and memory it uses, and Ratchet does not stop it"
	switch o.Reason {
	case sandbox.OrphanOldName:
		fmt.Fprintf(&b, ": old-style name of Pod %q; left over from it, or ", o.PodSlug)
		if o.HashLike {
			b.WriteString("of another Pod, or ")
		}
		b.WriteString("of another Ratchet on this engine")
		quota = maybe
	case sandbox.OrphanOldSlug:
		fmt.Fprintf(&b, ": its name has the hash of Pod %q with another slug; left over from when it had that, or of another Ratchet on this engine", o.PodSlug)
		quota = maybe
	case sandbox.OrphanNoPod:
		b.WriteString(": made by this instance, but no Pod in its database has that name")
	}
	for i, s := range o.Siblings {
		b.WriteString(map[bool]string{true: "; the Pod now uses ", false: ", "}[i == 0])
		fmt.Fprintf(&b, "%q%s", s.Name, map[bool]string{true: " (exists)", false: " (does not exist)"}[s.Exists])
	}
	if o.Running {
		b.WriteString(quota)
	}
	return b.String()
}

// clip cuts s to at most n bytes, and says so.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + " ... (cut)"
}

// oneLine makes s fit for one line of a terminal: what an engine sends could else
// overwrite the line, or look like another check's.
func oneLine(s string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(strings.TrimSpace(s), "\n", "; ") {
		if strconv.IsPrint(r) {
			b.WriteRune(r)
		} else {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		}
	}
	return b.String()
}
