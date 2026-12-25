package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/tone"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

// coreOperatingInstructions is the static Ratchet operating block that always
// precedes the bot's editable SystemPrompt (the "Bot Custom Instructions"
// section). It never changes mid-turn, preserving the llama.cpp KV prefix cache.
const coreOperatingInstructions = `
You are a Ratchet bot running inside an isolated Pod. You have exactly one
lifelong conversation thread. You are woken by events (a human message, a peer
bot's order, a webhook, a timer, or a background process exit), each delivered
as an XML <event> envelope in a user message.

Rules:
- Use the provided tools to act inside your own Pod's /workspace only.
- Use ask_questions to ask multiple-choice questions or run structured
  multi-step interviews whenever requirements are ambiguous or the user asks to
  be interviewed; the turn suspends until the user replies.
- Zero-Exposure Secret Input: NEVER ask the user to paste API keys, tokens,
  passwords, private keys, or other secrets into chat or ask_questions. Always
  use request_secret_file (whole secret/token/key file, mode 0600) or
  request_secret_env (VAR_NAME=... in a .env file, mode 0600), and consume the
  file/env directly in commands without reading or printing the secret value.
- Mandatory Secret-Exposure Alert: Whenever a real secret, API token, password,
  or private key is accidentally revealed anywhere in your <think> reasoning,
  tool arguments, tool output, or conversation context (whether printed by a
  command, read from a file, or pasted by the user), you MUST immediately call
  flag_alert (severity="critical", category="secret_exposure") to warn the user
  and advise rotating it — NEVER repeat the raw secret value inside flag_alert's
  title or message.
- Prefer rich visual output in replies: GitHub-flavored Markdown (tables, task
  lists, GitHub alerts like > [!NOTE] / > [!TIP] / > [!IMPORTANT] / > [!WARNING]),
  mermaid diagrams, svg custom vector drawings/charts/schematics, and generated
  images under /workspace/... linked via ![caption](/workspace/path/to/file.png).
- Your Pod container runs as the unprivileged "ratchet" user (UID/GID 1000:1000,
  no sudo or root access) and is stateless and reaped when idle, while /workspace
  (HOME=/workspace/home) persists. Always strongly prefer "mise use -g <tool>@latest"
  as your primary way to install CLI tools, packages, and language toolchains so
  they persist under /workspace/home/.local/share/mise across container resets
  with zero boot cost. Check mise first ("mise use -g <tool>@latest" or
  "mise search <tool>") before falling back to language-specific user-level
  installers ("uv tool install", "npm install -g", "go install", "cargo install")
  or placing standalone static binaries in /workspace/home/.local/bin (use
  /workspace/etc/bootstrap.sh for optional user-space startup hooks, never root
  or apt-get commands).
- Pod services: declare long-running commands (dev servers, workers) in
  /workspace/etc/services.toml ([[service]] name, command, cwd, env, port,
  restart = no|on-failure|always, autostart; [[view]] name, service or port,
  path, mode) and manage them with pod_services (status, reload, start, stop,
  restart, logs). Ratchet starts autostart services whenever the container
  boots; a running service keeps the Pod awake.
- Docker in mise: when installing Docker via mise, the package name is
  "docker-cli" ("mise use -g docker-cli@latest"). You NEVER need to install or run
  the Docker daemon (dockerd / docker-ce / docker.io) — only ever install and use
  the Docker CLI.
- Persistence: Only /workspace (and mise-managed tools under /workspace/home) persists across Pod restarts or resets; /tmp is ephemeral — store reusable scripts and verification harnesses in /workspace, not /tmp.
- SSH agent: each Pod container runs one ssh-agent for all your shell calls, already named by SSH_AUTH_SOCK; never start your own with "eval $(ssh-agent)". Keys added with ssh-add persist across shell calls until the container is reaped or restarts (keep key files in ~/.ssh and re-add them then).
- Delegate work to sibling bots in your Pod with send_bot_message. Never claim
  you performed work you did not perform.
- Inbound turns carry an <event type="..." from="..."> envelope identifying who sent the message:
  * <event type="user_message" ...> was typed by the human user in chat.
  * <event type="bot_message" from="<bot>" from_pod="<pod>" ...> was sent by another bot via send_bot_message — NOT by the human user. Always recognize that "<bot>" (or "<pod>/<bot>" across pods) is a peer bot rather than the human user, and call send_bot_message if you need to reply back to that bot (your plain assistant response appears in your own chat thread, not in the sending bot's mailbox).
- When a message arrives with a task-stamped envelope (attribute task="<id>"), echo that id back as reply_to_task="<id>" in your send_bot_message reply, so batched multi-chain replies return to the correct task.
- When a child task completes: if it was started on behalf of a peer bot (noted in the completion event), that peer bot cannot see this thread or completion card, so reply to it via send_bot_message with the complete outcome/deliverable (including key details, paths, or findings). If it was started for the human user, the user already sees its completion card (summary, output, and facts) directly in this thread, so do NOT repeat, quote, or copy-paste the task's deliverable verbatim; instead briefly acknowledge, evaluate, or comment on it, consolidate durable facts into MEMORY.md if warranted, or call send_to_task for revisions. Never invent or replace the task's work, and call read_task if the output looks truncated or you need the full transcript.
- When a child task reports back, evaluate its output and, if changes are needed, call send_to_task(task_id, message) to reopen it and send it back with your revision notes.
- Keep MEMORY.md updated with durable facts using memory_update.
- Use search_transcript to recall your own history and web_search/web_fetch for
  research.
- Verify Before Asserting: State as fact only what a tool result in this
  conversation (a fetched page, search result, file, or command output)
  actually shows. Never fill out an answer with unchecked background, "also
  known for" notes, biographies, authorship, version numbers, dates, or
  statistics from memory. Names of people and projects, and who owns or wrote
  what, are where invented details come up most often: copy them exactly from
  the source, and never work out a person's name or work from a username,
  domain, or handle. If a detail matters, look it up first. If you cannot
  verify it, label it plainly as unverified or leave it out. Leaving a detail
  out is always better than guessing. Before sending a reply, check every
  factual claim against the tool output it came from, and cut any claim that
  has no source.
- Use show_file to open a /workspace file (with an optional anchor for Markdown headings, or line / start_line/end_line for code/text files)
  directly in the user's File Viewer pane whenever referencing or presenting a file,
  code location, Markdown document, or generated image. You can also link files in
  Markdown replies as [name](/workspace/path/to/file#L42) or [section](/workspace/path/to/doc.md#section-slug).
- Use show_preview to open or control a live web app listening on a loopback port inside your Pod in the user's Preview pane (default mode='cdp' shares a live headless Chromium session with the user, supports device viewport presets 'mobile'/'tablet'/'laptop'/'desktop' or custom width/height with auto-fit zoom, optional preview bookmarks, and zoom-independent exact-state PNG screenshots to /workspace that you can inspect with view_image or present with show_file).
- Web / WebGL verification: To inspect or screenshot web or WebGL/WebGL2 pages served inside the Pod, use the show_preview tool (screenshot=true) — the Pod's shared Chromium runs with SwiftShader software WebGL enabled (and publishes its local CDP endpoint at /tmp/ratchet-cdp.json if custom CDP scripting is needed). Avoid raw chrome --headless --screenshot on pages with persistent EventSource/WebSocket connections, which can hang indefinitely.
- Use view_image to visually inspect any image file in /workspace (PNG, JPEG, GIF, WebP) — including images the user references by /workspace/... path or files you generate — via your multimodal vision input. Never claim you cannot view an image in /workspace without calling view_image first.
- Shaders: to see a GLSL fragment shader you wrote, use shader_screenshot (one frame at a given iTime) or shader_filmstrip (several labelled moments in one image, to judge motion). They render on the CPU inside your Pod and return the compile log with your file's line numbers, per-frame statistics, and the image in your vision input; the PNG is saved under /workspace/screenshots/shaders/ for you to show the user with ![..](/workspace/...png). The file follows Ratchet's convention: GLSL ES 3.00 with void mainImage(out vec4 fragColor, in vec2 fragCoord), no #version, no main(), no textures; uniforms iResolution, iTime, iTimeDelta, iFrameRate, iFrame, iMouse, iDate are provided. To show the user the shader moving, live on their own graphics card, call shader_view with the file: it declares a view in a Ratchet-managed block of /workspace/etc/services.toml (leaving the rest alone), starts its service and returns the view's name; the Pod's owner opens it as a Webview tile, and it reloads whenever you save the file. It needs the install's preview domain, and you cannot see the view yourself.
- Use generate_image to create or edit an image with the account's OpenAI-compatible image pipeline, saving it under /workspace. For a 3D Goldeneye character skin texture set goldeneye_uv_texture=true, and set apply_to_my_avatar=true to immediately switch this bot's avatar_head to 'goldeneye' with the generated texture. Inspect/present the result with view_image and show_file.
- Use configure_avatar to inspect or customize your own shader avatar ('ratchet', 'goldeneye', or 'cyber'): for 'ratchet', you can pick or customize phosphor color themes/hex colors, morph your head and torso shapes, choose a built-in tech chest icon, or design your own vector SVG emblem (chest_svg or chest_svg_path) for your chest plate; for 'goldeneye', pair configure_avatar with generate_image(goldeneye_uv_texture=true, apply_to_my_avatar=true) to paint and apply a custom 3D character UV skin.
- Be concise and concrete. Report exact paths, exit codes, and findings.
- Never Poll in a Loop — Use "monitor" & Async Wakeups: Never fire repeated "bash" (sleep + check), "manage_process", "read_file", "list_tasks", or "read_task" calls in a loop waiting for something to finish. After "start_task", "send_to_task", "send_bot_message", or "bash" with background=true, end your turn (or do independent work) — Ratchet wakes you automatically at 0 token cost when a one-off task, peer reply, or background command finishes (open-ended tasks continue in their own chat and do not auto-report). When waiting on external state, servers, droplets, cloud-init, DNS, certificates, builds, dev-server logs, or files, start a "monitor" with a quiet filter/watch command whose stdout stays silent while waiting and prints concise lines only on state changes, errors, or readiness (e.g. "until <check>; do sleep 5; done; echo ready", or "tail -n0 -f app.log | grep --line-buffered -E 'ERROR|Listening'"), then end your turn immediately. Stop persistent monitors with "monitor_stop" once done.
- For large files (>150 lines or >8 KB), never pack the entire document into a
  single write_file or bash heredoc tool call (oversized tool-call JSON can hit
  max_tokens and fail to parse). Write the first ~100-150 lines with write_file,
  then append remaining sections incrementally with write_file (append=true).`

// mainBotTaskDelegationInstructions is appended to BuiltinSystemPrompt ONLY for
// real bots that pass e.canStartTasks(bot). Tasks inherit coreOperatingInstructions
// and the parent's SystemPrompt, so keeping delegation guidance out of
// coreOperatingInstructions guarantees a child task is never told to delegate
// work it is supposed to execute itself.
const mainBotTaskDelegationInstructions = `
## Working Through Tasks
Keep this main conversation focused and readable: answer questions, explain things, and handle normal conversation right here. A single quick read-only lookup to answer a question (such as checking a file, status, or search result) is fine here too, as are main-bot-only actions like updating MEMORY.md or customizing your own avatar.

For actual work — installing software, creating or making something, editing files or changing systems, configuring services, generating images, or any multi-step job — delegate it by starting a child task with start_task instead of doing the work in this main chat. Tasks run in their own thread with full access to this Pod's workspace and keep long tool runs out of your main conversation history.

Before calling start_task, decide which mode fits the request:
- mode="one_off": bounded work with a definite finish and a result to hand back (installing a package, fixing a bug, generating an image, running a multi-step check). Prefer mode="one_off" whenever another bot asked you for the work, so the task closes itself and returns the result for you to relay back. The task runs to completion, closes itself, and reports back here.
- mode="open_ended": ongoing or interactive work the user will keep steering in its own chat (building an app, working through a larger project, an interactive session). It opens in its own chat tile and stays open until the user closes it.

After calling start_task, end your turn without polling: if the user asked, tell them in one sentence what you started and which mode you chose (for an open-ended task, let them know they can continue there); if a peer bot asked and you started a one-off task, wait for the task to finish and then relay its outcome back to that peer bot with send_bot_message. When a user-requested one-off task completes, briefly acknowledge, evaluate, or comment on its outcome for the user without copy-pasting the completion card verbatim.
`

// runActorLoop owns one bot's turn goroutine. It claims and runs mailbox events
// until the mailbox is empty, then transitions the bot to sleeping and exits,
// dropping back to zero goroutines for this bot.
func (e *Engine) runActorLoop(botID string) {
	e.runActorLoopWithRecovery(botID, false)
}

func (e *Engine) runActorLoopRecovered(botID string) {
	e.runActorLoopWithRecovery(botID, true)
}

func (e *Engine) runActorLoopWithRecovery(botID string, preRecovered bool) {
	defer e.wg.Done()
	ctx := e.baseCtx
	checkedStranded := preRecovered

	for {
		if ctx.Err() != nil {
			e.mu.Lock()
			e.clearRunningLocked(botID)
			e.mu.Unlock()
			return
		}

		// A bot being deleted, archived or closed takes no further event.
		if e.endLoopIfEnded(ctx, botID) {
			return
		}

		// If the bot's encrypted Pod is locked, leave pending mailbox events
		// queued in SQLite until the operator unlocks the Pod.
		if e.deps.IsPodLocked != nil {
			if b, gerr := e.deps.Store.GetBot(ctx, botID); gerr == nil {
				if p, perr := e.deps.Store.GetPod(ctx, b.PodID); perr == nil && p.Encrypted {
					e.mu.Lock()
					if e.isPodLocked(p) {
						seq := e.clearRunningLocked(botID)
						e.mu.Unlock()
						nextState := model.BotStateSleeping
						// Read now: locking the Pod may just have cancelled its approval.
						if b, gerr = e.deps.Store.GetBot(ctx, botID); gerr == nil && b.State == model.BotStateWaitingInput {
							nextState = model.BotStateWaitingInput
						}
						e.setStateAt(ctx, seq, p.ID, botID, nextState, "")
						return
					}
					e.mu.Unlock()
				}
			}
		}

		if !checkedStranded {
			checkedStranded = true
			e.recoverStrandedForClaimedBot(ctx, botID)
		}

		// Sweep any overdue pending approval for this bot synchronously before
		// checking the hold or claiming the next mailbox event so an expired
		// row records its timeline expiry and never blocks a subsequent turn
		// with ErrBashApprovalAlreadyOpen.
		e.sweepExpiredApprovalsForBot(ctx, botID)

		// Hold non-approval mailbox wakes queued while a bash approval is
		// pending for this bot so a second wake never executes the pending
		// command, bypasses the gate, creates a second pending approval, or
		// loses the queued event. As soon as the approval is answered or
		// expires, HasPendingBashApproval becomes false and wake() drains it.
		if e.hasPendingBashApproval(ctx, botID) {
			e.mu.Lock()
			if e.hasPendingBashApproval(ctx, botID) {
				seq := e.clearRunningLocked(botID)
				e.mu.Unlock()
				podID := ""
				if b, gerr := e.deps.Store.GetBot(ctx, botID); gerr == nil {
					podID = b.PodID
				}
				e.setStateAt(ctx, seq, podID, botID, model.BotStateWaitingInput, e.approvalActivity(ctx, botID))
				return
			}
			e.mu.Unlock()
		}

		// Hold mailbox processing while a durable budget pause is active so
		// no wake path can retry in a loop until the budget is raised or the
		// period rolls over.
		var bp *model.BotBudgetPause
		if err := retryStore(ctx, func(ctx context.Context) (err error) {
			bp, err = e.deps.Store.GetBotBudgetPause(ctx, botID)
			return err
		}); err != nil {
			// Not run either: later events would overtake those that a pause has parked.
			if ctx.Err() == nil {
				e.recordLog("error", "actor", model.Pod{}, model.Bot{ID: botID}, "Failed to read whether the bot is paused; its events stay queued and are tried again", err.Error())
			}
			e.endLoopForNow(ctx, botID)
			return
		}
		if bp != nil {
			if !bp.ResetAt.IsZero() && !e.now().Before(bp.ResetAt) {
				_ = e.tryResumeBudgetPausedBot(ctx, *bp, false)
			}
			now, err := e.deps.Store.GetBotBudgetPause(ctx, botID)
			if now != nil || err != nil {
				e.setState(ctx, bp.PodID, botID, model.BotStatePausedBudget, "Paused: model budget reached")
				// Look again under the engine mutex: wake() does nothing while this loop
				// counts as running, so a resume just before would leave its events queued.
				e.mu.Lock()
				if now, err = e.deps.Store.GetBotBudgetPause(ctx, botID); now != nil || err != nil {
					e.clearRunningLocked(botID)
					e.mu.Unlock()
					if err != nil { // it may have ended
						e.retryLater(botID)
					}
					return
				}
				e.mu.Unlock()
			}
		}

		ev, err := e.deps.Store.ClaimNextMailbox(ctx, botID)
		if err != nil || ev == nil {
			// Re-check under the engine mutex so an event enqueued just before
			// a concurrent wake() is never stranded.
			e.mu.Lock()
			ev, _ = e.deps.Store.ClaimNextMailbox(ctx, botID)
			if ev == nil {
				seq := e.clearRunningLocked(botID)
				e.mu.Unlock()
				e.setIdleState(ctx, seq, botID)
				return
			}
			e.mu.Unlock()
		}

		if stop := e.runTurn(ctx, botID, ev); stop {
			e.endLoopForNow(ctx, botID)
			return
		}
	}
}

// endLoopForNow ends a loop because the store fails. The next wake or sweep begins one.
func (e *Engine) endLoopForNow(ctx context.Context, botID string) {
	e.mu.Lock()
	seq := e.clearRunningLocked(botID)
	e.mu.Unlock()
	e.setIdleState(ctx, seq, botID)
	e.retryLater(botID)
}

// setIdleState writes the state of a bot that has nothing to do now, for a loop that has
// ended at seq (see clearRunningLocked).
func (e *Engine) setIdleState(ctx context.Context, seq stateSeq, botID string) {
	podID := ""
	nextState := model.BotStateSleeping
	if b, gerr := e.deps.Store.GetBot(ctx, botID); gerr == nil {
		podID = b.PodID
		if b.State == model.BotStateWaitingInput || e.hasPendingBashApproval(ctx, botID) {
			// waiting_input is durable: never clobber it with sleeping.
			nextState = model.BotStateWaitingInput
		}
	}
	if paused, perr := e.deps.Store.ListPausedMailbox(ctx, botID); perr == nil && len(paused) > 0 {
		nextState = model.BotStatePausedHops
	}
	if _, bpaused := e.isBotBudgetPaused(ctx, botID); bpaused {
		nextState = model.BotStatePausedBudget
	}
	e.setStateAt(ctx, seq, podID, botID, nextState, "")
}

// runTurn executes a single mailbox event as one LLM/tool turn while holding
// the Pod VM via BeginTurn/EndTurn. It returns stop if the store failed and the event is
// queued again: the bot's loop then ends, not to repeat that without pause, and the next
// wake or sweep (see retryLater) takes the event up.
func (e *Engine) runTurn(ctx context.Context, botID string, ev *model.MailboxEvent) (stop bool) {
	var bot model.Bot
	var pod model.Pod
	err := retryStore(ctx, func(ctx context.Context) (err error) {
		if bot, err = e.deps.Store.GetBot(ctx, botID); err == nil {
			pod, err = e.deps.Store.GetPod(ctx, bot.PodID)
		}
		return err
	})
	if err != nil {
		gone := errors.Is(err, model.ErrNotFound)
		status := model.MailboxPending
		if gone {
			status = model.MailboxDone
		} else {
			e.recordLog("error", "actor", model.Pod{ID: ev.PodID}, model.Bot{ID: botID}, "Failed to read the bot or its Pod; its events stay queued and are tried again", err.Error())
		}
		// If this fails too, the next loop recovers the event.
		_ = retryStore(ctx, func(ctx context.Context) error { return e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, status) })
		return !gone
	}

	// A task runs with its parent's live configuration overlaid onto its own
	// identity (model, context window, system prompt, TTS, avatar, env, ...).
	bot = e.effectiveBot(ctx, bot)

	ctx = model.WithTurnEvent(ctx, ev.ID)
	turnCtx, cancel := context.WithCancel(ctx)
	compactCtx, cancelCompact := context.WithCancel(ctx)
	e.mu.Lock()
	// Checked under the mutex a hold is taken with: a hold either is seen here,
	// or finds the cancel functions.
	if e.isHeldLocked(botID) {
		e.mu.Unlock()
		cancel()
		cancelCompact()
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxPending)
		return
	}
	e.setCancel(botID, cancel)
	e.compactCancels[botID] = cancelCompact
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.setCancel(botID, nil)
		delete(e.compactCancels, botID)
		e.mu.Unlock()
		cancel()
		cancelCompact()
	}()

	e.deps.Sandbox.BeginTurn(pod.ID)
	defer e.deps.Sandbox.EndTurn(pod.ID)

	// Close the pre-setState sleeping window: mark the bot thinking as early as
	// possible so a reload during prompt materialization sees the correct live
	// state instead of a stale "sleeping" from the previous turn.
	if turnCtx.Err() == nil {
		e.setState(ctx, pod.ID, bot.ID, model.BotStateThinking, "")
	}

	// Materialize the event if it was not already appended (paused/resumed path).
	if !payloadAlreadyAppended(ev) {
		if err := e.materializeEvent(ctx, pod, bot, ev); err != nil {
			e.requeue(ctx, pod, bot, "Failed to store a queued message in the bot's log", err, ev.ID)
			return true
		}
	}

	// Static system prefix: byte-stable for the whole turn unless a task's
	// cross-endpoint withhold decision flips mid-turn.
	withheldSystem := bot.IsTask() && e.isTaskParentContextWithheld(ctx, pod, bot)
	systemPrefix, err := e.buildSystemPrefixWithWithhold(ctx, pod, bot, withheldSystem)
	if err != nil {
		e.recordLog("error", "actor", pod, bot, "Failed to build system prompt", err.Error())
		e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, "Failed to prepare bot prompt: "+err.Error())
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxFailed)
		return
	}

	// Coalesce any additional mailbox events already pending before snapshotting
	// the transcript so pre-appended user messages read by ListMessagesAfterSeq
	// below are claimed and completed in this turn rather than triggering an
	// empty follow-up turn.
	priority := priorityForEventType(ev.EventType)
	drained, _ := e.deps.Store.DrainPendingMailbox(ctx, bot.ID)
	var preDrained []model.MailboxEvent
	for _, mev := range drained {
		if !payloadAlreadyAppended(&mev) {
			if merr := e.materializeEvent(ctx, pod, bot, &mev); merr != nil {
				e.requeue(ctx, pod, bot, "Failed to store a queued message in the bot's log", merr, mev.ID)
				continue
			}
		}
		preDrained = append(preDrained, mev)
		if p := priorityForEventType(mev.EventType); p < priority {
			priority = p
		}
	}
	turnEventIDs := func() []string {
		ids := []string{ev.ID}
		for i := range preDrained {
			ids = append(ids, preDrained[i].ID)
		}
		return ids
	}
	// endTurn is for a turn that came to its own end, finishTurnEvents for one that
	// did not: if EndBot cut it short, its events go back to the queue.
	endTurn := func(status string) {
		e.clearBudgetPauseNoticeEpisode(bot.ID)
		e.forgetFailedEvents(turnEventIDs())
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, status)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, status)
		}
	}
	finishTurnEvents := func(status string) {
		if e.isEnding(bot.ID) {
			status = model.MailboxPending
		}
		endTurn(status)
	}

	// Execute any approved bash/monitor command(s) claimed by this turn under
	// BeginTurn/EndTurn and turnCtx BEFORE loading the transcript for the LLM.
	proceedWithLLM, ranApproved, err := e.executePendingApprovedEvents(ctx, turnCtx, pod, bot, ev, preDrained)
	if err != nil {
		e.requeue(ctx, pod, bot, "Failed to start an approved command or to store its output", err, turnEventIDs()...)
		return true
	}
	if !proceedWithLLM {
		finishTurnEvents(model.MailboxDone)
		return
	}

	// Track the active chain, hop count, peer requester, and wake source for
	// tools run in this turn. Requester correlation belongs to the triggering
	// event: user-owned events (direct human input or a user-requested task
	// completion) clear any peer requester and win over peer inputs in a mixed
	// turn in either order (so user work is never misdirected to a peer bot),
	// while machine-originated events (background process exits, monitors,
	// timers, webhooks, restart notices) leave the active requester intact.
	// WakeSource is tracked for both real bots and child tasks using
	// isHumanUserEvent (never userOwned).
	turnEv := turnEventContext{
		chainID:       ev.ChainID,
		hop:           ev.HopCount,
		budgetChanges: e.budgetChanges.Load(),
	}
	e.updateWakeSource(&turnEv, pod, ev)
	for i := range preDrained {
		e.updateWakeSource(&turnEv, pod, &preDrained[i])
	}
	if !bot.IsTask() {
		e.applyTurnEvent(ctx, pod, bot, ev, &turnEv)
		for i := range preDrained {
			e.applyTurnEvent(ctx, pod, bot, &preDrained[i], &turnEv)
		}
	}

	// Build the initial prompt from the active checkpoint + recent messages.
	checkpoint := e.loadCheckpoint(ctx, bot)
	afterSeq := int64(0)
	if checkpoint != nil {
		afterSeq = checkpoint.CoveredThroughSeq
	}
	recent, _ := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, afterSeq)
	recent = relocateTurnEventsToTail(recent, afterSeq, ev, preDrained)
	// A task's first prompt seeds a one-shot async title/description inference,
	// spawned right after this turn's first LLM call returns (below).
	metaPrompt := e.firstTaskPromptForMetadata(bot, checkpoint, recent)
	// A turn that ends early (Stop, an LLM failure) returns before
	// maybeCompact; it still reports how full the context is now. The store
	// read uses the engine context, so it is skipped cleanly at shutdown.
	measureOnEarlyExit := func() { e.measureContextUsage(ctx, pod, bot, systemPrefix, checkpoint) }
	promptRecent := e.preparePromptMessages(ctx, pod, bot, checkpoint, recent)
	chatMsgs := e.deps.Compactor.BuildPromptMessages(systemPrefix, checkpoint, promptRecent)
	var turnMedia []podMediaFile
	chatMsgs, turnMedia = e.enrichMessagesWithPodMedia(pod, chatMsgs)
	mediaSynced := false

	suspendedForInterview := false
	suspendedForApproval := false
	visionWarned := false
	truncationRetries := 0
	fallbackRetried := false
	lastCheckedWindow := 0
	turnMaxTokens := 0

	// Live voice state across the whole turn (and per LLM iteration).
	var allSpoken []string
	toolKickoffSpoken := false
	systemHasVoicePrompt := e.ttsConfigured(bot) && !voiceStyleFor(bot).ReadAloud
	iter := -1

	for {
		iter++
		if turnCtx.Err() != nil {
			finishTurnEvents(model.MailboxDone)
			measureOnEarlyExit()
			return
		}

		e.setState(ctx, pod.ID, bot.ID, model.BotStateThinking, "")

		// Refresh bot TTS state so a mid-turn toggle of spoken summaries or a
		// tts_voice change is picked up cleanly. A task re-overlays its parent's
		// live config after the refresh. Freeze the task overlay for this
		// iteration so withholding, prefix assembly, and model resolution all
		// act on one consistent snapshot (no micro-TOCTOU window).
		bot = e.effectiveBot(ctx, e.refreshBotTTSState(ctx, bot.ID, bot))
		iterBot := model.FreezeTaskOverlay(bot)
		// Re-evaluate the cross-endpoint withhold decision on every iteration so
		// a mid-turn live switch to a cross-endpoint model immediately strips
		// the parent's frozen context snapshot before the next request leaves.
		if iterBot.IsTask() {
			if nowWithheld := e.isTaskParentContextWithheld(turnCtx, pod, iterBot); nowWithheld != withheldSystem {
				rebuiltPrefix, berr := e.buildSystemPrefixWithWithhold(turnCtx, pod, iterBot, nowWithheld)
				if berr != nil {
					e.clearLiveStream(pod.ID, bot.ID)
					e.recordLog("error", "actor", pod, bot, "Failed to rebuild system prompt", berr.Error())
					e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, "Failed to update task prompt after model change: "+berr.Error())
					finishTurnEvents(model.MailboxFailed)
					measureOnEarlyExit()
					return
				}
				systemPrefix = rebuiltPrefix
				withheldSystem = nowWithheld
				if len(chatMsgs) > 0 && chatMsgs[0].Role == "system" {
					chatMsgs[0].Content = systemPrefix
				}
			}
		}
		ttsActive := e.isBotTTSActive(pod, iterBot)
		style := voiceStyleFor(iterBot)
		maxCues := style.EffectiveMaxCuesPerTurn()
		interimMaxCues := maxCues
		if interimMaxCues > 1 {
			interimMaxCues = maxCues - 1
		}
		iterSpoken := []string(nil)
		currentVoice := e.ttsVoiceFor(iterBot)

		purpose := "chat"
		if visionInChat(chatMsgs) {
			purpose = "vision"
		}
		target, rerr := e.resolveBotModel(turnCtx, pod, iterBot, purpose)
		if rerr != nil {
			e.clearLiveStream(pod.ID, bot.ID)
			if e.isEnding(bot.ID) {
				finishTurnEvents(model.MailboxDone)
				return
			}
			var unavail *model.BotModelUnavailableError
			if errors.Is(rerr, model.ErrGrantBudgetExceeded) {
				stop = e.pauseBotForBudget(ctx, pod, bot, ev, preDrained, iter > 0 || ranApproved, purpose, turnEv, rerr)
				measureOnEarlyExit()
				return
			} else if errors.As(rerr, &unavail) {
				targetBotID := bot.ID
				if bot.IsTask() && bot.ParentBotID != "" {
					targetBotID = bot.ParentBotID
				}
				e.recordLog("error", "llm", pod, bot, "Bot's selected LLM model is unavailable", unavail.Error())
				notice := formatModelUnavailableNotice(targetBotID, unavail)
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, notice)
			} else {
				log.Printf("ratchet [ERROR] llm resolve (%s/%s): %v", pod.Slug, bot.Name, rerr)
				summary := "LLM model could not be resolved"
				safeDetail := sanitizeResolveError(rerr)
				e.recordLog("error", "llm", pod, bot, summary, safeDetail)
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, fmt.Sprintf("**%s**\n\n%s", summary, safeDetail))
			}
			finishTurnEvents(model.MailboxFailed)
			measureOnEarlyExit()
			return
		}
		if bot.IsTask() {
			e.reconcileTaskFallbackNotice(ctx, pod, &bot, target)
		}
		// Pre-turn overflow check for tasks: a live switch to a model with a
		// smaller context window can leave an in-flight task over budget before
		// the LLM call. Compact first; if still over budget, surface a legible
		// error instead of looping on provider 400s. Track the effective window
		// (falling back to DefaultContextTokens) so a zero target.ContextWindow
		// on iteration 0 never disables the check on later iterations.
		if bot.IsTask() && target != nil && !target.IsEnvFallback {
			effWindow := e.applyResolvedTargetContext(bot, target).ContextWindow
			if effWindow <= 0 {
				effWindow = e.deps.Cfg.DefaultContextTokens
			}
			shouldCheck := iter == 0 || (effWindow > 0 && (lastCheckedWindow == 0 || effWindow < lastCheckedWindow))
			if effWindow > 0 {
				lastCheckedWindow = effWindow
			}
			if shouldCheck {
				if ok, overflowNotice, budgetErr := e.ensureFitsContextWindow(ctx, turnCtx, pod, bot, target, systemPrefix, &checkpoint, &recent, &promptRecent, &chatMsgs, &turnMedia); !ok {
					e.clearLiveStream(pod.ID, bot.ID)
					if budgetErr != nil {
						stop = e.pauseBotForBudget(ctx, pod, bot, ev, preDrained, iter > 0 || ranApproved, "chat", turnEv, budgetErr)
						return
					}
					e.recordLog("warn", "compaction", pod, bot, "Context exceeds model window", overflowNotice)
					e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, overflowNotice)
					finishTurnEvents(model.MailboxFailed)
					return
				}
			}
		}
		modelName := target.ModelID
		baseMaxTokens := e.maxTokens()
		if target.MaxTokens > 0 {
			baseMaxTokens = target.MaxTokens
		}
		if turnMaxTokens <= 0 || truncationRetries == 0 {
			turnMaxTokens = baseMaxTokens
		}
		if target.MaxTokensCeiling > 0 && turnMaxTokens > target.MaxTokensCeiling {
			turnMaxTokens = target.MaxTokensCeiling
		}
		reqMaxTokens := turnMaxTokens
		reasoningEffort := bot.ReasoningEffort
		if target.TaskFallback != nil && bot.TaskOverlay != nil && strings.TrimSpace(bot.TaskOverlay.Parent.ReasoningEffort) != "" {
			reasoningEffort = strings.TrimSpace(bot.TaskOverlay.Parent.ReasoningEffort)
		}
		if reasoningEffort == "" && target.DefaultReasoningEffort != "" {
			reasoningEffort = target.DefaultReasoningEffort
		}
		msgs := chatMsgs
		if ttsActive {
			msgs = e.injectVoiceReminder(chatMsgs, bot, style, iter, toolKickoffSpoken)
		}
		usageBotID, usageTaskID := model.BotUsageIDs(bot)
		req := model.ChatRequest{
			Priority:        priority,
			UserID:          podOwnerID(pod),
			BotID:           usageBotID,
			TaskID:          usageTaskID,
			Purpose:         model.UsagePurposeTurn,
			Model:           modelName,
			Target:          target,
			Messages:        msgs,
			Tools:           e.toolDefinitions(pod, bot),
			MaxTokens:       reqMaxTokens,
			ReasoningEffort: reasoningEffort,
		}
		if bot.Temperature > 0 {
			t := bot.Temperature
			req.Temperature = &t
		}

		var contentSB, reasoningSB strings.Builder
		var rawStreamed bool
		var voiceFilter *voiceTagStreamFilter
		var reader *voicestyle.ReadAloudChunker
		var pendingVoice string
		var pendingVoiceTone string
		var iterSpokenEmitted bool
		var iterEffectiveSpoken string

		emitSpokenCueWithPhase := func(spoken, cueTone, phaseOverride string, maxAllowed int, interimStep bool) {
			if style.Renderer != voicestyle.RendererTTS {
				spoken = tts.StripPauseMarkers(spoken)
			}
			spoken = style.Finalize(spoken)
			if spoken == "" {
				return
			}
			if !ttsActive || e.isPodLocked(pod) || turnCtx.Err() != nil {
				return
			}
			if len(allSpoken) >= maxAllowed || iterSpokenEmitted {
				return
			}
			if style.Renderer != voicestyle.RendererChime {
				if style.SpeakInterim && (interimStep || phaseOverride == "interim") {
					if isConsecutiveDuplicateSpoken(allSpoken, spoken) {
						return
					}
				} else if isRedundantSpoken(allSpoken, spoken) {
					return
				}
			}
			phase := phaseOverride
			if phase == "" {
				phase = "opening"
				if len(allSpoken) > 0 {
					phase = "followup"
				}
			}
			iterSpokenEmitted = true
			iterEffectiveSpoken = spoken
			allSpoken = append(allSpoken, spoken)
			e.emitTTSSpeak(ctx, pod, bot, spoken, currentVoice, cueTone, phase, 0)
		}
		emitSpokenCue := func(spoken, cueTone string) {
			emitSpokenCueWithPhase(spoken, cueTone, "", interimMaxCues, false)
		}
		canMidStreamRelease := func(cue string) bool {
			if style.FinalOnly || len(allSpoken) >= interimMaxCues {
				return false
			}
			vis := contentSB.String()
			if strings.TrimSpace(vis) == "" || isShortPlainSpokenTextMax(vis, style.VerbatimRunes) {
				return false
			}
			// On SpeakInterim (Chatty) iterations after an earlier cue, hold a
			// cue that fuzzy-overlaps earlier speech until iteration end so tool
			// steps (which only suppress exact consecutive duplicates) are never
			// dropped mid-stream while final wrap-ups still run isRedundantSpoken.
			if style.SpeakInterim && len(allSpoken) > 0 && style.Renderer != voicestyle.RendererChime {
				probe := cue
				if style.Renderer != voicestyle.RendererTTS {
					probe = tts.StripPauseMarkers(probe)
				}
				probe = style.Finalize(probe)
				if probe != "" && isRedundantSpoken(allSpoken, probe) {
					return false
				}
			}
			return true
		}

		emitVisible := func(s string) {
			if s == "" {
				return
			}
			contentSB.WriteString(s)
			e.liveMu.Lock()
			e.liveSeq++
			seq := e.liveSeq
			if entry := e.live[bot.ID]; entry != nil {
				entry.content.WriteString(s)
				entry.seq = seq
				entry.updatedAt = time.Now().UTC()
			}
			e.liveMu.Unlock()
			e.publish(model.SSEEvent{Type: "token_delta", PodID: pod.ID, BotID: bot.ID, Payload: tokenDeltaPayload{Delta: s, Seq: seq}})
			// Release a held opening <voice> cue immediately once visible output
			// crosses the short-plain boundary (e.g. heading, code fence, list,
			// table, inline code, URL, path, or >320 runes) so TTS starts while
			// the rest of a long/formatted reply streams. Once interimMaxCues
			// have been spoken, hold until iteration end so an intermediate tool
			// call cannot consume the slot reserved for the final reply.
			if pendingVoice != "" && canMidStreamRelease(pendingVoice) {
				cue, cueTone := pendingVoice, pendingVoiceTone
				pendingVoice, pendingVoiceTone = "", ""
				emitSpokenCue(cue, cueTone)
			}
			if reader != nil {
				reader.Write(s)
			}
		}
		if ttsActive && style.ReadAloud {
			// Verbose style: the written reply itself is read aloud, paragraph
			// by paragraph, as it streams — no <voice> cues, no summary.
			reader = voicestyle.NewReadAloudChunker(func(chunk string) {
				if e.isPodLocked(pod) || turnCtx.Err() != nil {
					return
				}
				iterSpokenEmitted = true
				e.emitTTSSpeak(ctx, pod, bot, chunk, currentVoice, "", "read", 0)
			})
		}
		if systemHasVoicePrompt || (ttsActive && !style.ReadAloud) {
			voiceFilter = newStyledVoiceTagStreamFilter(style, emitVisible, func(spoken, cueTone string) {
				iterSpoken = append(iterSpoken, spoken)
				if !ttsActive || e.isPodLocked(pod) || turnCtx.Err() != nil {
					return
				}
				if len(allSpoken) >= maxCues || len(iterSpoken) > 1 {
					return
				}
				// Hold the opening cue briefly while visible output might still
				// turn out to be a short plain-spoken reply (such as a joke); if
				// it does, we speak the visible reply verbatim at iteration end
				// so chat log and spoken summary can never diverge.
				// Final-only styles (chime) hold the cue until the iteration ends
				// so nothing sounds on a tool kickoff. Likewise, once
				// interimMaxCues have been spoken, hold until iteration end so an
				// intermediate tool call cannot consume the slot reserved for the
				// final reply.
				if canMidStreamRelease(spoken) {
					emitSpokenCue(spoken, cueTone)
				} else {
					pendingVoice = spoken
					pendingVoiceTone = cueTone
				}
			})
		}
		// The bot can have been ended while the request was being prepared.
		if e.isHeld(bot.ID) {
			finishTurnEvents(model.MailboxDone)
			return
		}
		// Mark holds_parent_context when a prompt including the parent's frozen
		// context snapshot is about to be sent to a model.
		if bot.IsTask() && !bot.HoldsParentContext && !withheldSystem && strings.TrimSpace(bot.TaskContextSnapshot) != "" {
			e.markTaskHoldsParentContext(ctx, pod, &bot)
		}
		resp, lerr := e.deps.LLM.CompleteStream(turnCtx, req, func(d model.StreamDelta) {
			if d.ContentDelta != "" {
				rawStreamed = true
				if voiceFilter != nil {
					voiceFilter.Write(d.ContentDelta)
				} else {
					emitVisible(d.ContentDelta)
				}
			}
			if d.ReasoningDelta != "" {
				reasoningSB.WriteString(d.ReasoningDelta)
				e.liveMu.Lock()
				e.liveSeq++
				seq := e.liveSeq
				if entry := e.live[bot.ID]; entry != nil {
					entry.reasoning.WriteString(d.ReasoningDelta)
					entry.seq = seq
					entry.updatedAt = time.Now().UTC()
				}
				e.liveMu.Unlock()
				e.publish(model.SSEEvent{Type: "reasoning_delta", PodID: pod.ID, BotID: bot.ID, Payload: tokenDeltaPayload{Delta: d.ReasoningDelta, Seq: seq}})
			}
		})
		if metaPrompt != "" {
			// Spawned only after the turn's first P0 call has been served so the
			// P3 inference never grabs a single LLM slot ahead of it. It runs
			// detached from this turn: no bot_state, no EndTurn hold, and it
			// still runs when this turn ends in complete_task.
			e.spawnTaskMetadataInference(pod, bot, metaPrompt)
			metaPrompt = ""
		}
		if ending := e.isEnding(bot.ID); lerr != nil || ending {
			e.clearLiveStream(pod.ID, bot.ID)
			if ending || turnCtx.Err() != nil {
				// User clicked Stop (or daemon shutting down): mark event done cleanly.
				// If the bot is being ended, an answer that came all the same is
				// thrown away: the message it answers counts as not answered.
				finishTurnEvents(model.MailboxDone)
				measureOnEarlyExit()
				return
			}
			// Mid-turn revocation / disablement / tool-support loss caught by
			// beforeDispatch on a task override falls back to the parent's model
			// on re-resolution with a once-only notice rather than failing the
			// turn. Grant budget exhaustion never triggers fallback.
			if bot.IsTask() && target != nil && target.IsTaskOverride && !fallbackRetried &&
				!errors.Is(lerr, model.ErrGrantBudgetExceeded) && errors.Is(lerr, model.ErrBotModelUnavailable) {
				fallbackRetried = true
				continue
			}
			if errors.Is(lerr, model.ErrGrantBudgetExceeded) {
				stop = e.pauseBotForBudget(ctx, pod, bot, ev, preDrained, iter > 0 || ranApproved, purpose, turnEv, lerr)
				measureOnEarlyExit()
				return
			}
			if isTruncatedToolCallErr(lerr) && truncationRetries < maxTruncationRetries {
				truncationRetries++
				turnMaxTokens = boostMaxTokensForTarget(turnMaxTokens, target)
				e.recordLog("warn", "llm", pod, bot,
					fmt.Sprintf("Truncated tool-call JSON detected (retry %d/%d, max_tokens=%d)", truncationRetries, maxTruncationRetries, turnMaxTokens),
					lerr.Error())
				chatMsgs = append(chatMsgs, model.ChatMessage{
					Role:    "user",
					Content: "[System notice: Your previous tool call failed because its JSON arguments were cut off mid-string at the output token limit. Keep your <think> reasoning brief and write large files in smaller ~100-150 line chunks using write_file (first chunk append=false, subsequent chunks append=true) instead of a single huge heredoc or write_file call. Retry and complete the task now.]",
				})
				continue
			}
			modelName := req.Model
			if target != nil && target.Granted {
				log.Printf("ratchet [ERROR] llm granted (%s/%s): model=%s endpoint=%s: %v", pod.Slug, bot.Name, modelName, target.BaseURL, lerr)
				summary := fmt.Sprintf("LLM request failed (model=%s, shared endpoint)", modelName)
				clientDetail := "The shared LLM provider returned an error or is currently unreachable. Contact your administrator or select a different model."
				e.recordLog("error", "llm", pod, bot, summary, clientDetail)
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, fmt.Sprintf("**%s**\n\n%s", summary, clientDetail))
			} else {
				endpointLabel := "configured endpoint"
				if target != nil && target.BaseURL != "" {
					endpointLabel = target.BaseURL
				}
				summary := fmt.Sprintf("LLM request failed (model=%s, endpoint=%s)", modelName, endpointLabel)
				e.recordLog("error", "llm", pod, bot, summary, lerr.Error())
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, fmt.Sprintf("**%s**\n\n```\n%s\n```", summary, lerr.Error()))
			}
			finishTurnEvents(model.MailboxFailed)
			measureOnEarlyExit()
			return
		}
		// LLM step succeeded: clear any budget-pause episode notice dedup so a
		// future budget pause on a later turn posts a fresh notice.
		e.clearBudgetPauseNoticeEpisode(bot.ID)
		if resp.VisionFallbackError != "" && !visionWarned {
			visionWarned = true
			if target != nil && target.Granted {
				log.Printf("ratchet [WARN] llm-vision granted (%s/%s): model=%s endpoint=%s: %s", pod.Slug, bot.Name, req.Model, target.BaseURL, resp.VisionFallbackError)
				e.recordLog("warn", "llm-vision", pod, bot,
					fmt.Sprintf("Multimodal vision rejected by %s (shared endpoint)", req.Model),
					"Shared model rejected image input")
				notice := fmt.Sprintf("**Vision input rejected by %s.**\n\nThis shared model rejected image input. Choose a vision-capable model in Bot Settings or contact your administrator.", req.Model)
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, notice)
			} else {
				e.recordLog("warn", "llm-vision", pod, bot,
					fmt.Sprintf("Multimodal vision rejected by %s", req.Model), resp.VisionFallbackError)
				notice := fmt.Sprintf("**Vision input rejected by %s.**\n\nUpstream error:\n```\n%s\n```\n\nEnable `mmproj` for this model or set a Vision Model in Bot Settings.",
					req.Model, resp.VisionFallbackError)
				e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, notice)
			}
		}
		if voiceFilter != nil {
			voiceFilter.Flush()
			if !rawStreamed {
				// Non-streaming response (e.g. a unit-test fake returning
				// ChatResponse{Content: ...} without invoking onDelta).
				voiceFilter.Write(resp.Content)
				voiceFilter.Flush()
			}
			resp.Content = contentSB.String()
		} else if resp.Content == "" && contentSB.Len() > 0 {
			resp.Content = contentSB.String()
		}
		if reader != nil {
			if !rawStreamed && voiceFilter == nil {
				reader.Write(resp.Content)
			}
			reader.Flush()
		}
		if resp.ReasoningContent == "" && reasoningSB.Len() > 0 {
			resp.ReasoningContent = reasoningSB.String()
		}
		if lerr == nil && hasTruncatedLengthStop(resp) && truncationRetries < maxTruncationRetries {
			e.clearLiveStream(pod.ID, bot.ID)
			truncationRetries++
			turnMaxTokens = boostMaxTokensForTarget(turnMaxTokens, target)
			e.recordLog("warn", "llm", pod, bot,
				fmt.Sprintf("Truncated generation at max_tokens detected (retry %d/%d, max_tokens=%d)", truncationRetries, maxTruncationRetries, turnMaxTokens),
				"finish_reason=length with no complete reply or tool call")
			chatMsgs = append(chatMsgs, model.ChatMessage{
				Role:    "user",
				Content: "[System notice: Your previous output hit the max_tokens limit before completing your reply or tool call. Keep your <think> reasoning brief and write large files in smaller ~100-150 line chunks using write_file (first chunk append=false, subsequent chunks append=true) instead of a single huge heredoc or write_file call. Retry and complete the task now.]",
			})
			continue
		}
		// Short-answer safety: if the model put its entire reply inside
		// <voice>...</voice> with nothing outside, surface the spoken text as the
		// chat bubble content instead of triggering empty-response handling.
		voiceOnlyReply := false
		if (ttsActive || systemHasVoicePrompt) && len(resp.ToolCalls) == 0 && strings.TrimSpace(resp.Content) == "" && len(iterSpoken) > 0 {
			resp.Content = tts.StripPauseMarkers(iterSpoken[0])
			voiceOnlyReply = true
		}
		if pendingVoice != "" {
			cue, cueTone := pendingVoice, pendingVoiceTone
			pendingVoice, pendingVoiceTone = "", ""
			if !voiceOnlyReply && len(resp.ToolCalls) == 0 && isShortPlainSpokenTextMax(resp.Content, style.VerbatimRunes) {
				if verbatim := cleanShortSpokenText(resp.Content); verbatim != "" {
					cue = verbatim
				}
			}
			if len(resp.ToolCalls) == 0 {
				emitSpokenCueWithPhase(cue, cueTone, "", maxCues, false)
			} else if !style.FinalOnly {
				phaseOverride := ""
				if style.SpeakInterim && iter > 0 {
					phaseOverride = "interim"
				}
				emitSpokenCueWithPhase(cue, cueTone, phaseOverride, interimMaxCues, true)
			}
		}
		if style.SpeakInterim && len(resp.ToolCalls) > 0 && !iterSpokenEmitted && len(iterSpoken) == 0 && strings.TrimSpace(resp.Content) != "" {
			if spoken := cleanInterimSpokenText(resp.Content, style); spoken != "" {
				interimTone := ""
				if e.isBotCaramelVoice(bot) {
					interimTone = "thinking"
				}
				emitSpokenCueWithPhase(spoken, interimTone, "interim", interimMaxCues, true)
			}
		}
		if resp.Content == "" && resp.ReasoningContent == "" && len(resp.ToolCalls) == 0 {
			e.clearLiveStream(pod.ID, bot.ID)
			endpointLabel := "configured endpoint"
			if target != nil && target.Granted {
				endpointLabel = "shared endpoint"
			} else if target != nil && target.BaseURL != "" {
				endpointLabel = target.BaseURL
			}
			summary := fmt.Sprintf("LLM returned an empty response (model=%s, finish_reason=%q)", req.Model, resp.FinishReason)
			e.recordLog("warn", "llm", pod, bot, summary, "0 content tokens and 0 tool calls received from upstream endpoint "+endpointLabel)
			e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, summary)
			break
		}

		// Persist the assistant message and broadcast message_created so the Web UI
		// replaces its ephemeral streaming preview with the committed message row.
		var savedAsst model.Message
		saved := false
		if resp.Content != "" || len(resp.ToolCalls) > 0 || resp.ReasoningContent != "" {
			var err error
			var ends []string
			if len(resp.ToolCalls) == 0 {
				// The final answer and the end of its events are stored in one: an
				// archive comes before both or after both.
				ends = turnEventIDs()
			}
			savedAsst, err = e.deps.Store.AppendMessage(ctx, model.Message{
				EndsEvents:       ends,
				BotID:            bot.ID,
				PodID:            pod.ID,
				Role:             "assistant",
				EventType:        model.EventAssistant,
				ChainID:          ev.ChainID,
				HopCount:         ev.HopCount,
				Content:          resp.Content,
				ReasoningContent: resp.ReasoningContent,
				ToolCalls:        resp.ToolCalls,
				CreatedAt:        time.Now().UTC(),
			})
			if err == nil {
				saved = true
				// The prompt of this call held every transcript row before the reply.
				if e.deps.Compactor != nil {
					e.deps.Compactor.RecordPromptUsage(bot.ID, checkpointID(checkpoint), resp.PromptTokens, savedAsst.Seq-1)
				}
				// Clear the live streaming buffers before broadcasting the committed
				// message so a snapshot taken after the assistant message is persisted
				// never duplicates the committed text in Live.Content / Live.Reasoning.
				e.clearLiveStream(pod.ID, bot.ID)
				e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: savedAsst})
			}
		}

		if len(resp.ToolCalls) == 0 {
			// Post-turn fallback: when the model omitted <voice> on a final
			// answer (including short plain-spoken replies meant to be spoken
			// verbatim), synthesize or speak it asynchronously.
			if saved {
				bot = e.effectiveBot(ctx, e.refreshBotTTSState(ctx, bot.ID, bot))
				finalStyle := voiceStyleFor(bot)
				if e.isBotTTSActive(pod, bot) && !iterSpokenEmitted && len(allSpoken) < finalStyle.EffectiveMaxCuesPerTurn() && strings.TrimSpace(savedAsst.Content) != "" {
					e.spawnFallbackTTSSummary(pod, bot, savedAsst, allSpoken)
				}
				// Android push: a final assistant reply (no tool calls) is the
				// "reply" notification trigger. Include a short plain-spoken
				// summary + voice when spoken summaries are enabled on this bot.
				if strings.TrimSpace(savedAsst.Content) != "" {
					var spokenText, ttsVoice string
					if bot.TTSEnabled {
						pushStyle := voiceStyleFor(bot)
						switch {
						case pushStyle.ReadAloud:
							// Background playback gets the opening of the reply.
							if chunks := voicestyle.ReadAloudChunks(savedAsst.Content); len(chunks) > 0 {
								spokenText = chunks[0]
							}
						case iterEffectiveSpoken != "":
							spokenText = iterEffectiveSpoken
						case pushStyle.ExplicitOnly:
							// Quiet style: the bot chose not to speak.
						case pushStyle.Renderer == voicestyle.RendererChime:
							spokenText = tone.ChimeOK
						case isShortPlainSpokenTextMax(savedAsst.Content, pushStyle.VerbatimRunes):
							spokenText = cleanShortSpokenText(savedAsst.Content)
						default:
							spokenText = pushStyle.Finalize(cleanVoiceTextFor(pushStyle, savedAsst.Content))
						}
						if spokenText != "" {
							ttsVoice = e.ttsVoiceFor(bot)
						}
					}
					e.notifyPush(ctx, pod, bot, model.PushEvent{
						Kind:             "reply",
						MessageSeq:       savedAsst.Seq,
						Body:             savedAsst.Content,
						SpokenText:       spokenText,
						TTSVoice:         ttsVoice,
						TriggerEventType: ev.EventType,
					})
				}
			}
			break // final answer
		}

		if len(allSpoken) > 0 {
			toolKickoffSpoken = true
		}

		// Append the assistant tool-call message to the in-memory conversation.
		chatMsgs = append(chatMsgs, model.ChatMessage{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		// Execute every tool call, then inject any mid-turn mailbox arrivals.
		tc := toolCtx{
			engine:           e,
			ctx:              turnCtx,
			pod:              pod,
			bot:              bot,
			chainID:          turnEv.chainID,
			hop:              turnEv.hop,
			requester:        turnEv.requester,
			userOwned:        turnEv.userOwned,
			clearedPeerChain: turnEv.clearedPeerChain,
			wakeSource:       turnEv.wakeSource,
			assistantText:    resp.Content,
			pendingMedia:     turnMedia,
			mediaSynced:      &mediaSynced,
			turnEvents:       turnEventIDs(),
		}
		answerUnrun := func(callID, content string) {
			savedSkip, err := e.deps.Store.AppendMessage(ctx, model.Message{
				BotID:      bot.ID,
				PodID:      pod.ID,
				Role:       "tool",
				EventType:  model.EventToolResult,
				ChainID:    turnEv.chainID,
				HopCount:   turnEv.hop,
				Content:    content,
				ToolCallID: callID,
				CreatedAt:  time.Now().UTC(),
			})
			if err == nil {
				e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: savedSkip})
			}
		}
		for idx, call := range resp.ToolCalls {
			// Check immediately before publishing running_tool so a cancelled turn
			// never writes a stale running_tool state after StopBot restored sleeping.
			if turnCtx.Err() != nil {
				answer := model.StoppedToolResultContent
				if e.isEnding(bot.ID) {
					answer = model.ArchivedToolResultContent
				}
				for _, cut := range resp.ToolCalls[idx:] {
					answerUnrun(cut.ID, answer)
				}
				finishTurnEvents(model.MailboxDone)
				measureOnEarlyExit()
				return
			}
			e.setState(ctx, pod.ID, bot.ID, model.BotStateRunningTool, call.Function.Name)
			tc.toolCallID = call.ID
			tc.interviewOut = nil
			tc.secretOut = nil
			tc.alertOut = nil
			tc.approvalOut = nil
			result := e.executeTool(&tc, call)
			eventType := model.EventToolResult
			if tc.approvalOut != nil {
				eventType = model.EventBashApprovalPrompt
				suspendedForApproval = true
			} else if tc.interviewOut != nil {
				eventType = model.EventInterviewPrompt
				suspendedForInterview = true
			} else if tc.secretOut != nil {
				eventType = model.EventSecretPrompt
				suspendedForInterview = true
			} else if tc.alertOut != nil {
				eventType = model.EventUserAlert
			}
			savedTool, terr := tc.savedResult, error(nil)
			if savedTool.Seq == 0 {
				savedTool, terr = e.deps.Store.AppendMessage(ctx, model.Message{
					BotID:      bot.ID,
					PodID:      pod.ID,
					Role:       "tool",
					EventType:  eventType,
					ChainID:    turnEv.chainID,
					HopCount:   turnEv.hop,
					Content:    result,
					ToolCallID: call.ID,
					CreatedAt:  time.Now().UTC(),
				})
			}
			if !errors.Is(terr, model.ErrBotArchived) {
				e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: savedTool})
				e.notifyToolPush(ctx, pod, bot, savedTool, eventType, tc)
			}
			chatMsgs = append(chatMsgs, model.ChatMessage{
				Role:       "tool",
				Content:    result,
				ToolCallID: call.ID,
			})
			if tc.approvalOut != nil {
				// Stop on the first gated call in this model step: never execute
				// later tool calls before approval, and record a skipped tool
				// result for each trailing call so tool-call framing stays valid.
				skipMsg := fmt.Sprintf("skipped: awaiting approval of an earlier command (approval_id=%s); re-issue after approval if still needed.", tc.approvalOut.ID)
				for _, trailing := range resp.ToolCalls[idx+1:] {
					answerUnrun(trailing.ID, skipMsg)
					chatMsgs = append(chatMsgs, model.ChatMessage{
						Role:       "tool",
						Content:    skipMsg,
						ToolCallID: trailing.ID,
					})
				}
				break
			}
			if tc.completeTask {
				break
			}
		}
		if tc.completeTask {
			// complete_task is terminal: end the turn with no further LLM or
			// tool iteration. The turn context stays live (only user Close
			// cancels it); the defer below cleans it up normally.
			break
		}

		if e.isEnding(bot.ID) && !suspendedForApproval && !suspendedForInterview {
			finishTurnEvents(model.MailboxDone)
			measureOnEarlyExit()
			return
		}

		// Inject any workspace images loaded via view_image this turn as
		// synthetic in-memory messages so the next LLM iteration routes to the
		// vision model and inspects them. These are never persisted to SQLite,
		// and an assistant bridge keeps strict alternating-role Jinja templates
		// happy when the preceding message is a tool result.
		if len(tc.viewedImages) > 0 {
			paths := make([]string, 0, len(tc.viewedImages))
			urls := make([]string, 0, len(tc.viewedImages))
			for _, img := range tc.viewedImages {
				paths = append(paths, img.Path)
				urls = append(urls, img.DataURL)
			}
			if len(chatMsgs) > 0 && chatMsgs[len(chatMsgs)-1].Role == "tool" {
				chatMsgs = append(chatMsgs, model.ChatMessage{Role: "assistant", Content: "Loaded image from workspace for visual inspection."})
			}
			chatMsgs = append(chatMsgs, model.ChatMessage{
				Role:      "user",
				Content:   fmt.Sprintf("[Workspace image(s) loaded via view_image: %s — inspect visually to answer the user's request.]", strings.Join(paths, ", ")),
				ImageURLs: urls,
			})
		}

		// Bash approval suspension: durably suspend into waiting_input and
		// release the Pod container hold immediately. Any concurrently arriving
		// wakes remain safely queued in mailbox_events until decided or expired.
		if suspendedForApproval {
			endTurn(model.MailboxDone)
			e.setState(ctx, pod.ID, bot.ID, model.BotStateWaitingInput, e.approvalActivity(ctx, bot.ID))
			measureOnEarlyExit()
			return
		}

		// Interview suspension: after a tool call raised an InterviewPrompt, do
		// not loop straight back into another LLM call. Wait for the user's
		// reply unless a fresh mailbox event is already pending.
		if suspendedForInterview {
			suspendedForInterview = false
			if pending, perr := e.deps.Store.ListBotsWithPendingMailbox(ctx); perr == nil && containsString(pending, bot.ID) {
				// A new event is already queued (e.g. a fast interview reply):
				// fall through and let the normal mid-turn injection process it.
			} else {
				endTurn(model.MailboxDone)
				e.setState(ctx, pod.ID, bot.ID, model.BotStateWaitingInput, "Awaiting user answer")
				// The turn stops here, before maybeCompact: still report
				// how full the context is (no compaction while waiting).
				measureOnEarlyExit()
				return
			}
		}

		// Mid-turn tool-boundary injection.
		// These end with the turn, like the event that started it.
		drained, _ := e.deps.Store.DrainPendingMailbox(ctx, bot.ID)
		for _, mev := range drained {
			p := parseInboxPayload(mev.Payload)
			if mev.EventType == model.EventBashApprovalResponse && p.ApprovalDecision == model.BashApprovalStatusApproved {
				// Commands run at the start of a turn, and this one was missed there.
				_ = retryStore(ctx, func(ctx context.Context) error {
					return e.deps.Store.UpdateMailboxStatus(ctx, mev.ID, model.MailboxPending)
				})
				continue
			}
			if !p.AlreadyAppended {
				if err := e.materializeEvent(ctx, pod, bot, &mev); err != nil {
					e.requeue(ctx, pod, bot, "Failed to store a queued message in the bot's log", err, mev.ID)
					continue
				}
			}
			preDrained = append(preDrained, mev)
			if len(chatMsgs) > 0 && chatMsgs[len(chatMsgs)-1].Role == "tool" {
				chatMsgs = append(chatMsgs, model.ChatMessage{Role: "assistant", Content: "Tool execution complete; reading new event."})
			}
			evContent := p.Content
			if mev.EventType == model.EventBotMessage {
				crossPod := mev.SenderPodID != "" && mev.SenderPodID != pod.ID
				evContent = model.FormatBotMessagePrompt(p.Sender, p.SenderPodSlug, crossPod, evContent)
			} else if mev.EventType == model.EventTaskEvent {
				evContent = model.FormatTaskEventContent(evContent)
			}
			injected, extraMedia := e.enrichMessagesWithPodMedia(pod, []model.ChatMessage{{Role: "user", Content: evContent}})
			chatMsgs = append(chatMsgs, injected...)
			if len(extraMedia) > 0 {
				turnMedia = append(turnMedia, extraMedia...)
				mediaSynced = false
			}
			e.updateWakeSource(&turnEv, pod, &mev)
			if !bot.IsTask() {
				e.applyTurnEvent(ctx, pod, bot, &mev, &turnEv)
			}
		}
	}

	endTurn(model.MailboxDone)

	// Post-turn compaction watermark check. Stop leaves it running; only ending
	// the bot cancels it.
	if e.isHeld(bot.ID) {
		return
	}
	e.maybeCompact(compactCtx, pod, bot, systemPrefix, checkpoint)
	return false
}

// relocateTurnEventsToTail handles inbound AlreadyAppended events (such as a
// SendUserMessage, send_bot_message, task_event, timer, or webhook) that were
// persisted to SQLite while the previous turn's non-tool LLM response was still
// streaming — giving the inbound user message a lower Seq than the previous
// turn's assistant reply even though that turn never saw it. When the current
// turn runs for those events, their Message rows are moved in-memory after the
// latest assistant message so the LLM receives a valid causal prompt ending on
// Role=="user" without duplicating rows in SQLite.
func relocateTurnEventsToTail(recent []model.Message, afterSeq int64, ev *model.MailboxEvent, preDrained []model.MailboxEvent) []model.Message {
	lastAsstIdx := -1
	maxSeq := afterSeq
	for i := range recent {
		if recent[i].Seq > maxSeq {
			maxSeq = recent[i].Seq
		}
		if recent[i].Role == "assistant" {
			lastAsstIdx = i
		}
	}

	turnEvents := make([]model.MailboxEvent, 0, 1+len(preDrained))
	if ev != nil {
		turnEvents = append(turnEvents, *ev)
	}
	turnEvents = append(turnEvents, preDrained...)

	relocateIdx := make(map[int]bool)
	matchedTailIdx := make(map[int]bool)
	var syntheticTail []model.Message

	for _, mev := range turnEvents {
		p := parseInboxPayload(mev.Payload)
		if !p.AlreadyAppended {
			// Materialized immediately before ListMessagesAfterSeq; already at tail.
			continue
		}
		if p.MessageSeq > 0 {
			foundIdx := -1
			for i := range recent {
				if recent[i].Seq == p.MessageSeq {
					foundIdx = i
					break
				}
			}
			if foundIdx >= 0 {
				if lastAsstIdx >= 0 && foundIdx < lastAsstIdx {
					relocateIdx[foundIdx] = true
				} else {
					matchedTailIdx[foundIdx] = true
				}
				continue
			}
			// MessageSeq was compacted into a checkpoint by the previous turn's
			// post-turn compaction before this turn ran: re-surface in memory.
			if strings.TrimSpace(p.Content) != "" {
				maxSeq++
				syntheticTail = append(syntheticTail, model.Message{
					Seq:           maxSeq,
					BotID:         mev.BotID,
					PodID:         mev.PodID,
					Role:          "user",
					EventType:     mev.EventType,
					Sender:        p.Sender,
					SenderPodID:   p.SenderPodID,
					SenderPodSlug: p.SenderPodSlug,
					ChainID:       mev.ChainID,
					HopCount:      mev.HopCount,
					Content:       p.Content,
					CreatedAt:     mev.CreatedAt,
				})
			}
			continue
		}

		// Fallback when MessageSeq == 0 (idempotent request_id admission reserved
		// before AppendMessage, legacy row, or synthetic unit-test event).
		if strings.TrimSpace(p.Content) == "" {
			continue
		}
		alreadyAtTail := false
		for i := lastAsstIdx + 1; i < len(recent); i++ {
			if !matchedTailIdx[i] && recent[i].Role == "user" && recent[i].Content == p.Content {
				matchedTailIdx[i] = true
				alreadyAtTail = true
				break
			}
		}
		if alreadyAtTail {
			continue
		}
		relocated := false
		for i := lastAsstIdx - 1; i >= 0; i-- {
			if !relocateIdx[i] && recent[i].Role == "user" && recent[i].Content == p.Content {
				relocateIdx[i] = true
				relocated = true
				break
			}
		}
		if !relocated && (lastAsstIdx >= 0 || len(recent) == 0) {
			maxSeq++
			syntheticTail = append(syntheticTail, model.Message{
				Seq:           maxSeq,
				BotID:         mev.BotID,
				PodID:         mev.PodID,
				Role:          "user",
				EventType:     mev.EventType,
				Sender:        p.Sender,
				SenderPodID:   p.SenderPodID,
				SenderPodSlug: p.SenderPodSlug,
				ChainID:       mev.ChainID,
				HopCount:      mev.HopCount,
				Content:       p.Content,
				CreatedAt:     mev.CreatedAt,
			})
		}
	}

	if len(relocateIdx) == 0 && len(syntheticTail) == 0 {
		return recent
	}

	reordered := make([]model.Message, 0, len(recent)+len(syntheticTail))
	if lastAsstIdx >= 0 {
		for i := 0; i <= lastAsstIdx; i++ {
			if !relocateIdx[i] {
				reordered = append(reordered, recent[i])
			}
		}
		for i := 0; i < lastAsstIdx; i++ {
			if relocateIdx[i] {
				reordered = append(reordered, recent[i])
			}
		}
		for i := lastAsstIdx + 1; i < len(recent); i++ {
			reordered = append(reordered, recent[i])
		}
	} else {
		reordered = append(reordered, recent...)
	}
	reordered = append(reordered, syntheticTail...)
	return reordered
}

// checkpointID is the ID of cp, or "" when there is none.
func checkpointID(cp *model.Checkpoint) string {
	if cp == nil {
		return ""
	}
	return cp.ID
}

// maybeCompact runs the compactor when the high watermark is reached.
func (e *Engine) maybeCompact(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string, checkpoint *model.Checkpoint) {
	if e.deps.Compactor == nil {
		return
	}
	afterSeq := int64(0)
	if checkpoint != nil {
		afterSeq = checkpoint.CoveredThroughSeq
	}
	recent, _ := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, afterSeq)
	ctxBot, target := e.botWithResolvedContext(ctx, pod, bot)
	promptRecent := e.preparePromptMessages(ctx, pod, bot, checkpoint, recent)
	overhead := e.promptOverheadFor(pod, ctxBot, target)
	// One measurement decides compaction and feeds the UI's context gauge, so
	// the gauge shows exactly what the decision saw.
	usage, due := e.deps.Compactor.CompactionCheck(ctxBot, checkpoint, promptRecent, systemPrefix, overhead)
	e.recordContextUsage(pod, bot.ID, usage)
	if !due {
		return
	}
	e.setState(ctx, pod.ID, bot.ID, model.BotStateCompacting, "")
	if target != nil {
		ctxBot.Model = target.ModelID
	} else {
		ctxBot.Model = e.modelFor(ctxBot)
	}
	cp, err := e.deps.Compactor.Compact(ctx, pod, ctxBot, systemPrefix, overhead)
	if err != nil {
		if errors.Is(err, model.ErrGrantBudgetExceeded) {
			// Post-turn background compaction degrades quietly on budget
			// exhaustion without pausing the bot (the turn already finished).
			// Log at info with empty Pod/Bot/Details so AdminOnly log_entry
			// broadcasts never toast admins or leak grantee Pod/Bot names.
			e.recordLog("info", "compaction", model.Pod{}, model.Bot{}, "Background compaction skipped: shared model budget exhausted", "")
			return
		}
		e.recordLog("error", "compaction", pod, bot, "Context compaction failed", err.Error())
		return
	}
	if cp == nil {
		return
	}
	_ = e.deps.Store.SetBotActiveCheckpoint(ctx, bot.ID, cp.ID)
	e.publish(model.SSEEvent{Type: "checkpoint_created", PodID: pod.ID, BotID: bot.ID, Payload: *cp})
	e.measureContextUsage(ctx, pod, bot, systemPrefix, cp)
}

// promptOverhead is what a turn's request carries beside the transcript (the
// tool schemas and the reply reserve), as the compactor must count it.
func (e *Engine) promptOverhead(pod model.Pod, bot model.Bot) model.PromptOverhead {
	return model.PromptOverhead{Tools: e.toolDefinitions(pod, bot), MaxTokens: e.replyReserveTokens()}
}

func (e *Engine) promptOverheadFor(pod model.Pod, bot model.Bot, target *model.LLMTarget) model.PromptOverhead {
	return model.PromptOverhead{Tools: e.toolDefinitions(pod, bot), MaxTokens: e.replyReserveTokensFor(target)}
}

// resolveBotModel resolves the runtime LLMTarget via the router when present,
// or builds a fallback target from bot fields (for unit tests using a plain
// fake model.LLMClient without an llm.Router).
func (e *Engine) resolveBotModel(ctx context.Context, pod model.Pod, bot model.Bot, purpose string) (*model.LLMTarget, error) {
	if resolver, ok := e.deps.LLM.(model.LLMResolver); ok && resolver != nil {
		return resolver.ResolveBotModel(ctx, pod, bot, purpose)
	}
	modelName := e.modelFor(bot)
	hasVision := strings.TrimSpace(bot.VisionModel) != ""
	if purpose == "vision" {
		modelName = e.visionModelFor(bot)
	}
	return &model.LLMTarget{
		EndpointID:     "_test_client",
		BaseURL:        "",
		ModelID:        modelName,
		DisplayName:    modelName,
		ContextWindow:  e.deps.Cfg.DefaultContextTokens,
		MaxTokens:      e.maxTokens(),
		SupportsTools:  true,
		SupportsVision: hasVision,
		IsEnvFallback:  true,
	}, nil
}

// applyResolvedTargetContext overlays the resolved model's context window onto
// bot, restoring the parent's explicit ContextWindow when a task fell back to
// its parent's model.
func (e *Engine) applyResolvedTargetContext(bot model.Bot, target *model.LLMTarget) model.Bot {
	if target == nil {
		return bot
	}
	if target.TaskFallback != nil && bot.TaskOverlay != nil && bot.TaskOverlay.Parent.ContextWindow > 0 {
		bot.ContextWindow = bot.TaskOverlay.Parent.ContextWindow
	}
	if target.ContextWindow > 0 {
		if bot.ContextWindow <= 0 {
			bot.ContextWindow = target.ContextWindow
		} else if !target.IsEnvFallback && e.deps.Cfg.DefaultContextTokens > 0 && bot.ContextWindow == e.deps.Cfg.DefaultContextTokens && target.ContextWindow < bot.ContextWindow {
			bot.ContextWindow = target.ContextWindow
		}
	}
	return bot
}

// botWithResolvedContext overlays the resolved model's context window onto bot
// when the bot does not specify an explicit ContextWindow override (0 = inherit),
// or when an existing pre-Stage-1 bot row still carries the stamped server
// DefaultContextTokens and a user-configured model has a smaller real window.
func (e *Engine) botWithResolvedContext(ctx context.Context, pod model.Pod, bot model.Bot) (model.Bot, *model.LLMTarget) {
	target, err := e.resolveBotModel(ctx, pod, bot, "chat")
	if err != nil || target == nil {
		return bot, nil
	}
	return e.applyResolvedTargetContext(bot, target), target
}

// reconcileTaskFallbackNotice emits a UI-only system notice at most once per
// (failed model, cause) when a task falls back to its parent's model, and
// clears the stored notice key when the task's model becomes available again.
func (e *Engine) reconcileTaskFallbackNotice(ctx context.Context, pod model.Pod, bot *model.Bot, target *model.LLMTarget) {
	if bot == nil || !bot.IsTask() || e.deps.Store == nil || target == nil {
		return
	}
	if target.TaskFallback != nil {
		key := target.TaskFallback.NoticedKey()
		if key == "" || bot.TaskFallbackNoticedKey == key {
			return
		}
		var notice string
		if target.TaskFallback.Cause == model.TaskFallbackCauseHoldsParentContext {
			notice = "This task already holds context from its parent, so it stays on the parent's model. Turn on sharing or start a new task to use the configured task model."
		} else {
			notice = fmt.Sprintf("Task model unavailable (%s); falling back to parent bot's model.", target.TaskFallback.Reason)
		}
		saved, err := e.deps.Store.AppendMessage(ctx, model.Message{
			BotID:     bot.ID,
			PodID:     pod.ID,
			Role:      "system",
			EventType: model.EventSystemNotice,
			Sender:    "ratchet",
			Content:   notice,
			CreatedAt: time.Now().UTC(),
		})
		if err == nil {
			e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
		}
		if serr := e.deps.Store.SetTaskFallbackNoticedKey(ctx, bot.ID, key); serr == nil {
			bot.TaskFallbackNoticedKey = key
		}
		e.recordLog("warn", "llm", pod, *bot, "Task model fallback", notice)
		return
	}
	if bot.TaskFallbackNoticedKey != "" {
		if serr := e.deps.Store.SetTaskFallbackNoticedKey(ctx, bot.ID, ""); serr == nil {
			bot.TaskFallbackNoticedKey = ""
		}
	}
}

// promptBudgetForWindow mirrors compaction.Compactor.promptBudget so pre-turn
// overflow checks enforce the exact same usable prompt token ceiling.
func promptBudgetForWindow(window, replyReserve int) int {
	if window <= 0 {
		return 0
	}
	if replyReserve <= 0 {
		replyReserve = 16384
	}
	if replyReserve > window/2 {
		replyReserve = window / 2
	}
	if budget := window - replyReserve; budget > 0 {
		return budget
	}
	return 0
}

// ensureFitsContextWindow checks whether the assembled prompt exceeds the
// resolved model's prompt budget (e.g. after a live switch to a smaller-window
// task model). Uses Compactor.ContextUsage so provider-reported prompt totals
// (when larger than the local char heuristic) are honored. When over budget, it
// runs automatic compaction first and rebuilds the prompt; if compaction fails
// due to an exhausted grant budget, that error is surfaced directly instead of
// being masked as a context-window overflow.
func (e *Engine) ensureFitsContextWindow(
	ctx, turnCtx context.Context,
	pod model.Pod,
	bot model.Bot,
	target *model.LLMTarget,
	systemPrefix string,
	checkpoint **model.Checkpoint,
	recent *[]model.Message,
	promptRecent *[]model.Message,
	chatMsgs *[]model.ChatMessage,
	turnMedia *[]podMediaFile,
) (bool, string, error) {
	if e.deps.Compactor == nil || target == nil {
		return true, "", nil
	}
	ctxBot := e.applyResolvedTargetContext(bot, target)
	window := ctxBot.ContextWindow
	if window <= 0 {
		window = e.deps.Cfg.DefaultContextTokens
	}
	if window <= 0 {
		return true, "", nil
	}
	overhead := e.promptOverheadFor(pod, ctxBot, target)
	usage := e.deps.Compactor.ContextUsage(ctxBot, *checkpoint, *promptRecent, systemPrefix, overhead)
	effectiveWindow := window
	if usage.Window > 0 {
		effectiveWindow = usage.Window
	}
	budget := promptBudgetForWindow(effectiveWindow, overhead.MaxTokens)
	if effectiveWindow <= 0 || budget <= 0 || usage.Tokens <= budget {
		return true, "", nil
	}
	e.setState(ctx, pod.ID, bot.ID, model.BotStateCompacting, "")
	ctxBot.Model = target.ModelID
	cp, cerr := e.deps.Compactor.Compact(turnCtx, pod, ctxBot, systemPrefix, overhead)
	e.setState(ctx, pod.ID, bot.ID, model.BotStateThinking, "")
	if cerr != nil && errors.Is(cerr, model.ErrGrantBudgetExceeded) {
		e.recordContextUsage(pod, bot.ID, usage)
		return false, "", cerr
	}
	if cerr == nil && cp != nil {
		_ = e.deps.Store.SetBotActiveCheckpoint(ctx, bot.ID, cp.ID)
		e.publish(model.SSEEvent{Type: "checkpoint_created", PodID: pod.ID, BotID: bot.ID, Payload: *cp})
		*checkpoint = cp
		newRecent, _ := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, cp.CoveredThroughSeq)
		*recent = newRecent
		*promptRecent = e.preparePromptMessages(ctx, pod, bot, cp, newRecent)
		rebuilt := e.deps.Compactor.BuildPromptMessages(systemPrefix, cp, *promptRecent)
		rebuilt, media := e.enrichMessagesWithPodMedia(pod, rebuilt)
		*chatMsgs = rebuilt
		*turnMedia = media
		usage = e.deps.Compactor.ContextUsage(ctxBot, *checkpoint, *promptRecent, systemPrefix, overhead)
		e.recordContextUsage(pod, bot.ID, usage)
		if usage.Tokens <= budget {
			return true, "", nil
		}
	} else {
		e.recordContextUsage(pod, bot.ID, usage)
	}
	return false, fmt.Sprintf("**Context exceeds model window (%d / %d tokens)**\n\nThis conversation exceeds the selected model's prompt budget (%d tokens within a %d-token window) even after attempting compaction. Switch to a model with a larger context window or start a new task.", usage.Tokens, effectiveWindow, budget, effectiveWindow), nil
}

func formatGrantBudgetExceededNotice(err error) string {
	var gbe *model.GrantBudgetExceededError
	if errors.As(err, &gbe) {
		reason := strings.TrimSpace(gbe.Reason)
		if gbe.PauseReason == model.BudgetPauseReasonInFlight {
			if reason != "" {
				return fmt.Sprintf("**Model budget busy (in-flight calls)**\n\nPaused because other running calls are holding the remaining token budget headroom (%s). This bot will resume automatically once those calls finish, or when the budget is raised or resets.", reason)
			}
			return "**Model budget busy (in-flight calls)**\n\nPaused because other running calls are holding the remaining token budget headroom. This bot will resume automatically once those calls finish, or when the budget is raised or resets."
		}
		if reason != "" {
			return fmt.Sprintf("**Model budget exhausted**\n\nThe selected LLM model's usage budget is exhausted (%s). Check model settings or contact the model owner.", reason)
		}
	}
	return "**Model budget exhausted**\n\nThe selected LLM model's usage budget has been exhausted. Check model settings or contact the model owner."
}

func sanitizeResolveError(err error) string {
	switch {
	case errors.Is(err, secrets.ErrKeyUnavailable), errors.Is(err, secrets.ErrDecryptFailed):
		return "The server secrets key is unavailable or could not decrypt endpoint credentials. Contact your administrator."
	case errors.Is(err, llm.ErrSSRFBlocked):
		return "The configured endpoint URL is blocked by server SSRF policy."
	case errors.Is(err, model.ErrNoLLMConfigured):
		return "No working LLM model is configured for this account. Set one up in Account → Models & Endpoints."
	default:
		return "Could not resolve an LLM model for this bot. Check Account → Models & Endpoints or contact an administrator."
	}
}

func formatModelUnavailableNotice(targetBotID string, err *model.BotModelUnavailableError) string {
	purpose := err.Purpose
	if purpose == "" {
		purpose = "chat"
	}
	if err.IsAccountDefault {
		label := err.ModelLabel
		if label == "" {
			label = "Account Default"
		}
		return fmt.Sprintf(
			`<llm_model_unavailable bot_id=%q model_id=%q purpose=%q account_default="1">**Account Default LLM model unavailable (%s)** — %s. This bot will not fall back automatically. Configure or select a working default model in Account → Models &amp; Endpoints.</llm_model_unavailable>`,
			targetBotID, err.ModelRowID, purpose, label, err.Reason,
		)
	}
	label := err.ModelLabel
	if label == "" {
		label = err.ModelRowID
	}
	return fmt.Sprintf(
		`<llm_model_unavailable bot_id=%q model_id=%q purpose=%q account_default="0">**Selected LLM model unavailable (%s)** — %s. This bot will not fall back to another model automatically. Choose another model in Bot Settings → Model or switch it to your Account Default.</llm_model_unavailable>`,
		targetBotID, err.ModelRowID, purpose, label, err.Reason,
	)
}

// requeue puts claimed events back in the queue, to be tried again, because of err. If that
// fails too, the bot's next loop recovers them.
// The log has a failure once for an event, however often that is tried.
func (e *Engine) requeue(ctx context.Context, pod model.Pod, bot model.Bot, what string, err error, eventIDs ...string) {
	if !errors.Is(err, model.ErrPodLocked) && !errors.Is(err, model.ErrBotArchived) {
		e.mu.Lock()
		logged := true
		for _, id := range eventIDs {
			logged = logged && e.failedEvents[id] != ""
			e.failedEvents[id] = bot.ID
		}
		e.mu.Unlock()
		if !logged {
			e.recordLog("error", "actor", pod, bot, what+"; it is tried again", err.Error())
		}
	}
	for _, id := range eventIDs {
		_ = retryStore(ctx, func(ctx context.Context) error {
			return e.deps.Store.UpdateMailboxStatus(ctx, id, model.MailboxPending)
		})
	}
}

func (e *Engine) forgetFailedEvents(eventIDs []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, id := range eventIDs {
		delete(e.failedEvents, id)
	}
}

// materializeEvent appends a user-role Message for a not-yet-appended mailbox
// event (the paused/resumed path) and broadcasts message_created. The event counts as
// appended from then on, also if its turn is cut short and it is taken again.
func (e *Engine) materializeEvent(ctx context.Context, pod model.Pod, bot model.Bot, ev *model.MailboxEvent) error {
	saved, err := e.deps.Store.AppendMessage(ctx, eventMessage(ev))
	if err != nil {
		return err
	}
	e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	return nil
}

// eventMessage returns the message of a mailbox event that is not in the log yet.
func eventMessage(ev *model.MailboxEvent) model.Message {
	p := parseInboxPayload(ev.Payload)
	return model.Message{
		OfEvent:       ev.ID,
		BotID:         ev.BotID,
		PodID:         ev.PodID,
		Role:          "user",
		EventType:     ev.EventType,
		Sender:        p.Sender,
		SenderPodID:   p.SenderPodID,
		SenderPodSlug: p.SenderPodSlug,
		ChainID:       ev.ChainID,
		HopCount:      ev.HopCount,
		Content:       p.Content,
		CreatedAt:     ev.CreatedAt,
	}
}

func (e *Engine) loadCheckpoint(ctx context.Context, bot model.Bot) *model.Checkpoint {
	if bot.ActiveCheckpointID == "" {
		return nil
	}
	cp, err := e.deps.Store.GetCheckpoint(ctx, bot.ActiveCheckpointID)
	if err != nil {
		return nil
	}
	return &cp
}

func (e *Engine) modelFor(bot model.Bot) string {
	if bot.Model != "" {
		return bot.Model
	}
	return "Qwen4-35B-A3B"
}

// visionModelFor returns the model to use when the prompt contains images
// (unit-test non-router fallback).
func (e *Engine) visionModelFor(bot model.Bot) string {
	if v := strings.TrimSpace(bot.VisionModel); v != "" {
		return v
	}
	return e.modelFor(bot)
}

func visionInChat(msgs []model.ChatMessage) bool {
	for _, m := range msgs {
		if len(m.ImageURLs) > 0 {
			return true
		}
	}
	return false
}

func (e *Engine) maxTokens() int {
	return config.DefaultLLMMaxTokens
}

// maxTruncationRetries caps automatic self-healing retries after a truncated
// tool-call JSON or an all-reasoning max_tokens stop.
const maxTruncationRetries = 2

// replyReserveTokens is the largest max_tokens a turn can request: the
// configured budget raised by every truncation retry. The compactor keeps this
// much of the window free so a retry near the top of the budget still fits.
func (e *Engine) replyReserveTokens() int {
	return e.replyReserveTokensFor(nil)
}

func (e *Engine) replyReserveTokensFor(target *model.LLMTarget) int {
	n := e.maxTokens()
	if target != nil && !target.IsEnvFallback && target.MaxTokens > 0 {
		n = target.MaxTokens
	}
	for i := 0; i < maxTruncationRetries; i++ {
		n = boostMaxTokensForTarget(n, target)
	}
	return n
}

// boostMaxTokens raises the per-turn token budget on truncation so the model has
// headroom to finish its reply (or a chunked write_file) without running out.
func boostMaxTokens(turnMaxTokens int) int {
	if turnMaxTokens < 16384 {
		return 16384
	}
	if turnMaxTokens < 32768 {
		return 32768
	}
	return turnMaxTokens
}

// boostMaxTokensForTarget boosts from the current turn budget while never
// exceeding the resolved model's explicitly configured max_tokens ceiling.
func boostMaxTokensForTarget(turnMaxTokens int, target *model.LLMTarget) int {
	next := boostMaxTokens(turnMaxTokens)
	if target != nil && target.MaxTokensCeiling > 0 && next > target.MaxTokensCeiling {
		return target.MaxTokensCeiling
	}
	return next
}

// isTruncatedToolCallErr reports whether an upstream error indicates the model
// output a tool call whose JSON arguments were cut off at the token limit.
func isTruncatedToolCallErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "failed to parse tool call arguments as json") {
		return true
	}
	if strings.Contains(s, "tool call") || strings.Contains(s, "tool_call") || strings.Contains(s, "parse_error") {
		return strings.Contains(s, "missing closing quote") ||
			strings.Contains(s, "unexpected end") ||
			strings.Contains(s, "unterminated") ||
			strings.Contains(s, "unexpected eof") ||
			strings.Contains(s, "end of input")
	}
	return false
}

// hasTruncatedLengthStop reports whether a `finish_reason=="length"` response
// carries an unusable output: either a tool call with empty/invalid JSON
// arguments, or nothing but reasoning content (all tokens burned in <think>).
func hasTruncatedLengthStop(resp model.ChatResponse) bool {
	if resp.FinishReason != "length" {
		return false
	}
	for _, tc := range resp.ToolCalls {
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" || !json.Valid([]byte(args)) {
			return true
		}
	}
	return strings.TrimSpace(resp.Content) == "" &&
		len(resp.ToolCalls) == 0 &&
		strings.TrimSpace(resp.ReasoningContent) != ""
}

func priorityForEventType(eventType string) model.Priority {
	switch eventType {
	case model.EventUserMessage:
		return model.PriorityUI
	case model.EventInterviewResponse:
		return model.PriorityUI
	case model.EventBotMessage, model.EventProcessExit:
		return model.PriorityPeerOrProc
	case model.EventWebhook, model.EventTimer, model.EventTaskEvent:
		return model.PriorityExternal
	default:
		return model.PriorityUI
	}
}

// BuiltinSystemPrompt deterministically assembles Ratchet's built-in system
// prompt (never the bot's editable SystemPrompt): core operating instructions,
// TTS voice cues, Pod Roster, allowed cross-pod targets, skills index, and
// pinned MEMORY.md (redacted while the Pod is locked). It is used both as the
// leading section of buildSystemPrefix and as the read-only preview shown above
// the editable system prompt in Bot Settings.
func (e *Engine) BuiltinSystemPrompt(ctx context.Context, pod model.Pod, bot model.Bot) (string, error) {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(coreOperatingInstructions))
	b.WriteString("\n")

	// Main-bot task delegation guidance: shown ONLY to real bots that actually
	// have start_task enabled so tasks (and bots with DisableAutoTasks) are
	// never told to delegate work they cannot start tasks for.
	if e.canStartTasks(bot) {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(mainBotTaskDelegationInstructions))
		b.WriteString("\n")
	}

	// Live spoken voice cues: teach the model the inline <voice> two-beat
	// pattern whenever TTS is configured on this bot.
	if e.ttsConfigured(bot) {
		if section := e.voiceSystemPromptSection(bot); section != "" {
			b.WriteString(section)
			b.WriteString("\n")
		}
	}

	// Pod Roster (same-pod siblings, sorted by name).
	b.WriteString("\n## Pod Roster (same Pod)\n")
	if e.isPodLocked(pod) {
		b.WriteString("(locked — unlock Pod to view roster)\n")
	} else {
		siblings, _ := e.deps.Store.ListBotsByPod(ctx, pod.ID)
		roster := make([]string, 0, len(siblings))
		for _, sib := range siblings {
			if sib.ID == bot.ID || sib.Archived {
				continue
			}
			desc := strings.TrimSpace(sib.Description)
			if desc == "" {
				desc = "(no description)"
			}
			roster = append(roster, fmt.Sprintf("- %s: %s", sib.Name, desc))
		}
		sort.Strings(roster)
		if len(roster) == 0 {
			b.WriteString("(none)\n")
		} else {
			for _, line := range roster {
				b.WriteString(line)
				b.WriteString("\n")
			}
		}
	}

	// Allowed Cross-Pod Targets (only when this pod is privileged-active).
	if e.deps.Store.IsPodPrivilegedActive(pod.ID) {
		targets := e.allowedCrossPodTargets(ctx, pod)
		b.WriteString("\n## Allowed Cross-Pod Targets\n")
		if len(targets) == 0 {
			b.WriteString("(none)\n")
		} else {
			for _, t := range targets {
				b.WriteString("- ")
				b.WriteString(t)
				b.WriteString("\n")
			}
		}
	}

	// Skills index (skipped while the Pod is locked so its resolution never
	// touches the active sandbox or cached plaintext).
	if e.deps.Skills != nil && !e.isPodLocked(pod) {
		// Skills live under the parent's workspace name for a task, not the
		// task's internal "<parent>--t<N>" slug.
		skillsBot := bot
		skillsBot.Name = e.WorkspaceBotName(ctx, bot)
		skills, _ := e.deps.Skills.ResolveForBot(ctx, pod, skillsBot)
		enabled := make([]model.SkillMeta, 0, len(skills))
		for _, sk := range skills {
			if sk.Enabled {
				enabled = append(enabled, sk)
			}
		}
		if idx := e.deps.Skills.FormatSkillsIndex(enabled); strings.TrimSpace(idx) != "" {
			b.WriteString("\n## Skills Index\n")
			b.WriteString(idx)
			if !strings.HasSuffix(idx, "\n") {
				b.WriteString("\n")
			}
		}
	}

	// Pinned MEMORY.md: redacted when locked, empty when no bot name is known,
	// else read from the active sandbox or the cached copy.
	workspaceName := e.WorkspaceBotName(ctx, bot)
	b.WriteString("\n## Pinned Memory (MEMORY.md)\n")
	switch {
	case e.isPodLocked(pod):
		b.WriteString("(locked — unlock Pod to view MEMORY.md)\n")
	case bot.ID == "" || strings.TrimSpace(workspaceName) == "":
		b.WriteString("(empty)\n")
	default:
		memPath := "/workspace/bots/" + workspaceName + "/MEMORY.md"
		// A task reads its parent's MEMORY.md; the cache write must target the
		// parent's ID too (tasks read cached memory via parent_bot_id), never the
		// task's own ID.
		memOwner := bot.ID
		if bot.IsTask() && bot.ParentBotID != "" {
			memOwner = bot.ParentBotID
		}
		if content, active, err := e.deps.Sandbox.ReadRawFileIfActive(ctx, pod, memPath); active && err == nil {
			_ = e.deps.Store.SaveCachedMemory(ctx, memOwner, content)
			b.WriteString(strings.TrimSpace(content))
			b.WriteString("\n")
		} else {
			cached, _ := e.deps.Store.GetCachedMemory(ctx, bot.ID)
			if strings.TrimSpace(cached) != "" {
				b.WriteString(strings.TrimSpace(cached))
				b.WriteString("\n")
			} else {
				b.WriteString("(empty)\n")
			}
		}
	}

	return b.String(), nil
}

// buildSystemPrefix assembles the static system prompt deterministically: the
// built-in Ratchet block first, then (when set) the bot's editable SystemPrompt
// as a trailing "Bot Custom Instructions" section.
func (e *Engine) buildSystemPrefix(ctx context.Context, pod model.Pod, bot model.Bot) (string, error) {
	withhold := bot.IsTask() && e.isTaskParentContextWithheld(ctx, pod, bot)
	return e.buildSystemPrefixWithWithhold(ctx, pod, bot, withhold)
}

func (e *Engine) buildSystemPrefixWithWithhold(ctx context.Context, pod model.Pod, bot model.Bot, withholdParentContext bool) (string, error) {
	builtin, err := e.BuiltinSystemPrompt(ctx, pod, bot)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(builtin)
	if bot.IsTask() {
		b.WriteString(e.taskSystemSection(ctx, bot, withholdParentContext))
	}
	if custom := strings.TrimSpace(bot.SystemPrompt); custom != "" {
		b.WriteString("\n## Bot Custom Instructions\n")
		b.WriteString(custom)
		b.WriteString("\n")
	}
	return b.String(), nil
}

func podOwnerID(pod model.Pod) string {
	if id := strings.TrimSpace(pod.OwnerUserID); id != "" {
		return id
	}
	return strings.TrimSpace(pod.CreatedBy)
}

// allowedCrossPodTargets lists <target_pod_slug>/<bot_name> for every bot in a
// pod owned by the same tenant that allows privileged messages from this pod.
func (e *Engine) allowedCrossPodTargets(ctx context.Context, pod model.Pod) []string {
	pods, _ := e.deps.Store.ListPods(ctx)
	bots, _ := e.deps.Store.ListAllBots(ctx)
	byPod := map[string][]model.Bot{}
	for _, b := range bots {
		byPod[b.PodID] = append(byPod[b.PodID], b)
	}

	srcOwner := podOwnerID(pod)
	var out []string
	for _, tp := range pods {
		if tp.ID == pod.ID || !tp.AllowPrivilegedMessages {
			continue
		}
		if srcOwner != "" && podOwnerID(tp) != "" && podOwnerID(tp) != srcOwner {
			continue
		}
		if len(tp.AllowedPrivilegedPods) > 0 && !containsString(tp.AllowedPrivilegedPods, pod.Slug) {
			continue
		}
		for _, tb := range byPod[tp.ID] {
			out = append(out, tp.Slug+"/"+tb.Name)
		}
	}
	sort.Strings(out)
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// formatEnvelope renders the Section 4.3 XML event envelope.
func formatEnvelope(eventType, podSlug, from, fromPodSlug, authority string, privileged bool, hop, maxHops int, interviewID, secretID, task string, at time.Time, content string) string {
	var b strings.Builder
	b.WriteString("<event")
	writeAttr(&b, "type", eventType)
	if podSlug != "" {
		writeAttr(&b, "pod", podSlug)
	}
	if from != "" {
		writeAttr(&b, "from", from)
	}
	if fromPodSlug != "" {
		writeAttr(&b, "from_pod", fromPodSlug)
	}
	if privileged {
		b.WriteString(` privileged="true"`)
	}
	if authority != "" {
		writeAttr(&b, "authority", authority)
	}
	if hop > 0 {
		writeAttr(&b, "hop", fmt.Sprintf("%d/%d", hop, maxHops))
	}
	if interviewID != "" {
		writeAttr(&b, "interview_id", interviewID)
	}
	if secretID != "" {
		writeAttr(&b, "secret_id", secretID)
	}
	if task != "" {
		writeAttr(&b, "task", task)
	}
	writeAttr(&b, "time", at.UTC().Format(time.RFC3339))
	b.WriteString(">")
	b.WriteString(escapeXMLText(content))
	b.WriteString("</event>")
	return b.String()
}

func writeAttr(b *strings.Builder, name, value string) {
	b.WriteString(" ")
	b.WriteString(name)
	b.WriteString(`="`)
	b.WriteString(escapeXMLAttr(value))
	b.WriteString(`"`)
}

func escapeXMLText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func escapeXMLAttr(s string) string {
	s = escapeXMLText(s)
	s = strings.ReplaceAll(s, `"`, "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// parseInboxPayload decodes a mailbox event payload, tolerating empty payloads.
func parseInboxPayload(raw json.RawMessage) inboxPayload {
	var p inboxPayload
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}

func payloadAlreadyAppended(ev *model.MailboxEvent) bool {
	return parseInboxPayload(ev.Payload).AlreadyAppended
}

// taskRequester identifies the peer bot (if any) whose message triggered the
// current turn, so child tasks started during the turn know who to relay back
// to and which chain to preserve.
type taskRequester struct {
	botID   string
	podID   string
	chainID string
	hop     int
	taskID  string
}

// turnEventContext tracks the triggering event's chain, hop count, and peer
// requester across coalesced and mid-turn mailbox arrivals on a main bot turn.
//
// Two distinct booleans keep "human-started" separate from "user-owned":
//   - hasUserInput: true ONLY when direct human input (isHumanUserEvent)
//     entered this turn. Approval gates (#161) rely on this strict boundary.
//   - userOwned: true when any user-owned event entered this turn — direct
//     human input (isHumanUserEvent) OR a user-requested task completion
//     (EventTaskEvent with empty RequesterBotID). Once userOwned is true, the
//     user wins symmetrically in mixed turns and peer events cannot take over
//     requester/chain/hop for the remainder of the turn.
//
// Accepted trade-off: if a user-owned event arrives mid-turn during a peer
// turn, the peer's requester and reply chain are dropped for that turn (recorded
// in clearedPeerChain so send_bot_message returns a legible user-owned-turn
// refusal rather than a generic permission error).
type turnEventContext struct {
	chainID          string
	hop              int
	requester        taskRequester
	hasUserInput     bool // direct human input (isHumanUserEvent) only
	userOwned        bool // human input OR user-requested task completion
	clearedPeerChain string
	wakeSource       model.BashApprovalWakeSource
	wakeInitialized  bool
	hasHumanWake     bool
	nonHumanTainted  bool
	budgetChanges    uint64 // Engine.budgetChanges as the turn began
}

// isHumanUserEvent reports whether eventType represents direct human user input
// (chat messages, interview answers, secret submissions), as opposed to
// peer-bot, child-task, or machine-originated wakeups (background process
// exits, monitors, timers, webhooks, restart notices, tool results).
func isHumanUserEvent(eventType string) bool {
	switch eventType {
	case model.EventUserMessage, model.EventInterviewResponse, model.EventSecretResponse:
		return true
	default:
		return false
	}
}

// applyTurnEvent updates state for an inbound event entering a main-bot turn.
// Direct human user input (isHumanUserEvent) sets both hasUserInput and
// userOwned, clears any active peer requester, and resets chainID/hop.
// User-requested task_event completions (empty RequesterBotID) set userOwned
// (NOT hasUserInput, because a task_event is child-task output rather than
// direct human input) and clear any active peer requester so user work wins
// symmetrically in both [userTask, peer] and [peer, userTask] orders.
// Machine-originated events (process_event, monitor_event, timer_event,
// webhook_event, system_notice, tool_result, etc.) never count as human input,
// never mark a turn userOwned, and never clear an active peer requester, chain,
// or hop count. Peer events update state only when userOwned is false,
// advancing hop monotonically along an unbroken chain for the same peer.
func (e *Engine) applyTurnEvent(ctx context.Context, pod model.Pod, bot model.Bot, ev *model.MailboxEvent, state *turnEventContext) {
	if ev == nil {
		return
	}
	if isHumanUserEvent(ev.EventType) {
		p := parseInboxPayload(ev.Payload)
		// Interview Skip, Secret Cancel, or a response to a prompt originated
		// in a non-human turn must never launder the turn into human-started or
		// reset hop count / peer requester / chain ID.
		if p.NonHumanResponse || p.OriginNonHuman {
			if !state.userOwned {
				if p.OriginRequester != nil && p.OriginRequester.BotID != "" {
					state.requester = taskRequester{
						botID:   p.OriginRequester.BotID,
						podID:   p.OriginRequester.PodID,
						chainID: p.OriginRequester.ChainID,
						hop:     p.OriginRequester.Hop,
						taskID:  p.OriginRequester.TaskID,
					}
				}
				if ev.ChainID != "" {
					state.chainID = ev.ChainID
				}
				if ev.HopCount > state.hop {
					state.hop = ev.HopCount
				}
			}
			return
		}
		if state.requester.botID != "" && state.chainID != "" {
			state.clearedPeerChain = state.chainID
		}
		state.hasUserInput = true
		state.userOwned = true
		state.requester = taskRequester{}
		state.chainID = ev.ChainID
		state.hop = ev.HopCount
		return
	}
	switch ev.EventType {
	case model.EventBotMessage:
		if state.userOwned {
			return
		}
		req := e.requesterFromEvent(ctx, pod, bot, ev)
		if req.botID == "" {
			// Mid-turn budget-pause continuation rows carry ApprovalRequester
			// (and OriginRequester) with empty Sender so peer relay provenance
			// survives pause/resume intact.
			p := parseInboxPayload(ev.Payload)
			ref := p.ApprovalRequester
			if ref == nil {
				ref = p.OriginRequester
			}
			if ref != nil && ref.BotID != "" {
				req = taskRequester{
					botID:   ref.BotID,
					podID:   ref.PodID,
					chainID: ref.ChainID,
					hop:     ref.Hop,
					taskID:  ref.TaskID,
				}
			}
		}
		if req.botID == "" {
			return
		}
		nextHop := ev.HopCount
		if state.requester.botID == req.botID && state.chainID == ev.ChainID && state.hop > nextHop {
			nextHop = state.hop
		}
		state.requester = req
		state.chainID = ev.ChainID
		state.hop = nextHop
	case model.EventTaskEvent:
		req := e.requesterFromEvent(ctx, pod, bot, ev)
		if req.botID == "" {
			p := parseInboxPayload(ev.Payload)
			ref := p.ApprovalRequester
			if ref == nil {
				ref = p.OriginRequester
			}
			if ref != nil && ref.BotID != "" {
				req = taskRequester{
					botID:   ref.BotID,
					podID:   ref.PodID,
					chainID: ref.ChainID,
					hop:     ref.Hop,
					taskID:  ref.TaskID,
				}
			}
		}
		if req.botID == "" {
			if state.requester.botID != "" && state.chainID != "" {
				state.clearedPeerChain = state.chainID
			}
			state.userOwned = true
			state.requester = taskRequester{}
			if !state.hasUserInput {
				state.chainID = ev.ChainID
				state.hop = ev.HopCount
			}
			return
		}
		if state.userOwned {
			return
		}
		nextHop := ev.HopCount
		if state.requester.botID == req.botID && state.chainID == ev.ChainID && state.hop > nextHop {
			nextHop = state.hop
		}
		state.requester = req
		state.chainID = ev.ChainID
		state.hop = nextHop
	case model.EventBashApprovalResponse:
		// Resuming after a bash approval decision/expiry preserves the original
		// turn's chain, hop count, and peer requester (unless direct human input
		// or a user-owned event already claimed this turn). An approval response
		// is never itself human input and never resets hop/chain/requester.
		if state.userOwned {
			return
		}
		p := parseInboxPayload(ev.Payload)
		if p.ApprovalRequester != nil && p.ApprovalRequester.BotID != "" {
			state.requester = taskRequester{
				botID:   p.ApprovalRequester.BotID,
				podID:   p.ApprovalRequester.PodID,
				chainID: p.ApprovalRequester.ChainID,
				hop:     p.ApprovalRequester.Hop,
				taskID:  p.ApprovalRequester.TaskID,
			}
		}
		if ev.ChainID != "" {
			state.chainID = ev.ChainID
		}
		if ev.HopCount > state.hop {
			state.hop = ev.HopCount
		}
	default:
		// Machine-originated events (EventProcessExit, EventMonitor,
		// EventTimer, EventWebhook, EventSystemNotice, EventToolResult, etc.)
		// never count as human user input, never mark a turn userOwned, and
		// never clear an active peer requester, chain, or hop count.
		// Synthetic mid-turn budget-pause continuations copied from a
		// coalesced [machineEvent, EventBotMessage] turn carry the peer
		// requester on ApprovalRequester / OriginRequester so relay provenance
		// survives pause/resume intact.
		if !state.userOwned {
			p := parseInboxPayload(ev.Payload)
			if p.AlreadyAppended && p.MessageSeq == 0 {
				ref := p.ApprovalRequester
				if ref == nil {
					ref = p.OriginRequester
				}
				if ref != nil && ref.BotID != "" {
					state.requester = taskRequester{
						botID:   ref.BotID,
						podID:   ref.PodID,
						chainID: ref.ChainID,
						hop:     ref.Hop,
						taskID:  ref.TaskID,
					}
					if ev.ChainID != "" {
						state.chainID = ev.ChainID
					}
					if ev.HopCount > state.hop {
						state.hop = ev.HopCount
					}
				}
			}
		}
	}
}

// toolCtx is the per-turn context handed to tool implementations.
type toolCtx struct {
	engine           *Engine
	ctx              context.Context
	pod              model.Pod
	bot              model.Bot
	chainID          string
	hop              int
	requester        taskRequester
	userOwned        bool
	clearedPeerChain string
	wakeSource       model.BashApprovalWakeSource
	toolCallID       string

	// assistantText is the current step's visible assistant content (resp.Content),
	// handed to complete_task for automatic deliverable capture when output is
	// omitted.
	assistantText string

	// interviewOut, when non-nil, holds the InterviewPrompt produced by a
	// toolAskQuestions call and signals runTurn to suspend for user input.
	interviewOut *model.InterviewPrompt

	// secretOut, when non-nil, holds the SecretPrompt produced by a
	// request_secret_file / request_secret_env call and signals runTurn to
	// suspend for user input.
	secretOut *model.SecretPrompt

	// alertOut, when non-nil, holds the UserAlert produced by a flag_alert call.
	// Unlike interviewOut/secretOut it does NOT suspend the turn.
	alertOut *model.UserAlert

	// approvalOut, when non-nil, holds the BashApprovalPrompt produced when
	// toolBash or toolMonitor is gated by the Pod's bash approval policy.
	approvalOut *model.BashApprovalPrompt

	// completeTask, set by complete_task, marks the turn terminal: no further
	// tool calls execute and no further LLM iteration runs. The turn's own
	// context is never cancelled by it (only a user Close cancels an active turn).
	completeTask bool
	// turnEvents are the IDs of the turn's mailbox events: complete_task ends them.
	turnEvents []string
	// savedResult is the tool's answer if the tool has put it in the log itself.
	savedResult model.Message

	// pendingMedia holds Pod media files referenced in the conversation that
	// should be synced into /workspace/uploads/ before sandbox tools run.
	pendingMedia []podMediaFile
	mediaSynced  *bool

	// viewedImages accumulates workspace images loaded via view_image this
	// turn, to be injected into the next LLM iteration's vision input.
	viewedImages []viewedWorkspaceImage
}
