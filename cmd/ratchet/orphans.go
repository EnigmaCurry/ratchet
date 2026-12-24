package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const orphanCheck = "pod-orphans"

// orphanDoctorChecks reports containers, networks and volumes that no Pod uses under
// its present name (sandbox.FindOrphans). It changes nothing, and never fails doctor.
func orphanDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	skipped := func(why string) []doctorCheck {
		return []doctorCheck{{orphanCheck, "INFO", "check for left-over Pod resources skipped: " + why}}
	}
	if _, err := os.Stat(cfg.DBPath); err != nil {
		return skipped("no database yet")
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return skipped(fmt.Sprintf("open db %q: %v", cfg.DBPath, err))
	}
	defer st.Close()
	dc, err := sandbox.NewDockerClient(cfg.DockerHost)
	if err != nil {
		return skipped(err.Error())
	}
	var checks []doctorCheck
	id, err := config.ReadInstanceID(cfg.DataDir, cfg.InstanceID)
	if err != nil {
		checks = append(checks, doctorCheck{orphanCheck, "INFO", fmt.Sprintf("resources labelled for this instance not checked: %v", err)})
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	orphans, err := sandbox.FindOrphans(ctx, dc, id, st.ListPods)
	if err != nil {
		checks = append(checks, doctorCheck{orphanCheck, "INFO", "check for left-over Pod resources incomplete: " + strings.ReplaceAll(err.Error(), "\n", "; ")})
	}
	if len(orphans) == 0 {
		if err == nil {
			checks = append(checks, doctorCheck{orphanCheck, "PASS", "no left-over containers, networks or volumes found for the Pods of this database"})
		}
		return checks
	}
	for _, o := range orphans {
		status := "INFO"
		if o.Running && !o.Unsure {
			status = "WARN"
		}
		checks = append(checks, doctorCheck{orphanCheck, status, orphanText(o)})
	}
	return append(checks, doctorCheck{orphanCheck, "INFO", fmt.Sprintf("%d left over: Ratchet does not use, move or remove them; see \"Left-over Pod resources\" in docs/setup.md", len(orphans))})
}

func orphanText(o sandbox.Orphan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", o.Kind, o.Name)
	if o.Kind == "container" {
		b.WriteString(map[bool]string{true: " (running)", false: " (stopped)"}[o.Running])
	}
	switch o.Reason {
	case sandbox.OrphanOldName:
		fmt.Fprintf(&b, ": old-style name of Pod %q", o.PodSlug)
	case sandbox.OrphanOldSlug:
		fmt.Fprintf(&b, ": made for Pod %q when it had another slug", o.PodSlug)
	case sandbox.OrphanNoPod:
		b.WriteString(": made by this instance, but no Pod in its database has that name")
	}
	if o.Unsure {
		b.WriteString(", or the resource of a deleted Pod or of another Ratchet on this engine")
	}
	for i, s := range o.Siblings {
		b.WriteString(map[bool]string{true: "; now ", false: ", "}[i == 0])
		b.WriteString(s.Name + map[bool]string{true: " (exists)", false: " (does not exist)"}[s.Exists])
	}
	if o.Running && !o.Unsure {
		b.WriteString(". It uses CPU and memory that no quota counts, and Ratchet does not stop it")
	}
	return b.String()
}
