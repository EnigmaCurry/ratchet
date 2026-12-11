package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/skills"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/transcribe"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/EnigmaCurry/ratchet/internal/web"
)

func main() {
	cfg := config.FromEnv()

	for _, dir := range []string{cfg.DataDir, cfg.BlobsDir, cfg.GlobalSkillsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatalf("ratchet: create data dir %q: %v", dir, err)
		}
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("ratchet: open store %q: %v", cfg.DBPath, err)
	}
	defer st.Close()

	vt := vault.New()
	sb, err := sandbox.NewManager(cfg)
	if err != nil {
		log.Fatalf("ratchet: init sandbox manager (%s): %v", cfg.DockerHost, err)
	}
	sb.SetKeyring(vt)

	llmClient := llm.NewClient(
		cfg.LLMBaseURL,
		cfg.LLMAPIKey,
		cfg.LLMDefaultModel,
		cfg.LLMMaxConcurrent,
		cfg.LLMMaxTokens,
	)

	searcher := web.NewSearcher(cfg.SearXNGURL, cfg.SearXNGAuthHeader, nil)
	fetcher := web.NewFetcher(cfg.AllowPrivateFetch)
	skillMgr := skills.NewManager(cfg.GlobalSkillsDir, st, sb)
	blobStore := compaction.NewBlobStore(cfg.BlobsDir, cfg.BlobSpillBytes)
	compactor := compaction.NewCompactor(st, llmClient, cfg.CompactHighPct, cfg.CompactLowPct, cfg.DefaultContextTokens)
	hub := actor.NewEventHub()
	logBuf := actor.NewLogBuffer(200, hub)

	transcriber := transcribe.NewClient(cfg.STTBaseURL, cfg.STTAPIKey, cfg.STTModel, cfg.STTLanguage, cfg.STTTranscriptMode, nil)

	engine := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       llmClient,
		Searcher:  searcher,
		Fetcher:   fetcher,
		Skills:    skillMgr,
		Blobs:     blobStore,
		Compactor: compactor,
		Hub:       hub,
		Logs:      logBuf,
		IsPodLocked: func(pod model.Pod) bool {
			locked, _ := vt.PodLockState(pod)
			return locked
		},
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sb.SetVMStatusCallback(func(st model.PodVMStatus) {
		hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: st.PodID, Payload: st})
	})
	sb.StartReaper(ctx)
	vt.StartAutoLocker(ctx, 15*time.Second, func(podID string) {
		pod, gerr := st.GetPod(ctx, podID)
		if gerr != nil {
			return
		}
		if bots, berr := st.ListBotsByPod(ctx, pod.ID); berr == nil {
			for _, b := range bots {
				engine.StopBot(b.ID)
			}
		}
		_ = sb.ResetPodVM(ctx, pod)
		if vmSt, serr := sb.PodStatus(ctx, pod); serr == nil {
			hub.Publish(model.SSEEvent{Type: "pod_vm_status", PodID: pod.ID, Payload: vmSt})
		}
	})
	if pods, perr := st.ListPods(ctx); perr == nil {
		go func(pods []model.Pod) {
			for _, p := range pods {
				// Every encrypted Pod starts locked on Ratchet startup/restart:
				// immediately tear down any leftover container from a previous daemon run.
				if p.Encrypted {
					_ = sb.ResetPodVM(ctx, p)
					continue
				}
				if bots, berr := st.ListBotsByPod(ctx, p.ID); berr == nil && len(bots) == 0 {
					_ = sb.ResetPodVM(ctx, p)
					continue
				}
				_, _ = sb.PodStatus(ctx, p)
			}
		}(pods)
	}
	if err := engine.Start(ctx); err != nil {
		log.Fatalf("ratchet: start actor engine: %v", err)
	}

	httpSrv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: server.New(server.Deps{
			Cfg:             cfg,
			Store:           st,
			Sandbox:         sb,
			Skills:          skillMgr,
			Hub:             hub,
			Logs:            logBuf,
			Actor:           engine,
			Vault:           vt,
			Transcriber:     transcriber,
			SearXNGEnabled:  searcher.Enabled(),
			AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, cfg.DevUser),
			UserFromContext: auth.UserFromContext,
			VerifyWebhook:   auth.VerifyWebhook,
			UIHandler:       ui.Handler(),
		}),
		ReadHeaderTimeout: 15 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Printf("ratchet control plane listening on %s (docker=%s, llm=%s, model=%s, searxng=%v, stt=%v, dev_user=%v)",
		cfg.ListenAddr, cfg.DockerHost, cfg.LLMBaseURL, cfg.LLMDefaultModel, searcher.Enabled(), transcriber.Enabled(), cfg.DevUser != "")
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("ratchet: http server error: %v", err)
	}
}
