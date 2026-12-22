package actor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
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

// actorPodServicesVerified is implemented by SandboxManager to apply a
// pre-verified podsvc.Config directly with zero second read from the Pod.
type actorPodServicesVerified interface {
	ReloadPodServicesWithConfig(ctx context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error)
	PodServiceActionWithConfig(ctx context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error)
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
			snap := e.snapshotPodServicesForApproval(tc.ctx, pod, action, name)
			promptJSON, gated, gerr := e.checkBashApprovalGate(tc, model.BashApprovalPayload{
				Tool:                  model.BashApprovalToolPodServices,
				Command:               snap.cardCommand,
				Cwd:                   "/workspace",
				ServiceAction:         action,
				ServiceName:           name,
				ServiceConfigSHA256:   snap.digest,
				ServiceConfigTOML:     snap.rawTOML,
				ServiceConfigReadable: snap.readable,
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

const maxPodServicesShownOnApprovalCard = 6

type podServicesApprovalSnapshot struct {
	cardCommand string
	digest      string
	rawTOML     string
	readable    bool
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func formatPodServiceCommand(s podsvc.Service) string {
	if s.Shell != "" {
		return s.Shell
	}
	if len(s.Argv) == 0 {
		return ""
	}
	parts := make([]string, len(s.Argv))
	for i, a := range s.Argv {
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\") {
			parts[i] = strconv.Quote(a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

func formatPodServiceEnv(s podsvc.Service) string {
	names := s.EnvNames()
	if len(names) == 0 {
		return ""
	}
	parts := make([]string, len(names))
	for i, k := range names {
		parts[i] = k + "=" + strconv.Quote(s.Env[k])
	}
	return strings.Join(parts, ", ")
}

// buildPodServicesSnapshotFromParsed builds the canonical approval preview
// (name, command, cwd, and env for every target service) and canonical SHA-256
// digest from already-parsed raw services.toml bytes.
func buildPodServicesSnapshotFromParsed(action, name string, raw []byte, cfg podsvc.Config) podServicesApprovalSnapshot {
	header := "pod_services " + action
	if name != "" {
		header += " " + name
	}

	var targets []podsvc.Service
	missingNamed := false
	if action == "reload" {
		targets = append(targets, cfg.Services...)
		sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	} else {
		if svc, ok := cfg.Service(name); ok {
			targets = append(targets, svc)
		} else {
			missingNamed = true
		}
	}

	type canonEnv struct {
		K string `json:"k"`
		V string `json:"v"`
	}
	type canonSvc struct {
		Name      string     `json:"name"`
		Shell     string     `json:"shell,omitempty"`
		Argv      []string   `json:"argv,omitempty"`
		Cwd       string     `json:"cwd"`
		Env       []canonEnv `json:"env,omitempty"`
		Restart   string     `json:"restart"`
		Autostart bool       `json:"autostart"`
	}
	canonList := make([]canonSvc, 0, len(targets))
	for _, s := range targets {
		envPairs := make([]canonEnv, 0, len(s.Env))
		for _, k := range s.EnvNames() {
			envPairs = append(envPairs, canonEnv{K: k, V: s.Env[k]})
		}
		canonList = append(canonList, canonSvc{
			Name:      s.Name,
			Shell:     s.Shell,
			Argv:      s.Argv,
			Cwd:       s.Cwd,
			Env:       envPairs,
			Restart:   s.Restart,
			Autostart: s.Autostart,
		})
	}
	digestInput, _ := json.Marshal(struct {
		State     string     `json:"state"`
		Action    string     `json:"action"`
		Name      string     `json:"name"`
		RawSHA256 string     `json:"raw_sha256"`
		Services  []canonSvc `json:"services"`
	}{
		State:     "readable",
		Action:    action,
		Name:      name,
		RawSHA256: sha256HexBytes(raw),
		Services:  canonList,
	})

	var b strings.Builder
	b.WriteString(header)
	switch {
	case missingNamed:
		fmt.Fprintf(&b, "\n(service %q not found in %s)", name, podsvc.ConfigPath)
	case len(targets) == 0:
		fmt.Fprintf(&b, "\n(no services declared in %s)", podsvc.ConfigPath)
	default:
		shown := len(targets)
		if shown > maxPodServicesShownOnApprovalCard {
			shown = maxPodServicesShownOnApprovalCard
		}
		for i := 0; i < shown; i++ {
			s := targets[i]
			cmd := formatPodServiceCommand(s)
			fmt.Fprintf(&b, "\n  [%s] %s", s.Name, cmd)
			if s.Cwd != "" && s.Cwd != "/workspace" {
				fmt.Fprintf(&b, " (cwd: %s)", s.Cwd)
			}
			if action == "reload" && !s.Autostart {
				b.WriteString(" (autostart off)")
			}
			if envStr := formatPodServiceEnv(s); envStr != "" {
				fmt.Fprintf(&b, "\n    env: %s", envStr)
			}
		}
		if len(targets) > shown {
			fmt.Fprintf(&b, "\n  ... and %d more", len(targets)-shown)
		}
	}

	return podServicesApprovalSnapshot{
		cardCommand: b.String(),
		digest:      sha256HexBytes(digestInput),
		rawTOML:     string(raw),
		readable:    true,
	}
}

// snapshotPodServicesForApproval reads and parses /workspace/etc/services.toml
// once to produce (a) a human-readable card command listing every target
// service's name, command, cwd, and env, and (b) a canonical SHA-256 digest
// and verified TOML snapshot so approval hands the verified config directly to
// the supervisor without a second file read.
func (e *Engine) snapshotPodServicesForApproval(ctx context.Context, pod model.Pod, action, name string) podServicesApprovalSnapshot {
	header := "pod_services " + action
	if name != "" {
		header += " " + name
	}

	unreadableDigest := func() string {
		b, _ := json.Marshal(struct {
			State  string `json:"state"`
			Action string `json:"action"`
			Name   string `json:"name"`
		}{State: "unreadable", Action: action, Name: name})
		return sha256HexBytes(b)
	}

	if e.deps.Sandbox == nil {
		return podServicesApprovalSnapshot{
			cardCommand: header + "\n(" + podsvc.ConfigPath + " could not be read at approval time — approving will refuse execution)",
			digest:      unreadableDigest(),
			readable:    false,
		}
	}
	raw, err := e.deps.Sandbox.ReadFileBytes(ctx, pod, podsvc.ConfigPath, podsvc.MaxFileBytes)
	if err != nil {
		return podServicesApprovalSnapshot{
			cardCommand: header + "\n(" + podsvc.ConfigPath + " could not be read at approval time — approving will refuse execution)",
			digest:      unreadableDigest(),
			readable:    false,
		}
	}
	cfg, perr := podsvc.ParseContext(ctx, raw)
	if perr != nil {
		return podServicesApprovalSnapshot{
			cardCommand: header + "\n(" + podsvc.ConfigPath + " could not be parsed at approval time — approving will refuse execution)",
			digest:      unreadableDigest(),
			readable:    false,
		}
	}
	return buildPodServicesSnapshotFromParsed(action, name, raw, cfg)
}
