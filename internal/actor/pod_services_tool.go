package actor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// actorPodServices is the slice of SandboxManager the pod_services tool needs.
type actorPodServices interface {
	PodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error)
	ReloadPodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error)
	PodServiceAction(ctx context.Context, pod model.Pod, name, action string) (podsvc.Status, error)
	PodServiceLogs(ctx context.Context, pod model.Pod, name string, lines int) (string, error)
}

func podServicesToolDef() model.ToolDefinition {
	return toolDef("pod_services", "Inspect and control this Pod's services: long-running commands declared in /workspace/etc/services.toml that Ratchet starts when the Pod's container boots and restarts by policy. Edit the file with write_file/edit_file, then call action=reload.", objSchema(map[string]any{
		"action":     strEnumProp("status (never boots the Pod), reload (re-read the file and apply it), start, stop, restart, or logs.", []string{"status", "reload", "start", "stop", "restart", "logs"}),
		"name":       strProp("Service name (for start/stop/restart/logs)."),
		"tail_lines": intProp("Log lines to return for logs (default 100, max 1000)."),
	}, "action"))
}

const podServicesFormatHint = `No services file yet. Example /workspace/etc/services.toml:

[[service]]
name = "web"                      # [a-z0-9][a-z0-9_-]{0,31}
command = "python3 -m http.server 8000"   # or ["argv", "list"]
cwd = "/workspace/projects/site"  # inside /workspace (default /workspace)
port = 8000                       # optional loopback port it listens on
restart = "on-failure"            # no | on-failure | always
autostart = true                  # start when the Pod boots
env = { PYTHONUNBUFFERED = "1" }

[[view]]
name = "site"
service = "web"                   # or port = 8000
path = "/"
mode = "iframe"                   # iframe | chrome

Then call pod_services action=reload.`

func (e *Engine) toolPodServices(tc *toolCtx, args map[string]any) (string, error) {
	mgr, ok := e.deps.Sandbox.(actorPodServices)
	if !ok {
		return "", errors.New("pod services are not supported by this sandbox")
	}
	action := strArg(args, "action")
	name := strings.TrimSpace(strArg(args, "name"))

	// In mode "all", gate pod_services actions that start/reload/restart service
	// commands declared in /workspace/etc/services.toml using the same approval
	// machinery as bash/monitor (prevents write_file(services.toml)+pod_services
	// from executing commands without approval in mode "all").
	if action == "reload" || action == "start" || action == "restart" {
		if (action == "start" || action == "restart") && name == "" {
			return "", fmt.Errorf("name is required for %s", action)
		}
		pod := tc.pod
		if e.deps.Store != nil {
			if fresh, ferr := e.deps.Store.GetPod(tc.ctx, tc.pod.ID); ferr == nil {
				pod = fresh
			}
		}
		if pod.BashApprovalPolicy != nil && pod.BashApprovalPolicy.EffectiveMode() == model.BashApprovalModeAll {
			cmdDesc := "pod_services " + action
			if name != "" {
				cmdDesc += " " + name
			}
			promptJSON, gated, gerr := e.checkBashApprovalGate(tc, model.BashApprovalPayload{
				Tool:          model.BashApprovalToolPodServices,
				Command:       cmdDesc,
				Cwd:           "/workspace",
				ServiceAction: action,
				ServiceName:   name,
			})
			if gerr != nil {
				return "", gerr
			}
			if gated {
				return promptJSON, nil
			}
		}
	}

	var (
		st  podsvc.Status
		err error
	)
	switch action {
	case "status":
		st, err = mgr.PodServices(tc.ctx, tc.pod)
	case "reload":
		st, err = mgr.ReloadPodServices(tc.ctx, tc.pod)
	case "start", "stop", "restart":
		if name == "" {
			return "", fmt.Errorf("name is required for %s", action)
		}
		st, err = mgr.PodServiceAction(tc.ctx, tc.pod, name, action)
	case "logs":
		if name == "" {
			return "", errors.New("name is required for logs")
		}
		out, lerr := mgr.PodServiceLogs(tc.ctx, tc.pod, name, intArg(args, "tail_lines", 100))
		if lerr != nil {
			return "", lerr
		}
		if out == "" {
			out = "(log is empty: " + podsvc.LogPathFor(name) + ")"
		}
		inline, blobID, _ := e.spill(tc.pod.ID, out)
		if blobID != "" {
			return inline + fmt.Sprintf("\n(output spilled to blob /data/blobs/%s/%s)", tc.pod.ID, blobID), nil
		}
		return inline, nil
	default:
		return "", fmt.Errorf("unknown action %q (status, reload, start, stop, restart, logs)", action)
	}
	text := formatPodServices(st)
	if err != nil {
		if st.PodID == "" {
			return "", err
		}
		return "", fmt.Errorf("%v\n\n%s", err, text)
	}
	return text, nil
}

func formatPodServices(st podsvc.Status) string {
	var b strings.Builder
	if st.Locked {
		return "Pod is locked: services are stopped until it is unlocked."
	}
	switch {
	case !st.ConfigKnown:
		fmt.Fprintf(&b, "%s: not read yet (the Pod is asleep; reload or start boots it)\n", st.ConfigPath)
	case !st.ConfigFound:
		b.WriteString(podServicesFormatHint)
		return b.String()
	case st.ConfigError != "":
		fmt.Fprintf(&b, "%s has errors (nothing new was started from it):\n  %s\n", st.ConfigPath, st.ConfigError)
	default:
		fmt.Fprintf(&b, "%s: %d service(s), %d view(s)\n", st.ConfigPath, len(st.Services), len(st.Views))
	}
	if !st.ContainerRunning {
		b.WriteString("Pod container is asleep: every service is stopped.\n")
	}
	for _, s := range st.Services {
		fmt.Fprintf(&b, "- %s: %s", s.Name, s.State)
		if s.PID > 0 {
			fmt.Fprintf(&b, " pid %d", s.PID)
		}
		if s.Port > 0 {
			fmt.Fprintf(&b, " port %d", s.Port)
		}
		if s.LastExitCode != nil {
			fmt.Fprintf(&b, " last exit %d", *s.LastExitCode)
		}
		if s.Restarts > 0 {
			fmt.Fprintf(&b, " restarts %d", s.Restarts)
		}
		if !s.Autostart && !s.Orphan {
			b.WriteString(" (autostart off)")
		}
		if s.Orphan {
			b.WriteString(" (no longer declared; reload stops it)")
		}
		if s.Message != "" {
			fmt.Fprintf(&b, " — %s", s.Message)
		}
		fmt.Fprintf(&b, " [log %s]\n", s.LogPath)
	}
	for _, v := range st.Views {
		fmt.Fprintf(&b, "view %s: port %d %s (%s)", v.Name, v.Port, v.Path, v.Mode)
		if v.Title != "" {
			fmt.Fprintf(&b, " %q", v.Title)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
