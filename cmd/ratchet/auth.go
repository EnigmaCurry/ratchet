package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// runAuth implements `ratchet auth <bootstrap|sessions|revoke-all>`.
func runAuth(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet auth <bootstrap|sessions|revoke-all>")
		return 2
	}
	switch args[0] {
	case "bootstrap":
		return runAuthBootstrap(args[1:])
	case "sessions":
		return runAuthSessions(args[1:])
	case "revoke-all":
		return runAuthRevokeAll(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "ratchet auth: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runAuthBootstrap(args []string) int {
	fs := flag.NewFlagSet("auth bootstrap", flag.ContinueOnError)
	user := fs.String("user", "", "Owner user name (default RATCHET_OWNER_USER or \"owner\")")
	ttl := fs.Duration("ttl", 15*time.Minute, "Token lifetime (e.g. 15m)")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet auth bootstrap [--user NAME] [--ttl 15m]")
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth bootstrap: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	owner := strings.TrimSpace(*user)
	if owner == "" {
		owner = strings.TrimSpace(cfg.OwnerUser)
	}
	if owner == "" {
		owner = "owner"
	}

	purpose := "bootstrap"
	if n, cerr := st.CountLoginCredentials(ctx); cerr == nil && n > 0 {
		purpose = "enroll"
	}

	raw, hash, err := auth.GenerateToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth bootstrap: %v\n", err)
		return 1
	}
	now := time.Now().UTC()
	if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: hash,
		User:      owner,
		Purpose:   purpose,
		CreatedAt: now,
		ExpiresAt: now.Add(*ttl),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth bootstrap: %v\n", err)
		return 1
	}

	setupURL := "/login#bootstrap=" + raw
	if origin := cfg.EffectiveOrigin(); origin != "" {
		setupURL = origin + setupURL
	}
	fmt.Printf("Bootstrap token (purpose=%s, user=%q, expires in %s):\n", purpose, owner, ttl)
	fmt.Printf("  raw: %s\n", raw)
	fmt.Printf("  url: %s\n", setupURL)
	return 0
}

func runAuthSessions(args []string) int {
	fs := flag.NewFlagSet("auth sessions", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth sessions: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	sessions, err := st.ListAllAuthSessions(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth sessions: %v\n", err)
		return 1
	}
	if len(sessions) == 0 {
		fmt.Println("No active login sessions.")
		return 0
	}
	fmt.Printf("%-36s  %-24s  %-15s  %-24s  %s\n", "ID", "USER", "IP", "LAST SEEN", "EXPIRES")
	for _, s := range sessions {
		fmt.Printf("%-36s  %-24s  %-15s  %-24s  %s\n",
			s.ID, s.User, s.IP, s.LastSeenAt.UTC().Format(time.RFC3339), s.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return 0
}

func runAuthRevokeAll(args []string) int {
	fs := flag.NewFlagSet("auth revoke-all", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth revoke-all: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	n, err := st.RevokeAllAuthSessions(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth revoke-all: %v\n", err)
		return 1
	}
	fmt.Printf("Revoked %d login session(s).\n", n)
	return 0
}
