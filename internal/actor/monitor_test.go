package actor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestMonitorTools exercises the monitor, monitor_list and monitor_stop tool
// handlers through the actor dispatch path.
func TestMonitorTools(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-mon", "mon")
	bot := env.addBot("bot-mon", pod.ID, "monbot")

	e := env.engine
	tc := &toolCtx{engine: e, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}

	// monitor
	out, err := e.dispatchTool(tc, "monitor", map[string]any{
		"command":     "until curl -sf http://localhost:3000 >/dev/null; do sleep 5; done; echo ready",
		"description": "Wait for droplet SSH",
		"persistent":  true,
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	var started struct {
		MonitorID  string `json:"monitor_id"`
		Status     string `json:"status"`
		Persistent bool   `json:"persistent"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("parse monitor result %q: %v", out, err)
	}
	if started.MonitorID != "m1" || started.Status != "running" || !started.Persistent {
		t.Fatalf("monitor result = %s", out)
	}
	if !strings.Contains(out, "Do NOT poll in a loop") {
		t.Fatalf("monitor note missing anti-polling guidance: %s", out)
	}

	// monitor_list (this bot only) shows m1.
	out, err = e.dispatchTool(tc, "monitor_list", map[string]any{})
	if err != nil {
		t.Fatalf("monitor_list: %v", err)
	}
	if !strings.Contains(out, `"monitor_id":"m1"`) {
		t.Fatalf("monitor_list should list m1: %s", out)
	}

	// monitor_stop
	out, err = e.dispatchTool(tc, "monitor_stop", map[string]any{"monitor_id": "m1"})
	if err != nil {
		t.Fatalf("monitor_stop: %v", err)
	}
	if !strings.Contains(out, `"stopped":true`) {
		t.Fatalf("monitor_stop = %s", out)
	}

	// After the stop, this bot has no monitors.
	out, err = e.dispatchTool(tc, "monitor_list", map[string]any{})
	if err != nil {
		t.Fatalf("monitor_list after stop: %v", err)
	}
	if strings.Contains(out, `"monitor_id":"m1"`) {
		t.Fatalf("monitor_list after stop still lists m1: %s", out)
	}
}

// TestMonitorNoticeWakeupAndAbort wires the monitor callback (done by
// Engine.Start), starts a monitor, fires an stdout notice, verifies a
// monitor_event message is delivered, then verifies ResetBotHistoryState aborts
// the bot's active monitors.
func TestMonitorNoticeWakeupAndAbort(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-mon2", "mon2")
	bot := env.addBot("bot-mon2", pod.ID, "monbot2")

	e := env.engine
	tc := &toolCtx{engine: e, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}

	out, err := e.dispatchTool(tc, "monitor", map[string]any{
		"command":     "until ready; do sleep 5; done; echo ready",
		"description": "Wait for droplet SSH",
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	var started struct {
		MonitorID string `json:"monitor_id"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("parse monitor result %q: %v", out, err)
	}

	// The callback must have been wired by Engine.Start.
	env.sandbox.mu.Lock()
	cb := env.sandbox.monitorCB
	env.sandbox.mu.Unlock()
	if cb == nil {
		t.Fatal("monitor callback not wired by Engine.Start")
	}

	cb(model.MonitorNotice{
		MonitorID:   started.MonitorID,
		PodID:       pod.ID,
		PodSlug:     pod.Slug,
		BotID:       bot.ID,
		Description: "Wait for droplet SSH",
		Command:     "until ready; do sleep 5; done; echo ready",
		Output:      "ready\n",
	})

	msgs, _ := env.store.ListMessages(context.Background(), bot.ID, 0, 0)
	var found bool
	for _, m := range msgs {
		if m.EventType == model.EventMonitor &&
			strings.Contains(m.Content, `type="monitor_event"`) &&
			strings.Contains(m.Content, `from="monitor:`+started.MonitorID+`"`) &&
			strings.Contains(m.Content, "Monitor "+started.MonitorID+" (Wait for droplet SSH):") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("no monitor_event message delivered; got %d messages", len(msgs))
	}

	// ResetBotHistoryState aborts the bot's active monitors.
	e.ResetBotHistoryState([]string{bot.ID})

	env.sandbox.mu.Lock()
	defer env.sandbox.mu.Unlock()
	var aborted bool
	for _, c := range env.sandbox.abortedCalls {
		if c.podID == pod.ID && c.botID == bot.ID {
			aborted = true
		}
	}
	if !aborted {
		t.Fatal("ResetBotHistoryState did not abort the bot's monitors")
	}
	if len(env.sandbox.monitors) != 0 {
		t.Fatalf("monitors still active after ResetBotHistoryState: %d", len(env.sandbox.monitors))
	}
}
