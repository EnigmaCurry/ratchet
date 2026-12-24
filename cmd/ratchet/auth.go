package main

import (
	"context"
	"errors"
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

	// An explicit --user (or RATCHET_OWNER_USER) must name an existing account;
	// without one, a recovery token targets the first active admin.
	target := strings.TrimSpace(*user)
	explicit := target != ""
	if !explicit {
		if v, ok := os.LookupEnv("RATCHET_OWNER_USER"); ok && strings.TrimSpace(v) != "" {
			target, explicit = strings.TrimSpace(v), true
		}
	}
	purpose, owner, label, err := resolveBootstrapTarget(ctx, st, target, explicit, cfg.OwnerUser)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth bootstrap: %v\n", err)
		return 1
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
	if purpose == "enroll" {
		fmt.Printf("Recovery token: adds a passkey to the existing account %s (expires in %s):\n", label, ttl)
	} else {
		fmt.Printf("Bootstrap token: creates the first admin account %s (expires in %s):\n", label, ttl)
	}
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
	st, err := openStoreToRead(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("No active login sessions.")
		return 0
	}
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
	grantorRef := fs.String("grantor", "", "Admin username or user ID granting --default-model/--vision-model (defaults to first active admin)")
	defaultModelRef := fs.String("default-model", "", "Optional admin-owned LLM model (ID, model_id, or display name) granted as invitee's default")
	visionModelRef := fs.String("vision-model", "", "Optional admin-owned LLM model granted as invitee's default vision model")
	maxPods := fs.Int("max-pods", 0, "Max Pods for the invited user (0 = global default / unlimited)")
	maxRunningPods := fs.Int("max-running-pods", 0, "Max concurrently running Pods (0 = global default / unlimited)")
	maxCPUs := fs.Float64("max-cpus", 0, "Max total CPUs across running Pods (0 = global default / unlimited)")
	maxMemMB := fs.Int64("max-memory-mb", 0, "Max total memory in MiB across running Pods (0 = global default / unlimited)")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet auth invite [--username NAME] [--role user|admin] [--ttl 24h] [--default-model REF] [--vision-model REF] [--grantor ADMIN] [--max-pods N] [--max-running-pods N] [--max-cpus F] [--max-memory-mb N]")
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

	invitedBy := "cli"
	var grantedModelID, grantedModelName string
	var grantedVisionID, grantedVisionName string
	if strings.TrimSpace(*defaultModelRef) != "" || strings.TrimSpace(*visionModelRef) != "" {
		grantor, gerr := resolveLLMCLIUser(ctx, st, cfg, *grantorRef, false)
		if gerr != nil {
			fmt.Fprintf(os.Stderr, "ratchet auth invite: resolve grantor admin: %v\n", gerr)
			return 1
		}
		if grantor.Disabled || !grantor.IsAdmin() {
			fmt.Fprintf(os.Stderr, "ratchet auth invite: grantor %q must be an active administrator\n", grantor.Username)
			return 1
		}
		invitedBy = grantor.ID
		if strings.TrimSpace(*defaultModelRef) != "" {
			m, ep, merr := resolveOwnedModelByRef(ctx, st, grantor.ID, *defaultModelRef)
			if merr != nil {
				fmt.Fprintf(os.Stderr, "ratchet auth invite: --default-model: %v\n", merr)
				return 1
			}
			if !m.Enabled || !ep.Enabled {
				fmt.Fprintf(os.Stderr, "ratchet auth invite: --default-model %q (or its endpoint) is disabled\n", m.DisplayName)
				return 1
			}
			grantedModelID = m.ID
			grantedModelName = m.DisplayName
		}
		if strings.TrimSpace(*visionModelRef) != "" {
			vm, vep, merr := resolveOwnedModelByRef(ctx, st, grantor.ID, *visionModelRef)
			if merr != nil {
				fmt.Fprintf(os.Stderr, "ratchet auth invite: --vision-model: %v\n", merr)
				return 1
			}
			if !vm.Enabled || !vep.Enabled {
				fmt.Fprintf(os.Stderr, "ratchet auth invite: --vision-model %q (or its endpoint) is disabled\n", vm.DisplayName)
				return 1
			}
			grantedVisionID = vm.ID
			grantedVisionName = vm.DisplayName
		}
	}

	if err := model.CheckUserQuota(*maxCPUs, *maxMemMB); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: %v\n", err)
		return 1
	}
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet auth invite: %v\n", err)
		return 1
	}
	now := time.Now().UTC()
	tok := model.AuthBootstrapToken{
		TokenHash:               hash,
		User:                    strings.TrimSpace(*username),
		Purpose:                 "invite",
		Role:                    inviteRole,
		InvitedBy:               invitedBy,
		GrantedLLMModelID:       grantedModelID,
		GrantedVisionLLMModelID: grantedVisionID,
		MaxPods:                 *maxPods,
		MaxRunningPods:          *maxRunningPods,
		MaxTotalCPUs:            *maxCPUs,
		MaxTotalMemoryMB:        *maxMemMB,
		CreatedAt:               now,
		ExpiresAt:               now.Add(*ttl),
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
	if grantedModelName != "" {
		fmt.Printf("  default model: %s\n", grantedModelName)
	}
	if grantedVisionName != "" {
		fmt.Printf("  vision model: %s\n", grantedVisionName)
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
	st, err := openStoreToRead(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("No users registered yet.")
		return 0
	}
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

// resolveBootstrapTarget decides what `ratchet auth bootstrap` mints. With no
// login passkey yet it is a first-run "bootstrap" token whose user is only the
// suggested admin name. Otherwise it is a recovery ("enroll") token bound to an
// existing account's immutable ID: the explicitly named account (by username
// or ID), or the first active admin when none was named. An explicit name that
// matches no account is an error, never a fallback to another account.
func resolveBootstrapTarget(ctx context.Context, st *store.SQLiteStore, target string, explicit bool, defaultOwner string) (purpose, userID, label string, err error) {
	n, err := st.CountLoginCredentials(ctx)
	if err != nil {
		return "", "", "", err
	}
	if n == 0 {
		name := target
		if name == "" {
			name = strings.TrimSpace(defaultOwner)
		}
		if name == "" {
			name = "owner"
		}
		return "bootstrap", name, fmt.Sprintf("(suggested username %q)", name), nil
	}

	users, err := st.ListUsers(ctx)
	if err != nil {
		return "", "", "", err
	}
	describe := func(u model.User) string {
		return fmt.Sprintf("%q (id %s, role %s)", u.Username, u.ID, u.Role)
	}
	if explicit {
		u, uerr := st.GetUserByUsername(ctx, target)
		if uerr != nil {
			u, uerr = st.GetUser(ctx, target)
		}
		if uerr == nil {
			if u.Disabled {
				return "", "", "", fmt.Errorf("account %s is disabled", describe(u))
			}
			return "enroll", u.ID, describe(u), nil
		}
		// A database from before the users table: its sole legacy owner has
		// passkeys but no user row until the next sign-in.
		if len(users) == 0 {
			if owner, oerr := st.GetLoginOwnerUser(ctx); oerr == nil && owner == target {
				return "enroll", owner, fmt.Sprintf("%q", owner), nil
			}
		}
		return "", "", "", fmt.Errorf("no account named %q; list accounts with `ratchet auth users`", target)
	}
	for _, u := range users {
		if u.Role == model.UserRoleAdmin && !u.Disabled {
			return "enroll", u.ID, describe(u), nil
		}
	}
	if len(users) == 0 {
		if owner, oerr := st.GetLoginOwnerUser(ctx); oerr == nil && owner != "" {
			return "enroll", owner, fmt.Sprintf("%q", owner), nil
		}
	}
	return "", "", "", fmt.Errorf("no active admin account found; pass --user NAME")
}
