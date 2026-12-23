package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// actorMonitorSandbox is the slice of SandboxManager the monitor tools need.
// *sandbox.SandboxManager implements it; e.deps.Sandbox is type-asserted to it
// whenever the monitor tools are available (parent bots and child tasks alike).
type actorMonitorSandbox interface {
	StartMonitor(ctx context.Context, req model.MonitorRequest) (model.MonitorInfo, error)
	StopMonitor(ctx context.Context, pod model.Pod, monitorID string) (bool, error)
	ListMonitors(ctx context.Context, pod model.Pod, botID string) ([]model.MonitorInfo, error)
	SetMonitorCallback(cb func(model.MonitorNotice))
}

// podMonitorAborter is the optional SandboxManager seam for aborting a bot's
// active monitors (bot deletion, history reset).
type podMonitorAborter interface {
	AbortPodMonitors(pod model.Pod, botID string)
}

const monitorRunningNote = `Monitor is running in the background. Do NOT poll in a loop — end your turn now (or do independent work) and you will be woken automatically via <event type="monitor_event"> whenever stdout is emitted or the monitor exits.`

// toolMonitor starts a background streaming shell monitor.
func (e *Engine) toolMonitor(tc *toolCtx, args map[string]any) (string, error) {
	ms, ok := e.deps.Sandbox.(actorMonitorSandbox)
	if !ok {
		return "", fmt.Errorf("monitor is not available in this Pod")
	}
	command := strings.TrimSpace(strArg(args, "command"))
	if command == "" {
		return "", fmt.Errorf("command is required")
	}
	description := strings.TrimSpace(strArg(args, "description"))
	if description == "" {
		return "", fmt.Errorf("description is required")
	}
	cwd := resolveToolCwd(strArg(args, "cwd"), tc.bot.DefaultCwd)
	timeoutSeconds := intArg(args, "timeout_seconds", 600)
	persistent := boolArg(args, "persistent", false)

	if promptJSON, gated, err := e.checkBashApprovalGate(tc, model.BashApprovalPayload{
		Tool:           model.BashApprovalToolMonitor,
		Command:        command,
		Cwd:            cwd,
		Background:     true,
		Description:    description,
		TimeoutSeconds: timeoutSeconds,
		Persistent:     persistent,
	}); err != nil {
		return "", err
	} else if gated {
		return promptJSON, nil
	}

	info, err := e.startMonitor(tc.ctx, ms, model.MonitorRequest{
		Pod:            tc.pod,
		BotID:          tc.bot.ID,
		BotEnv:         tc.bot.Env,
		Command:        command,
		Description:    description,
		Cwd:            cwd,
		TimeoutSeconds: timeoutSeconds,
		Persistent:     persistent,
	})
	if err != nil {
		return "", err
	}
	res, _ := json.Marshal(map[string]any{
		"monitor_id":      info.MonitorID,
		"status":          "running",
		"description":     info.Description,
		"persistent":      info.Persistent,
		"timeout_seconds": info.TimeoutSeconds,
		"note":            monitorRunningNote,
	})
	return string(res), nil
}

// toolMonitorStop stops a running monitor owned by this Pod.
func (e *Engine) toolMonitorStop(tc *toolCtx, args map[string]any) (string, error) {
	ms, ok := e.deps.Sandbox.(actorMonitorSandbox)
	if !ok {
		return "", fmt.Errorf("monitor_stop is not available in this Pod")
	}
	monitorID := strings.TrimSpace(strArg(args, "monitor_id"))
	if monitorID == "" {
		return "", fmt.Errorf("monitor_id is required")
	}
	stopped, err := ms.StopMonitor(tc.ctx, tc.pod, monitorID)
	if err != nil {
		return "", err
	}
	res, _ := json.Marshal(map[string]any{"monitor_id": monitorID, "stopped": stopped})
	return string(res), nil
}

// toolMonitorList lists this bot's active monitors (or every monitor in the Pod
// when all_pod_bots is true).
func (e *Engine) toolMonitorList(tc *toolCtx, args map[string]any) (string, error) {
	ms, ok := e.deps.Sandbox.(actorMonitorSandbox)
	if !ok {
		return "", fmt.Errorf("monitor_list is not available in this Pod")
	}
	botID := ""
	if !boolArg(args, "all_pod_bots", false) {
		botID = tc.bot.ID
	}
	infos, err := ms.ListMonitors(tc.ctx, tc.pod, botID)
	if err != nil {
		return "", err
	}
	res, _ := json.Marshal(map[string]any{"monitors": infos})
	return string(res), nil
}
