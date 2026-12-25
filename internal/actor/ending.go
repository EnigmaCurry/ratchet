package actor

import (
	"context"
	"errors"
	"maps"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// EndBot stops all work of a bot that is about to be deleted or archived, and
// of its child tasks: it cancels their turns and aborts their monitors, and from
// then on no turn, compaction or monitor starts for them. The caller deletes or
// archives the bot, which drops its queued events, and then calls release, which
// ends the hold; if that failed, events queued meanwhile wake the bot again.
//
// StopBot is not enough for this. It cancels only a turn that has registered its
// cancel function, so a turn just claimed, or an event queued while the bot was
// busy, would start one after it.
func (e *Engine) EndBot(botID string) (release func()) {
	releases := []func(){e.holdBot(botID, true)}
	ids := []string{botID}
	// Listed after the bot itself is held, so that it starts no further task.
	if tasks, err := e.deps.Store.ListTasksByParent(context.Background(), botID); err == nil {
		for _, t := range tasks {
			releases = append(releases, e.holdBot(t.ID, true))
			ids = append(ids, t.ID)
		}
	}
	e.abortBotMonitors(ids)
	for _, id := range ids {
		e.clearBudgetPauseRuntimeState(id)
	}
	return func() {
		for _, r := range releases {
			r()
		}
	}
}

// isEnding reports whether EndBot holds botID.
func (e *Engine) isEnding(botID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ending[botID]
}

// holdBot keeps botID from starting a turn until release is called, and cancels
// the one it has. The hold outlasts release until the bot's running loop, if
// any, has ended: that loop may have claimed an event before the hold.
//
// With ending set (EndBot, not a closing task), a turn that this cuts short puts its
// events back in the queue: an archive drops and counts them, and if the archive or
// delete fails they wake the bot again.
func (e *Engine) holdBot(botID string, ending bool) (release func()) {
	e.mu.Lock()
	e.holds[botID]++
	if ending {
		e.ending[botID] = true
	}
	if cancel := e.compactCancels[botID]; cancel != nil {
		cancel()
	}
	if cancel := e.cancels[botID]; cancel != nil {
		cancel()
	}
	e.mu.Unlock()
	e.StopBot(botID) // live state of the cancelled turn

	return func() {
		e.mu.Lock()
		e.holds[botID]--
		if e.holds[botID] > 0 || e.running[botID] {
			e.mu.Unlock()
			return
		}
		delete(e.holds, botID)
		delete(e.ending, botID)
		cut := e.cutLoops[botID]
		delete(e.cutLoops, botID)
		e.mu.Unlock()
		e.wakeQueued(context.Background(), botID, cut)
	}
}

// isHeldLocked reports whether a hold keeps botID from working. A released hold
// (count 0) still counts until the loop that was running has ended. Call it with
// e.mu held.
func (e *Engine) isHeldLocked(botID string) bool {
	_, held := e.holds[botID]
	return held
}

func (e *Engine) isHeld(botID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isHeldLocked(botID)
}

// clearRunningLocked marks botID's loop (or recovery or compaction) as ended,
// and with it a hold already released. Call it with e.mu held. The state that the loop
// leaves is written after that, without e.mu and with setStateAt and the place returned
// here: so it does not replace one of the next loop.
func (e *Engine) clearRunningLocked(botID string) stateSeq {
	seq := e.nextStateSeq()
	delete(e.running, botID)
	cut := e.ending[botID]
	if n, held := e.holds[botID]; !held || n > 0 {
		if held && cut {
			e.cutLoops[botID] = true
		}
		return seq
	}
	delete(e.holds, botID)
	delete(e.ending, botID)
	// The bot may be in use again (unarchived, reopened, or its delete failed).
	if e.wg.TryAdd() {
		go func() {
			defer e.wg.Done()
			e.wakeQueued(context.Background(), botID, cut)
		}()
	}
	return seq
}

// wakeIfPending wakes botID if it has queued events and may still run turns. If that
// cannot be read, the next sweep tries again.
func (e *Engine) wakeIfPending(botID string) {
	e.wakeQueued(context.Background(), botID, false)
}

// wakeQueued is wakeIfPending with a context. With cut, which is for a loop that EndBot
// has ended, it also wakes a task that is closed: a message that came during the step that
// closed it is answered by that loop, so also by the next one.
func (e *Engine) wakeQueued(ctx context.Context, botID string, cut bool) {
	ctx, cancel := context.WithTimeout(ctx, model.StoreWriteTimeout)
	defer cancel()
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err == nil && bot.Archived || errors.Is(err, model.ErrNotFound) { // its events are dropped
		e.mu.Lock()
		maps.DeleteFunc(e.failedEvents, func(_, b string) bool { return b == botID })
		e.mu.Unlock()
	}
	if errors.Is(err, model.ErrNotFound) { // deleted: this is called at the end of its hold
		e.forgetBotState(botID)
		return
	} else if err != nil {
		e.retryLater(botID)
		return
	}
	if bot.Archived || (bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed && !cut) {
		return
	}
	if pending, err := e.deps.Store.ListBotsWithPendingMailbox(ctx); err != nil {
		e.retryLater(botID)
	} else if containsString(pending, botID) {
		e.wake(botID)
	}
}

// endLoopIfEnded ends botID's loop, leaving its events queued, if the bot is
// held or archived.
func (e *Engine) endLoopIfEnded(ctx context.Context, botID string) bool {
	e.mu.Lock()
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if !e.isHeldLocked(botID) && (err != nil || !bot.Archived) {
		e.mu.Unlock()
		return false
	}
	seq := e.clearRunningLocked(botID)
	e.mu.Unlock()
	if err == nil {
		next := model.BotStateSleeping
		if bot.State == model.BotStateWaitingInput {
			next = model.BotStateWaitingInput
		} else if bot.State == model.BotStatePausedBudget {
			next = model.BotStatePausedBudget
		}
		e.setStateAt(ctx, seq, bot.PodID, botID, next, "")
	}
	return true
}

// startMonitor starts a monitor for a turn, unless the bot is being ended: its
// monitors may have been aborted while this one was starting.
func (e *Engine) startMonitor(ctx context.Context, ms actorMonitorSandbox, req model.MonitorRequest) (model.MonitorInfo, error) {
	info, err := ms.StartMonitor(ctx, req)
	if err != nil {
		return info, err
	}
	if e.isHeld(req.BotID) {
		_, _ = ms.StopMonitor(context.WithoutCancel(ctx), req.Pod, info.MonitorID)
		return model.MonitorInfo{}, model.ErrBotEnding
	}
	return info, nil
}
