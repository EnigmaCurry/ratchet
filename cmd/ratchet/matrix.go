package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/google/uuid"
)

func runMatrix(args []string) int {
	if len(args) != 1 || args[0] != "registration" {
		fmt.Fprintln(os.Stderr, "usage: ratchet matrix registration > ratchet-registration.yaml")
		return 2
	}
	return runMatrixRegistration(config.FromEnv(), os.Stdout, os.Stderr)
}

// runMatrixRegistration prints the appservice registration file. It works
// before the bridge is enabled, so the homeserver can be set up first.
func runMatrixRegistration(cfg config.Config, stdout, stderr io.Writer) int {
	if err := cfg.ValidateMatrix(); err != nil {
		fmt.Fprintf(stderr, "ratchet matrix registration: %v\n", err)
		return 1
	}
	out, err := matrix.RegistrationYAML(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "ratchet matrix registration: %v\n", err)
		return 1
	}
	if _, err := stdout.Write(out); err != nil {
		fmt.Fprintf(stderr, "ratchet matrix registration: %v\n", err)
		return 1
	}
	fmt.Fprintln(stderr, "This file contains secrets: keep it readable only by the homeserver.")
	if !cfg.MatrixEnabled {
		fmt.Fprintln(stderr, "The bridge is still off: set RATCHET_MATRIX_ENABLED=true and restart Ratchet once the homeserver has loaded this file.")
	}
	return 0
}

// matrixDoctorChecks tests the bridge's connection in both directions. It
// returns nothing while the bridge is disabled.
func matrixDoctorChecks(ctx context.Context, cfg config.Config, httpc *http.Client) []doctorCheck {
	if !cfg.MatrixEnabled {
		return nil
	}
	if cfg.ValidateMatrix() != nil {
		return nil // already reported by the config check
	}
	if httpc == nil {
		httpc = &http.Client{Timeout: 15 * time.Second}
	}
	client := matrix.NewClient(cfg, httpc)

	const maxDoctorClockSkew = 5 * time.Second
	var apiErr *matrix.APIError
	who, hsDate, err := client.WhoAmIWithDate(ctx)
	switch {
	case errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden):
		return []doctorCheck{{"matrix-homeserver", "FAIL", fmt.Sprintf("%v — install the output of `ratchet matrix registration` on the homeserver and restart it", err)}}
	case err != nil:
		return []doctorCheck{{"matrix-homeserver", "WARN", fmt.Sprintf("%s: %v", cfg.MatrixHomeserverURL, err)}}
	case who != matrix.BridgeBotID(cfg):
		return []doctorCheck{{"matrix-homeserver", "FAIL", fmt.Sprintf("the homeserver knows the bridge as %q, expected %q; check RATCHET_MATRIX_SERVER_NAME and RATCHET_MATRIX_PREFIX", who, matrix.BridgeBotID(cfg))}}
	}
	checks := []doctorCheck{{"matrix-homeserver", "PASS", fmt.Sprintf("%s accepts the token (%s)", cfg.MatrixHomeserverURL, who)}}
	if !hsDate.IsZero() {
		if skew := time.Since(hsDate); skew > maxDoctorClockSkew || skew < -maxDoctorClockSkew {
			checks = append(checks, doctorCheck{
				"matrix-clock",
				"WARN",
				fmt.Sprintf("homeserver clock differs from Ratchet by %s (Date: %s); sync both hosts with NTP or messages right after enabling may be dropped as stale",
					skew.Round(time.Second), hsDate.UTC().Format(time.RFC3339)),
			})
		}
	}

	rtt, err := client.Ping(ctx, uuid.NewString())
	switch code := matrix.ErrCode(err); {
	case err == nil:
		checks = append(checks, doctorCheck{"matrix-callback", "PASS", fmt.Sprintf("homeserver reached Ratchet at %s in %s", cfg.EffectiveMatrixAppserviceURL(), rtt)})
	case code == "M_UNRECOGNIZED":
		checks = append(checks, doctorCheck{"matrix-callback", "WARN", "this homeserver does not support appservice pings (Matrix 1.7), so its connection to Ratchet could not be tested"})
	default:
		checks = append(checks, doctorCheck{"matrix-callback", "FAIL", fmt.Sprintf("%v — Ratchet must be running with the bridge enabled, reachable from the homeserver at %s, with a TLS certificate the homeserver trusts", err, cfg.EffectiveMatrixAppserviceURL())})
	}
	return checks
}
