package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/push"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/skills"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/tlsutil"
	"github.com/EnigmaCurry/ratchet/internal/transcribe"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/EnigmaCurry/ratchet/internal/web"
)

func main() {
	args, envFile := stripEnvFileFlag(os.Args[1:])
	run := subcommand(args, &envFile)

	// First of all when serving, before anything that touches a file: until
	// then SIGHUP still kills the process. Subcommands keep the default action.
	var hup chan os.Signal
	var terminalClosed func()
	if run == nil {
		hup, terminalClosed = catchServeSignals()
	}

	// Pre-load optional --env-file (or RATCHET_ENV_FILE) before running any
	// subcommand so all commands (serve, auth, tls, doctor, vault-reset) share
	// consistent environment resolution.
	if envFile == "" {
		envFile = strings.TrimSpace(os.Getenv("RATCHET_ENV_FILE"))
	}
	if envFile != "" {
		if err := config.LoadEnvFile(envFile); err != nil {
			log.Fatalf("ratchet: load env file %q: %v", envFile, err)
		}
	}

	if run != nil {
		os.Exit(run(args[1:]))
	}

	cfg := config.FromEnv()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("ratchet: invalid configuration: %v", err)
	}
	for _, w := range cfg.LimitWarnings {
		log.Printf("ratchet [WARN] %s", w)
	}
	tlsMgr := tlsutil.NewManager(cfg)
	if cfg.EffectiveTLSMode() == "files" {
		// Even when SIGHUP was ignored (nohup): here it reloads the certificate.
		signal.Notify(hup, syscall.SIGHUP)
	}
	go tlsMgr.HandleSIGHUP(hup, terminalClosed)

	for _, dir := range []string{cfg.DataDir, cfg.BlobsDir, cfg.GlobalSkillsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatalf("ratchet: create data dir %q: %v", dir, err)
		}
	}
	cfg, err := cfg.WithInstanceID()
	if err != nil {
		log.Fatalf("ratchet: instance id: %v", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("ratchet: open store %q: %v", cfg.DBPath, err)
	}
	defer st.Close()
	if n, err := st.DeleteAbandonedAdmissions(context.Background()); err != nil {
		log.Fatalf("ratchet: remove messages that were not taken in completely: %v", err)
	} else if n > 0 {
		log.Printf("ratchet: removed %d mailbox event(s) that the last run had not taken in completely", n)
	}
	// Bots created under the old 32768 default move to the current default once.
	if n, err := st.MigrateLegacyContextWindow(context.Background(), cfg.DefaultContextTokens); err != nil {
		log.Fatalf("ratchet: migrate bot context windows: %v", err)
	} else if n > 0 {
		log.Printf("ratchet: moved %d bot(s) from the old %d-token default context window to %d", n, store.LegacyDefaultContextWindow, cfg.DefaultContextTokens)
	}

	// Custom sandbox images are admin-only: default rows move to "" (follow
	// RATCHET_SANDBOX_IMAGE), admin-owned custom images are recorded as set by
	// their owner, and non-admins' custom images are quarantined (once).
	imgMig, err := st.MigrateSandboxImages(context.Background(), cfg.SandboxImage)
	if err != nil {
		log.Fatalf("ratchet: migrate pod sandbox images: %v", err)
	}
	if imgMig.Defaulted > 0 || imgMig.Approved > 0 || len(imgMig.Quarantined) > 0 {
		log.Printf("ratchet: pod sandbox images: %d moved to the server default, %d admin-owned custom image(s) kept, %d custom image(s) quarantined until an admin approves them", imgMig.Defaulted, imgMig.Approved, len(imgMig.Quarantined))
	}
	for _, q := range imgMig.Quarantined {
		log.Printf("ratchet [WARN] pod %s (%s): custom sandbox image %q quarantined: awaiting admin approval", q.PodSlug, q.PodID, q.SandboxImage)
	}

	sealer := secrets.NewFileSealer(cfg.SecretsKeyFile)
	sealer.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedSecrets(context.Background())
	})
	if serr := sealer.VerifyKeyIfSealed(); serr != nil {
		log.Fatalf("ratchet: %v", serr)
	}
	st.SetSealer(sealer)
	switch n, unreadable, serr := st.SealStoredSecrets(context.Background()); {
	case errors.Is(serr, secrets.ErrKeyUnavailable):
		log.Printf("ratchet [WARN] image API keys, webhook secrets or push keys are still stored in plain, and new ones are refused, until the secrets key file can be used: %v", serr)
	case serr != nil:
		log.Fatalf("ratchet: %v", serr)
	default:
		if n > 0 {
			log.Printf("ratchet: sealed %d stored secret(s) with the secrets key file", n)
		}
		if unreadable > 0 {
			log.Printf("ratchet [WARN] %d stored image API key(s), webhook secret(s) or push key(s) do not open with the secrets key file: restore the right file, or enter them again", unreadable)
		}
	}
	if done, serr := st.ScrubSealedSecrets(context.Background()); serr != nil {
		log.Printf("ratchet [WARN] old copies of secrets that were stored in plain can remain in the database file; the next start tries again: %v", serr)
	} else if done {
		log.Printf("ratchet: the database is rewritten")
	}
	faults, herr := st.WebhookFaults(context.Background())
	if herr != nil {
		log.Printf("ratchet [WARN] checking the secrets of the webhooks: %v", herr)
	}
	for _, warning := range webhookWarnings(faults) {
		log.Printf("ratchet [WARN] %s", warning)
	}

	vt := vault.New()
	sb, err := newSandbox(cfg, st, vt)
	if err != nil {
		log.Fatalf("ratchet: init sandbox manager (%s): %v", cfg.DockerHost, err)
	}
	st.SetKeyring(vt)
	go func() {
		// The first start of a Pod waits for this; if it fails, that and the reaper
		// try again. The reaper stops an idle Pod that is counted.
		if cerr := sb.CountRunningPods(context.Background()); cerr != nil {
			log.Printf("ratchet [WARN] count the running Pods for the user quotas: %v", cerr)
		}
	}()
	go func() {
		probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sb.RuntimeInfo(probeCtx)
	}()

	// Stage 2: one-time import of legacy RATCHET_LLM_* env vars into the first
	// active admin's account (with grants to existing users), plus deprecation
	// warnings when any legacy LLM env vars are still set.
	legacyLLM := config.ReadLegacyLLMEnv()
	if len(legacyLLM.SetVars) > 0 {
		log.Printf("ratchet [WARN] deprecated daemon-level LLM env vars set (%s): LLM endpoints and models are now configured per user in the web UI or via `ratchet llm`; remove these variables from your environment after upgrade", strings.Join(legacyLLM.SetVars, ", "))
	}
	for _, w := range cfg.DeprecatedVoiceKeyWarnings() {
		log.Printf("ratchet [WARN] %s", w)
	}
	if impRes, ierr := st.ImportLegacyLLMEnv(context.Background(), sealer, legacyLLM); ierr != nil {
		log.Fatalf("ratchet: import legacy LLM environment: %v", ierr)
	} else if !impRes.Skipped {
		log.Printf("ratchet: imported legacy LLM env into admin %s (endpoint=%s, default_model=%s, vision_model=%s, granted_users=%d, mapped_bots=%d, unmatched_bots=%d)",
			impRes.AdminUserID, impRes.EndpointID, impRes.DefaultModelID, impRes.VisionModelID, impRes.GrantedUsers, impRes.MappedBots, len(impRes.UnmatchedBots))
		for _, ub := range impRes.UnmatchedBots {
			log.Printf("ratchet [WARN] pod %s bot %s: unmatched legacy model=%q vision=%q switched to Account Default (notice_written=%v)",
				ub.PodSlug, ub.BotName, ub.LegacyModel, ub.LegacyVision, ub.NoticeWritten)
		}
	} else if len(impRes.UnmatchedBots) > 0 {
		for _, ub := range impRes.UnmatchedBots {
			log.Printf("ratchet [WARN] pod %s bot %s: legacy model=%q vision=%q switched to Account Default (no legacy LLM env configured; notice_written=%v)",
				ub.PodSlug, ub.BotName, ub.LegacyModel, ub.LegacyVision, ub.NoticeWritten)
		}
	}

	llmRouter := llm.NewRouter(st, sealer, cfg)
	defer llmRouter.Close()

	searcher := web.NewSearcher(cfg.SearXNGURL, cfg.SearXNGAuthHeader, nil)
	fetcher := web.NewFetcher(cfg.AllowPrivateFetch)
	skillMgr := skills.NewManager(cfg.GlobalSkillsDir, st, sb)
	blobStore := compaction.NewBlobStore(cfg.BlobsDir, cfg.BlobSpillBytes)
	blobStore.SetKeyring(func(ctx context.Context, podID string) (bool, error) {
		p, err := st.GetPod(ctx, podID)
		return p.Encrypted, err
	}, vt)
	compactor := compaction.NewCompactor(st, llmRouter, cfg.CompactHighPct, cfg.CompactLowPct, cfg.DefaultContextTokens)
	hub := actor.NewEventHub()
	hub.SetPodAccessChecker(func(userID, podID string) bool {
		ok, cerr := st.CheckPodAccess(context.Background(), userID, podID, model.PodRoleViewer)
		return cerr == nil && ok
	})
	logBuf := actor.NewLogBuffer(200, hub)
	for _, q := range imgMig.Quarantined {
		logBuf.Record(model.LogEntry{
			Level:   "warn",
			Source:  "sandbox",
			PodID:   q.PodID,
			PodSlug: q.PodSlug,
			Message: "Custom sandbox image quarantined",
			Details: fmt.Sprintf("Image %q was set by a non-admin; the Pod will not start until an admin approves it or the owner resets it to the server default.", q.SandboxImage),
		})
	}
	// Once, after custom images became admin-only: remove this instance's
	// derived per-Pod images built before then (and stop containers running
	// one); other instances' and unlabelled ones stay. Such
	// an image may sit on a tenant base whose inherited labels name the
	// operator's base; all are rebuilt on demand. Done before any Pod boots;
	// on failure it is retried at the next start.
	// Until the purge is recorded, the sandbox reuses no derived image it did
	// not build itself (SetDerivedPodImagesPurged).
	if done, herr := st.HasMigration(context.Background(), store.MigrationDerivedPodImagesPurged); herr != nil {
		log.Printf("ratchet [WARN] derived pod image purge: %v", herr)
	} else if done {
		sb.SetDerivedPodImagesPurged()
	} else {
		pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		pods, perr := st.ListPods(pctx)
		if perr == nil {
			var n int
			n, perr = sb.PurgeDerivedPodImages(pctx, pods)
			if n > 0 {
				log.Printf("ratchet: removed %d derived pod image(s) built before custom images became admin-only; they are rebuilt on demand", n)
			}
		}
		if perr == nil {
			perr = st.RecordMigration(pctx, store.MigrationDerivedPodImagesPurged)
		}
		if perr == nil {
			sb.SetDerivedPodImagesPurged()
		}
		pcancel()
		if perr != nil {
			log.Printf("ratchet [WARN] derived pod image purge (retried at next start): %v", perr)
		}
	}
	// Stop any container still running from a quarantined image (one started
	// before images became admin-only; the sandbox refuses to boot it again),
	// and the containers of Pods the migration moved to the default image
	// (they may run an image built on the old base; the sandbox rebuilds a
	// derived image whose recorded base is not the current one).
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		pods, perr := st.ListPods(ctx)
		if perr != nil {
			log.Printf("ratchet [WARN] sandbox image sweep: list pods: %v", perr)
			return
		}
		defaulted := map[string]bool{}
		for _, id := range imgMig.DefaultedPodIDs {
			defaulted[id] = true
		}
		for _, p := range pods {
			if defaulted[p.ID] || p.SandboxImageStatusFor(cfg.SandboxImage) == model.SandboxImageStatusQuarantined {
				if rerr := sb.ResetPodVM(ctx, p); rerr != nil && !errors.Is(rerr, sandbox.ErrNotFound) {
					log.Printf("ratchet [WARN] sandbox image sweep: stop pod %s: %v", p.Slug, rerr)
				}
			}
		}
	}()

	transcriber := transcribe.NewClient(cfg.STTBaseURL, cfg.STTAPIKey, cfg.STTModel, cfg.STTLanguage, cfg.STTTranscriptMode, nil)
	phononClient := tts.NewClient(cfg.TTSBaseURL, cfg.TTSAPIKey, cfg.TTSDefaultVoice, nil)
	caramelClient := tts.NewCaramelClient(tts.CaramelOptions{
		BaseURL: cfg.CaramelBaseURL,
		APIKey:  cfg.CaramelAPIKey,
		Tone:    cfg.CaramelTone,
		Gain:    cfg.CaramelGain,
		Steps:   cfg.CaramelSteps,
		Stream:  tts.Bool(cfg.CaramelStream),
	}, nil)
	synthesizer := tts.NewMultiClient(phononClient, caramelClient, cfg.TTSDefaultVoice)
	imageGen := imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel, nil)

	pushNotifier := push.NewNotifier(cfg, st, hub, func(pod model.Pod) bool {
		locked, _ := vt.PodLockState(pod)
		return locked
	})
	defer pushNotifier.Close()

	llmRouter.SetBudgetNoticeHandler(func(n model.LLMBudgetNotice) {
		if hub != nil {
			hub.Publish(model.SSEEvent{
				Type:    "llm_budget_notice",
				UserID:  n.OwnerUserID,
				Payload: n,
			})
			hub.Publish(model.SSEEvent{
				Type:    "account_llm_updated",
				UserID:  n.OwnerUserID,
				Payload: map[string]any{"user_id": n.OwnerUserID},
			})
		}
		if pushNotifier != nil {
			who := strings.TrimSpace(n.GranteeUsername)
			if who != "" {
				who = "@" + who
			} else if dn := strings.TrimSpace(n.GranteeDisplayName); dn != "" {
				who = dn
			} else {
				who = "A grantee"
			}
			mdl := strings.TrimSpace(n.ModelLabel)
			if mdl == "" {
				mdl = "a shared model"
			}
			title := fmt.Sprintf("Shared model budget at 80%% (%s)", mdl)
			body := fmt.Sprintf("%s has used %d / %d tokens this %s on %s.",
				who, n.TokensUsed, n.TokenLimit, n.BudgetPeriod, mdl)
			if n.Threshold == model.BudgetNoticeThresholdLimit {
				title = fmt.Sprintf("Shared model budget reached (%s)", mdl)
				body = fmt.Sprintf("%s reached the %d token %s limit on %s (resets %s UTC).",
					who, n.TokenLimit, n.BudgetPeriod, mdl, n.ResetAt.UTC().Format("2006-01-02 15:04"))
			}
			pushNotifier.NotifyUserEvent(context.Background(), n.OwnerUserID, model.PushPayload{
				Kind:     "alert",
				Title:    title,
				Body:     body,
				DeepLink: "/#/account/llm",
			})
		}
	})

	engine := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       llmRouter,
		Searcher:  searcher,
		Fetcher:   fetcher,
		Skills:    skillMgr,
		Blobs:     blobStore,
		Compactor: compactor,
		Hub:       hub,
		Logs:      logBuf,
		ImageGen:  imageGen,
		IsPodLocked: func(pod model.Pod) bool {
			locked, _ := vt.PodLockState(pod)
			return locked
		},
		PeekPodDEK:   vt.PeekPodDEK,
		PushNotifier: pushNotifier,
	})

	var authMiddleware func(http.Handler) http.Handler
	switch cfg.EffectiveAuthMode() {
	case "fido":
		authMiddleware = auth.SessionMiddleware(auth.SessionMiddlewareOptions{
			LookupSession: st.GetAuthSessionByTokenHash,
			TouchSession:  st.TouchAuthSession,
			CheckUserActive: func(ctx context.Context, userID string) bool {
				u, uerr := st.GetUser(ctx, userID)
				if uerr != nil {
					return true
				}
				return !u.Disabled
			},
			SecureCookies: cfg.SecureCookies(),
		})
	case "dev":
		authMiddleware = auth.DevMiddleware(cfg.DevUser)
	default:
		authMiddleware = auth.Middleware(cfg.AuthUserHeader, cfg.DevUser)
	}

	var bridge *matrix.Bridge
	if cfg.MatrixEnabled {
		bridge = matrix.New(cfg, st, engine, hub)
	} else if err := st.SuspendMatrixRooms(context.Background()); err != nil {
		log.Printf("ratchet [WARN] suspend matrix rooms: %v", err)
	}

	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Skills:          skillMgr,
		Hub:             hub,
		Logs:            logBuf,
		Actor:           engine,
		Vault:           vt,
		Secrets:         sealer,
		LLM:             llmRouter,
		LLMRouter:       llmRouter,
		Transcriber:     transcriber,
		TTS:             synthesizer,
		ImageGen:        imageGen,
		SearXNGEnabled:  searcher.Enabled(),
		AuthMiddleware:  authMiddleware,
		UserFromContext: auth.UserFromContext,
		VerifyWebhook:   auth.VerifyWebhook,
		UIHandler:       ui.Handler(),
		Presence:        hub,
		Push:            pushNotifier,
		Matrix:          bridge,
	})
	engine.SetPreviewController(srv)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sb.SetVMStatusCallback(func(st model.PodVMStatus) {
		hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: st.PodID, Payload: st})
		srv.NotePodVMStatus(st)
	})
	sb.SetServicesCallback(func(ev podsvc.Event) {
		hub.Publish(model.SSEEvent{Type: "pod_services", PodID: ev.PodID, Payload: ev})
	})
	sb.StartReaper(ctx)
	if pods, perr := st.ListPods(ctx); perr == nil {
		vt.LockedAtStart(pods)
		go func(pods []model.Pod) {
			for _, p := range pods {
				if p.Encrypted {
					continue // see LockedAtStart
				}
				if bots, berr := st.ListBotsByPod(ctx, p.ID); berr == nil && len(bots) == 0 {
					stopBotlessPod(ctx, sb.ResetPodVM, p)
					continue
				}
				_, _ = sb.PodStatus(ctx, p)
			}
		}(pods)
	}
	vt.StartAutoLocker(ctx, 15*time.Second)
	if err := engine.Start(ctx); err != nil {
		log.Fatalf("ratchet: start actor engine: %v", err)
	}

	// Roll up raw token usage ledger rows older than 30 UTC days at startup and
	// hourly thereafter. The rollup is transactional and idempotent.
	if res, rerr := st.RollupLLMUsage(ctx, time.Now().UTC()); rerr != nil {
		log.Printf("ratchet [WARN] startup llm usage rollup: %v", rerr)
	} else if res.RawRowsRolled > 0 {
		log.Printf("ratchet: rolled up %d llm usage row(s) across %d day(s)", res.RawRowsRolled, res.DaysProcessed)
	}
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if res, rerr := st.RollupLLMUsage(ctx, now.UTC()); rerr != nil {
					log.Printf("ratchet [WARN] hourly llm usage rollup: %v", rerr)
				} else if res.RawRowsRolled > 0 {
					log.Printf("ratchet: rolled up %d llm usage row(s) across %d day(s)", res.RawRowsRolled, res.DaysProcessed)
				}
			}
		}
	}()

	if cfg.EffectiveAuthMode() == "fido" {
		// Hourly cleanup of expired login sessions and consumed bootstrap tokens.
		go func() {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if n, err := st.PruneExpiredAuthSessions(ctx); err != nil {
						log.Printf("ratchet [ERROR] prune auth sessions: %v", err)
					} else if n > 0 {
						log.Printf("ratchet: pruned %d expired auth session(s)/token(s)", n)
					}
				}
			}
		}()

		if n, err := st.CountLoginCredentials(ctx); err == nil && n == 0 {
			raw, hash, terr := auth.GenerateToken()
			if terr == nil {
				user := strings.TrimSpace(cfg.OwnerUser)
				if user == "" {
					user = "owner"
				}
				if _, cerr := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
					TokenHash: hash,
					User:      user,
					Purpose:   "bootstrap",
					CreatedAt: time.Now().UTC(),
					ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
				}); cerr == nil {
					setupURL := formatBootstrapSetupURL(cfg, raw)
					log.Printf("ratchet: one-time setup token (expires in 15m): %s", setupURL)
				} else {
					log.Printf("ratchet [ERROR] mint bootstrap token: %v", cerr)
				}
			}
		}
	}

	listenAddr := cfg.EffectiveListenAddr()
	epCount, modelCount, _ := st.CountLLMEndpointsAndModels(context.Background())
	log.Printf("ratchet control plane listening on %s (auth=%s, tls=%s, docker=%s, llm_endpoints=%d, llm_models=%d, searxng=%v, stt=%v, tts=%v, dev_user=%v)",
		listenAddr, cfg.EffectiveAuthMode(), cfg.EffectiveTLSMode(), cfg.DockerHost, epCount, modelCount, searcher.Enabled(), transcriber.Enabled(), synthesizer.Enabled(), cfg.DevUser != "")
	if cfg.PreviewEnabled() {
		log.Printf("ratchet: Pod Preview enabled on %s (needs wildcard DNS and a certificate for that name)", cfg.PreviewWildcard())
	}
	if bridge != nil {
		bridge.Start(ctx)
		defer func() {
			stop()
			bridge.Wait()
		}()
		log.Printf("ratchet: Matrix bridge enabled (homeserver=%s, server_name=%s)", cfg.MatrixHomeserverURL, cfg.MatrixServerName)
	}
	if err := tlsMgr.Serve(ctx, srv); err != nil {
		log.Fatalf("ratchet: server error: %v", err)
	}
}

// subcommand returns the function that runs the subcommand args name, or nil to
// serve (`ratchet serve`, bare `ratchet`). envFile is read when that function
// runs, as main settles it only after this lookup.
func subcommand(args []string, envFile *string) func(args []string) int {
	if len(args) == 0 {
		return nil
	}
	switch args[0] {
	case "help", "-h", "--help":
		return func([]string) int {
			printUsage(os.Stdout)
			return 0
		}
	case "vault-reset":
		return runVaultReset
	case "ssh-login":
		return runSSHLogin
	case "ssh-config":
		return runSSHConfig
	case "ssh-proxy":
		return runSSHProxy
	case "auth":
		return runAuth
	case "llm":
		return runLLM
	case "init":
		return runInit
	case "tls":
		return runTLS
	case "service":
		return func(args []string) int {
			return runService(args, *envFile, os.Stdout)
		}
	case "doctor":
		return runDoctor
	case "db":
		return runDB
	case "sandbox":
		return runSandbox
	case "matrix":
		return runMatrix
	case "mcp":
		return runMCP
	}
	return nil
}

// stopBotlessPod removes, with reset, the container of a Pod that has no bots when the server
// starts. If that fails, the idle reaper does it, so the error is only logged.
func stopBotlessPod(ctx context.Context, reset func(context.Context, model.Pod) error, pod model.Pod) {
	if err := reset(ctx, pod); err != nil {
		log.Printf("ratchet [WARN] Pod %q: its container could not be stopped at the start, though it has no bots: %s", pod.Slug, strings.ReplaceAll(err.Error(), "\n", "; "))
	}
}

// vaultResetPodsKept is the exit status of vault-reset when it could not remove some of the
// Pods, or their rows. Others can be gone, so scripts/deploy.sh restarts the server then too.
const vaultResetPodsKept = 3

func runVaultReset(args []string) int {
	fs := flag.NewFlagSet("vault-reset", flag.ContinueOnError)
	user := fs.String("user", "", "Optional account email/username to reset (resets all accounts if omitted)")
	yes := fs.Bool("yes", false, "Skip interactive confirmation prompt")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet vault-reset: open store %q: %v\n", cfg.DBPath, err)
		return 1
	}
	defer st.Close()

	pods, err := st.ListPods(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet vault-reset: list pods: %v\n", err)
		return 1
	}
	targetUser := strings.TrimSpace(*user)
	if targetUser != "" {
		if u, uerr := st.GetUserByUsername(ctx, targetUser); uerr == nil {
			targetUser = u.ID
		}
	}
	var encPods []model.Pod
	for _, p := range pods {
		if !p.Encrypted {
			continue
		}
		if targetUser == "" || p.OwnerUserID == targetUser || p.CreatedBy == targetUser {
			encPods = append(encPods, p)
		}
	}

	if len(encPods) > 0 {
		cfg, err = cfg.WithExistingInstanceID()
		if errors.Is(err, config.ErrNoInstanceID) {
			fmt.Fprintf(os.Stderr, "ratchet vault-reset: the data directory %q has no instance id: no Ratchet server has run with it, or it is the wrong one. "+
				"So this command cannot tell the containers and volumes of its %d encrypted Pod(s) from those of another Ratchet on the same engine. Nothing was changed.\n"+
				"Start the server once with these settings, or set RATCHET_DATA_DIR to the server's data directory, and run this again.\n", cfg.DataDir, len(encPods))
			return 1
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "ratchet vault-reset: instance id: %v\nNothing was changed: without its id, this command cannot tell its own containers and volumes from those of another Ratchet on the same engine.\n", err)
			return 1
		}
	}

	scopeLabel := "ALL users"
	if targetUser != "" {
		scopeLabel = fmt.Sprintf("user %q", targetUser)
	}
	fmt.Printf("Break-glass zero-knowledge Vault reset for %s (db=%s)\n", scopeLabel, cfg.DBPath)
	if len(encPods) > 0 {
		fmt.Printf("WARNING: %d encrypted Pod(s) will be permanently deleted (along with their ciphertext volumes):\n", len(encPods))
		for _, p := range encPods {
			fmt.Printf("  - %s (%s)\n", p.Slug, p.DisplayName)
		}
	} else {
		fmt.Println("No encrypted Pods exist; unencrypted Pods and bots will NOT be affected.")
	}

	if !*yes {
		fmt.Print("Proceed with Vault reset? [y/N]: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			fmt.Println("Canceled.")
			return 2
		}
	}

	if len(encPods) > 0 {
		// Without its row, nothing would remove what is left of a Pod: one whose
		// containers or volume can still be there stays, with the keys that open it.
		deleted := 0
		var kept, emptied []string
		sb, serr := sandbox.NewManager(cfg)
		for _, p := range encPods {
			line := func(err error) string {
				return fmt.Sprintf("  - %s (%s): %s\n", p.Slug, p.DisplayName, strings.ReplaceAll(err.Error(), "\n", "; "))
			}
			err := serr
			if err == nil {
				err = sb.RemovePodResources(ctx, p, true)
			}
			if err != nil {
				kept = append(kept, line(err))
				continue
			}
			_ = os.RemoveAll(filepath.Join(cfg.BlobsDir, p.ID))
			_ = os.RemoveAll(filepath.Join(cfg.DataDir, "media", p.ID))
			if err := st.DeletePod(ctx, p.ID); err != nil {
				emptied = append(emptied, line(err))
				continue
			}
			deleted++
		}
		if deleted+len(emptied) > 0 {
			fmt.Println("If a Ratchet server is running, restart it now: until then it can still have the keys of the deleted Pods in memory (`just vault-reset` restarts it by itself).")
		}
		if len(kept) > 0 {
			fmt.Fprintf(os.Stderr, "ratchet vault-reset: %d encrypted Pod(s) could not be removed and are still there:\n%s", len(kept), strings.Join(kept, ""))
		}
		if len(emptied) > 0 {
			fmt.Fprintf(os.Stderr, "ratchet vault-reset: the data of %d encrypted Pod(s) was removed, but not their record in the database, so they are still listed:\n%s", len(emptied), strings.Join(emptied, ""))
		}
		if len(kept)+len(emptied) > 0 {
			fmt.Fprintf(os.Stderr, "%d of %d encrypted Pod(s) were deleted completely. The Vault was not reset, for %s: "+
				"the old security keys are still enrolled and still work, until a later run of this command succeeds. "+
				"Run it again to finish, when what is said above is repaired.\n", deleted, len(encPods), scopeLabel)
			return vaultResetPodsKept
		}
	}

	credsDel, vaultsDel, err := st.AdminResetVault(ctx, targetUser)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet vault-reset: %v\n", err)
		return 1
	}
	fmt.Printf("Vault reset complete (removed %d WebAuthn key(s), %d Vault config(s), %d encrypted Pod(s)).\n", credsDel, vaultsDel, len(encPods))
	return 0
}

// formatBootstrapSetupURL builds the HTTPS login URL printed for one-time FIDO2
// bootstrap/enrollment tokens. Loopback IP literals (127.0.0.1 / ::1) and
// wildcard bind addresses (0.0.0.0 / :: / "") are rewritten to "localhost"
// because browsers reject IP literals as WebAuthn RP IDs.
func formatBootstrapSetupURL(cfg config.Config, rawToken string) string {
	return formatAuthTokenURL(cfg, "bootstrap", rawToken)
}

func formatInviteSetupURL(cfg config.Config, rawToken string) string {
	return formatAuthTokenURL(cfg, "invite", rawToken)
}

func formatAuthTokenURL(cfg config.Config, fragmentKey, rawToken string) string {
	suffix := "/login#" + fragmentKey + "=" + rawToken
	if origin := strings.TrimRight(cfg.EffectiveOrigin(), "/"); origin != "" {
		return origin + suffix
	}
	addr := strings.TrimSpace(cfg.EffectiveListenAddr())
	if addr == "" {
		return suffix
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "https://" + addr + suffix
	}
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "127.0.0.1", "::1", "0.0.0.0", "::":
		host = "localhost"
	}
	if port == "" || port == "443" {
		return "https://" + host + suffix
	}
	return "https://" + net.JoinHostPort(host, port) + suffix
}

// userQuotaLookup reads a user's quota, for sandbox.SetUserQuotaLookup, which fills in the
// operator's defaults. Only a user that does not exist has none of their own: one that
// cannot be read can have less than the defaults.
func userQuotaLookup(getUser func(ctx context.Context, id string) (model.User, error)) func(context.Context, string) (sandbox.UserQuota, error) {
	return func(ctx context.Context, userID string) (sandbox.UserQuota, error) {
		u, err := getUser(ctx, userID)
		if errors.Is(err, model.ErrNotFound) {
			return sandbox.UserQuota{}, nil
		}
		return sandbox.UserQuota{
			MaxRunningPods:   u.MaxRunningPods,
			MaxTotalCPUs:     u.MaxTotalCPUs,
			MaxTotalMemoryMB: u.MaxTotalMemoryMB,
		}, err
	}
}
