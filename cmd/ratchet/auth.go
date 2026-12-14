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

// runAuth implements `ratchet auth <bootstrap|invite|users|sessions|revoke-all>`.
func runAuth(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet auth <bootstrap|invite|users|sessions|revoke-all>")
		return 2
	}
	switch args[0] {
	case "bootstrap":
		return runAuthBootstrap(args[1:])
	case "invite":
		return runAuthInvite(args[1:])
	case "users":
		return runAuthUsers(args[1:])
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
		if u, uerr := st.GetUserByUsername(ctx, owner); uerr == nil {
			owner = u.ID
		} else if _, uerr := st.GetUser(ctx, owner); uerr != nil {
			// Fall back to first admin if default "owner" wasn't found by username.
			if users, lerr := st.ListUsers(ctx); lerr == nil {
				for _, cand := range users {
					if cand.Role == "admin" && !cand.Disabled {
						owner = cand.ID
						break
					}
				}
			}
		}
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

	setupURL := formatBootstrapSetupURL(cfg, raw)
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

func runAuthInvite(args []string) int {
	fs := flag.NewFlagSet("auth invite", flag.ContinueOnError)
	username := fs.String("username", "", "Optional suggested username for the invited user")
	role := fs.String("role", "user", "Role for the invited user: user or admin")
	ttl := fs.Duration("ttl", 24*time.Hour, "Invite lifetime (e.g. 24h, 72h)")
	maxPods := fs.Int("max-pods", 0, "Max Pods for the invited user (0 = global default / unlimited)")
	maxRunningPods := fs.Int("max-running-pods", 0, "Max concurrently running Pods (0 = global default / unlimited)")
	maxCPUs := fs.Float64("max-cpus", 0, "Max total CPUs across running Pods (0 = global default / unlimited)")
	maxMemMB := fs.Int64("max-memory-mb", 0, "Max total memory in MiB across running Pods (0 = global default / unlimited)")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet auth invite [--username NAME] [--role user|admin] [--ttl 24h] [--max-pods N] [--max-running-pods N] [--max-cpus F] [--max-memory-mb N]")
		return 2
	}

	inviteRole := strings.ToLower(strings.TrimSpace(*role))
	if inviteRole != "user" && inviteRole != "admin" {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: invalid --role %q (must be user or admin)\n", *role)
		return 2
	}
	if *ttl <= 0 || *ttl > 30*24*time.Hour {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: --ttl must be between 1s and 720h\n")
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	raw, hash, err := auth.GenerateToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: %v\n", err)
		return 1
	}
	now := time.Now().UTC()
	tok := model.AuthBootstrapToken{
		TokenHash:        hash,
		User:             strings.TrimSpace(*username),
		Purpose:          "invite",
		Role:             inviteRole,
		InvitedBy:        "cli",
		MaxPods:          *maxPods,
		MaxRunningPods:   *maxRunningPods,
		MaxTotalCPUs:     *maxCPUs,
		MaxTotalMemoryMB: *maxMemMB,
		CreatedAt:        now,
		ExpiresAt:        now.Add(*ttl),
	}
	if _, err := st.CreateBootstrapToken(ctx, tok); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: %v\n", err)
		return 1
	}

	inviteURL := formatInviteSetupURL(cfg, raw)
	fmt.Printf("Single-use invite link (role=%s, expires in %s):\n", inviteRole, ttl)
	if tok.User != "" {
		fmt.Printf("  suggested username: %s\n", tok.User)
	}
	fmt.Printf("  raw: %s\n", raw)
	fmt.Printf("  url: %s\n", inviteURL)
	return 0
}

func runAuthUsers(args []string) int {
	fs := flag.NewFlagSet("auth users", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth users: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	users, err := st.ListUsers(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth users: %v\n", err)
		return 1
	}
	if len(users) == 0 {
		fmt.Println("No users registered yet.")
		return 0
	}
	fmt.Printf("%-36s  %-18s  %-6s  %-8s  %-14s  %s\n", "ID", "USERNAME", "ROLE", "STATUS", "QUOTA(P/R)", "DISPLAY NAME")
	for _, u := range users {
		status := "active"
		if u.Disabled {
			status = "disabled"
		}
		quota := fmt.Sprintf("%d/%d", u.MaxPods, u.MaxRunningPods)
		fmt.Printf("%-36s  %-18s  %-6s  %-8s  %-14s  %s\n",
			u.ID, u.Username, u.Role, status, quota, u.DisplayName)
	}
	return 0
}
