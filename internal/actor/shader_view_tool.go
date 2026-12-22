package actor

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/shader"
)

// shader_view: a live view of a bot's shader for the Pod's owner, at the
// owner's graphics card. The tool writes Ratchet's viewer page and server
// (internal/shader/live) into the Pod, declares them as a Pod service with one
// [[view]] per shader in a block of the services file that Ratchet manages,
// reloads the services and names the view, which the owner opens as a Webview
// tile (iframe mode, through the preview proxy on the preview domain).

const (
	// shaderViewService is the managed service's name.
	shaderViewService = "ratchet-shader-view"
	// shaderViewDir holds the viewer's files in the Pod (rewritten each call).
	shaderViewDir = "/workspace/var/lib/ratchet-shader-view"
	// shaderViewBasePort is the first loopback port tried for the server.
	shaderViewBasePort = 47615
	// shaderViewIdleExit is how long the server waits with no request
	// before it exits, so a forgotten view does not keep the Pod awake.
	shaderViewIdleExit = 600

	shaderViewBegin = "# >>> ratchet shader_view: managed by Ratchet's shader_view tool; edits between these lines are replaced the next time it runs"
	shaderViewEnd   = "# <<< ratchet shader_view"
)

func shaderViewToolDef() model.ToolDefinition {
	return toolDef("shader_view", "Show the user a live, animated view of a "+shaderConventionHint+", drawn on their own graphics card in a Webview tile and reloaded within a second whenever you save the file (pointer drags feed iMouse; the user can pause). Declares (or updates) the view in a Ratchet-managed block of /workspace/etc/services.toml, leaving the rest of the file alone, and starts its service; returns the view's name. Only the Pod's owner can open Pod views, and you cannot see this view yourself: use shader_screenshot or shader_filmstrip to look at frames. remove=true takes the view away.", objSchema(map[string]any{
		"path":   strProp("Path to the shader file in /workspace (absolute, or relative to default_cwd)."),
		"name":   strProp("View name ([a-z0-9][a-z0-9_-]{0,31}); default shader-<file name>. Calling again with the same name points that view at path."),
		"remove": boolProp("Remove the view named name (or derived from path) instead of showing it (default false)."),
	}))
}

// defaultShaderViewName is "shader-" and the file's stem, as a view name.
func defaultShaderViewName(p string) string {
	stem := strings.TrimSuffix(path.Base(p), path.Ext(p))
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(stem) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "shader"
	}
	s = "shader-" + s
	if len(s) > podsvc.MaxNameLen {
		s = strings.TrimRight(s[:podsvc.MaxNameLen], "-")
	}
	return s
}

// shaderViewPath is the view's path: the viewer, told which file to draw.
func shaderViewPath(src string) string {
	return "/?src=" + url.QueryEscape(src)
}

// shaderViewEdit says what editShaderViewBlock did.
type shaderViewEdit struct {
	Port    int      // the server's loopback port
	Changed bool     // the file's bytes changed
	Views   []string // the managed views after the edit, sorted
}

type managedShaderView struct {
	Name, Src string
}

// splitShaderViewBlock finds the managed block: the text before it, the block
// (marker lines included) and the text after it.
func splitShaderViewBlock(data string) (before, block, after string, found bool, err error) {
	lines := strings.SplitAfter(data, "\n")
	begin, end := -1, -1
	for i, l := range lines {
		t := strings.TrimRight(l, "\r\n")
		switch {
		case strings.HasPrefix(t, "# >>> ratchet shader_view"):
			if begin >= 0 {
				return "", "", "", false, errors.New("the services file has two shader_view blocks (\"# >>> ratchet shader_view\" lines): remove one by hand")
			}
			begin = i
		case strings.HasPrefix(t, shaderViewEnd):
			if begin < 0 || end >= 0 {
				return "", "", "", false, errors.New("the services file has a \"# <<< ratchet shader_view\" line without its \"# >>>\" line: fix the block by hand")
			}
			end = i
		}
	}
	if begin < 0 {
		return data, "", "", false, nil
	}
	if end < 0 {
		return "", "", "", false, errors.New("the services file's shader_view block has no \"# <<< ratchet shader_view\" line: fix the block by hand")
	}
	return strings.Join(lines[:begin], ""), strings.Join(lines[begin:end+1], ""), strings.Join(lines[end+1:], ""), true, nil
}

// hasControlOrInvisible reports control characters, format characters
// (bidi overrides, zero-width marks) and U+2028/U+2029: none belongs in a
// shader file's path, and the viewer refuses a path with them.
func hasControlOrInvisible(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func renderShaderViewBlock(port int, views []managedShaderView) string {
	var b strings.Builder
	b.WriteString(shaderViewBegin + "\n")
	b.WriteString("# The live Shader view: Ratchet's viewer page and server, and one view per shader.\n")
	b.WriteString("[[service]]\n")
	fmt.Fprintf(&b, "name = %s\n", tomlString(shaderViewService))
	fmt.Fprintf(&b, "command = [\"python3\", %s, \"--port\", \"%d\", \"--idle-exit\", \"%d\"]\n", tomlString(shaderViewDir+"/server.py"), port, shaderViewIdleExit)
	fmt.Fprintf(&b, "cwd = %s\n", tomlString(shaderViewDir))
	fmt.Fprintf(&b, "port = %d\n", port)
	b.WriteString("restart = \"on-failure\"\n")
	b.WriteString("autostart = false\n")
	for _, v := range views {
		b.WriteString("\n[[view]]\n")
		fmt.Fprintf(&b, "name = %s\n", tomlString(v.Name))
		fmt.Fprintf(&b, "service = %s\n", tomlString(shaderViewService))
		fmt.Fprintf(&b, "path = %s\n", tomlString(shaderViewPath(v.Src)))
		b.WriteString("mode = \"iframe\"\n")
		// A title may not hold control or invisible characters (podsvc).
		title := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
				return -1
			}
			return r
		}, "Shader: "+path.Base(v.Src))
		if r := []rune(title); len(r) > podsvc.MaxTitleLen {
			title = string(r[:podsvc.MaxTitleLen])
		}
		fmt.Fprintf(&b, "title = %s\n", tomlString(title))
	}
	b.WriteString(shaderViewEnd + "\n")
	return b.String()
}

// parseServices parses a services file (or part of one) for the tool.
func parseServices(data string, what string) (podsvc.Config, error) {
	cfg, err := podsvc.Parse([]byte(data))
	if err == nil {
		return cfg, nil
	}
	var pe *podsvc.ParseError
	if errors.As(err, &pe) {
		return cfg, fmt.Errorf("%s has errors, so shader_view left it alone; fix them first (then call pod_services action=reload):\n  %s", what, strings.Join(pe.Problems, "\n  "))
	}
	return cfg, fmt.Errorf("could not read %s: %w (try again)", what, err)
}

// userViewsOfManagedService names the views in `user` (the services file
// without the managed block) that use the managed service, when that is the
// only reason the text does not parse on its own.
func userViewsOfManagedService(user string) []string {
	stub := fmt.Sprintf("\n[[service]]\nname = %s\ncommand = \"true\"\nport = 1\n", tomlString(shaderViewService))
	text := user
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	cfg, err := podsvc.Parse([]byte(text + stub))
	if err != nil {
		return nil
	}
	var names []string
	for _, v := range cfg.Views {
		if v.Service == shaderViewService {
			names = append(names, v.Name)
		}
	}
	return names
}

// editShaderViewBlock adds, updates or (remove) drops the view `name` showing
// `src` in the managed block of a services file, and returns the new file.
// Everything outside the block is kept byte for byte; the user's own services
// and views must not use the managed service's name or this view's name.
func editShaderViewBlock(old []byte, name, src string, remove bool) ([]byte, shaderViewEdit, error) {
	var ed shaderViewEdit
	data := string(old)
	before, block, after, found, err := splitShaderViewBlock(data)
	if err != nil {
		return nil, ed, err
	}
	user, err := parseServices(before+after, podsvc.ConfigPath)
	if err != nil {
		if names := userViewsOfManagedService(before + after); len(names) > 0 {
			return nil, ed, fmt.Errorf("%s has a view of its own outside the shader_view block (%s) that uses the service %q, which shader_view manages and may remove; point that view at a port or a service of your own (or call shader_view for it), then try again", podsvc.ConfigPath, strings.Join(names, ", "), shaderViewService)
		}
		return nil, ed, err
	}
	if _, clash := user.Service(shaderViewService); clash {
		return nil, ed, fmt.Errorf("%s already declares a service named %q outside the shader_view block; rename or remove it", podsvc.ConfigPath, shaderViewService)
	}
	used := map[int]bool{}
	for _, s := range user.Services {
		if s.Port > 0 {
			used[s.Port] = true
		}
	}
	for _, v := range user.Views {
		used[v.Port] = true
		if v.Name == name {
			return nil, ed, fmt.Errorf("%s already has a view named %q of its own; give shader_view another name", podsvc.ConfigPath, name)
		}
	}

	var views []managedShaderView
	if found {
		mine, err := parseServices(block, "the shader_view block of "+podsvc.ConfigPath)
		if err != nil {
			return nil, ed, err
		}
		if s, ok := mine.Service(shaderViewService); ok && !used[s.Port] {
			ed.Port = s.Port
		}
		for _, v := range mine.Views {
			if v.Service != shaderViewService {
				continue
			}
			u, err := url.Parse(v.Path)
			if err != nil {
				continue
			}
			if s := u.Query().Get("src"); s != "" {
				views = append(views, managedShaderView{Name: v.Name, Src: s})
			}
		}
	}
	kept := views[:0]
	for _, v := range views {
		if v.Name != name {
			kept = append(kept, v)
		}
	}
	if !remove {
		kept = append(kept, managedShaderView{Name: name, Src: src})
	}
	views = kept
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	if ed.Port == 0 {
		for p := shaderViewBasePort; p < 65536; p++ {
			if !used[p] {
				ed.Port = p
				break
			}
		}
	}

	newBlock := ""
	if len(views) > 0 {
		newBlock = renderShaderViewBlock(ed.Port, views)
	}
	var out string
	switch {
	case found:
		if newBlock == "" && after == "" && strings.HasSuffix(before, "\n\n") {
			before = before[:len(before)-1] // the blank line put before the block
		}
		out = before + newBlock + after
	case newBlock == "":
		out = data
	default:
		out = data
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if strings.TrimSpace(out) != "" {
			out += "\n"
		}
		out += newBlock
	}
	if _, err := parseServices(out, "the edited "+podsvc.ConfigPath); err != nil {
		return nil, ed, fmt.Errorf("shader_view could not fit its view into the services file (nothing was written): %w", err)
	}
	for _, v := range views {
		ed.Views = append(ed.Views, v.Name)
	}
	ed.Changed = out != data
	return []byte(out), ed, nil
}

// shaderViewEditTries is how often the services file is read and edited
// again when it changed while shader_view was editing it.
const shaderViewEditTries = 3

// servicesEditLock is the Pod's lock around shader_view's read, edit and
// write of the services file, so two calls in one Pod never drop each
// other's view.
func (e *Engine) servicesEditLock(podID string) *sync.Mutex {
	mu, _ := e.servicesEditMu.LoadOrStore(podID, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// updateShaderViewBlock edits the managed block of the Pod's services file
// under the Pod's lock. The file is read again just before it is written;
// if anything else (a save in the UI, a bot's write_file) changed it in the
// meantime, the edit is made again on the new text, so that change is kept.
func (e *Engine) updateShaderViewBlock(tc *toolCtx, name, src string, remove bool) (shaderViewEdit, error) {
	mu := e.servicesEditLock(tc.pod.ID)
	mu.Lock()
	defer mu.Unlock()
	for try := 1; ; try++ {
		old, err := e.readServicesFile(tc)
		if err != nil {
			return shaderViewEdit{}, err
		}
		data, ed, err := editShaderViewBlock(old, name, src, remove)
		if err != nil || !ed.Changed {
			return ed, err
		}
		cur, err := e.readServicesFile(tc)
		if err != nil {
			return shaderViewEdit{}, err
		}
		if !bytes.Equal(cur, old) {
			if try >= shaderViewEditTries {
				return shaderViewEdit{}, fmt.Errorf("%s kept changing while shader_view edited it, so nothing was written; try again", podsvc.ConfigPath)
			}
			continue
		}
		if _, err := e.deps.Sandbox.WriteWorkspaceFile(tc.ctx, tc.pod, podsvc.ConfigPath, bytes.NewReader(data)); err != nil {
			return shaderViewEdit{}, err
		}
		e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{podsvc.ConfigPath}, "shader_view")
		return ed, nil
	}
}

// readServicesFile reads the Pod's services file ("" when there is none).
func (e *Engine) readServicesFile(tc *toolCtx) ([]byte, error) {
	if _, err := e.deps.Sandbox.StatWorkspaceFile(tc.ctx, tc.pod, podsvc.ConfigPath); err != nil {
		if errors.Is(err, model.ErrWorkspaceNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, podsvc.ConfigPath, podsvc.MaxFileBytes)
}

func (e *Engine) toolShaderView(tc *toolCtx, args map[string]any) (string, error) {
	if !e.deps.Cfg.PreviewEnabled() {
		return "", errors.New("shader_view is not available on this Ratchet install: a live view is shown in a Webview tile through the preview proxy, which needs the install's preview wildcard domain (RATCHET_PREVIEW_DOMAIN), and none is configured. Nothing was changed. Use shader_screenshot or shader_filmstrip and show the user the PNG instead, or ask the admin to set up a preview domain")
	}
	if e.isPodLocked(tc.pod) {
		return "", model.ErrPodLocked
	}
	mgr, ok := e.deps.Sandbox.(actorPodServices)
	if !ok {
		return "", errors.New("pod services are not supported by this sandbox, so shader_view cannot run")
	}
	remove := boolArg(args, "remove", false)
	name := strings.TrimSpace(strArg(args, "name"))
	var src string
	if raw := strings.TrimSpace(strArg(args, "path")); raw != "" || !remove || name == "" {
		if hasControlOrInvisible(raw) {
			return "", errors.New("path must not contain control or invisible characters")
		}
		p, err := resolveWorkspacePath(raw, tc.bot.DefaultCwd, "path")
		if err != nil {
			return "", err
		}
		if p == "/workspace/.ratchet" || strings.HasPrefix(p, "/workspace/.ratchet/") {
			return "", errors.New("path must not be inside /workspace/.ratchet")
		}
		src = p
	}
	if name == "" {
		name = defaultShaderViewName(src)
	}
	if !podsvc.ValidName(name) {
		return "", fmt.Errorf("name %q must match [a-z0-9][a-z0-9_-]{0,31}", name)
	}

	var note string
	if !remove {
		st, err := e.deps.Sandbox.StatWorkspaceFile(tc.ctx, tc.pod, src)
		if err != nil {
			return "", err
		}
		if st.IsDir {
			return "", fmt.Errorf("%s is a directory, not a shader file", src)
		}
		if st.Size > shader.MaxSourceBytes {
			return "", fmt.Errorf("shader file is %d bytes; the limit is %d", st.Size, shader.MaxSourceBytes)
		}
		if b, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, src, shader.MaxSourceBytes); err == nil {
			if verr := shader.ValidateSource(b); verr != nil {
				note = "Note: " + verr.Error() + " (the view shows this until the file is fixed).\n"
			}
		}
		// The viewer's files, written every time so a Pod gets this build's.
		for _, f := range shader.LiveFiles() {
			if _, err := e.deps.Sandbox.WriteWorkspaceFile(tc.ctx, tc.pod, shaderViewDir+"/"+f.Name, bytes.NewReader(f.Data)); err != nil {
				return "", fmt.Errorf("write the viewer into the Pod: %w", err)
			}
		}
	}

	ed, err := e.updateShaderViewBlock(tc, name, src, remove)
	if err != nil {
		return "", err
	}

	// In mode "all", gate shader_view's ReloadPodServices / PodServiceAction
	// through the same verified-config approval machinery as pod_services so no
	// bot tool call can launch or reload services without Pod-owner approval (F1).
	pod := tc.pod
	if e.deps.Store != nil {
		if fresh, ferr := e.deps.Store.GetPod(tc.ctx, tc.pod.ID); ferr == nil {
			pod = fresh
		}
	}
	if pod.BashApprovalPolicy != nil && pod.BashApprovalPolicy.EffectiveMode() == model.BashApprovalModeAll {
		svcAction := "reload_and_start"
		svcName := shaderViewService
		if remove {
			svcAction = "reload"
			svcName = ""
		}
		snap := e.snapshotPodServicesForApproval(tc.ctx, pod, svcAction, svcName)
		promptJSON, gated, gerr := e.checkBashApprovalGate(tc, model.BashApprovalPayload{
			Tool:                  model.BashApprovalToolPodServices,
			Command:               snap.cardCommand,
			Cwd:                   "/workspace",
			ServiceAction:         svcAction,
			ServiceName:           svcName,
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

	st, err := mgr.ReloadPodServices(tc.ctx, tc.pod)
	if err != nil {
		return "", fmt.Errorf("%s was updated, but reloading the services failed: %v\n\n%s", podsvc.ConfigPath, err, formatPodServices(st))
	}
	if remove {
		if len(ed.Views) == 0 {
			return fmt.Sprintf("Removed view %q; no shader views are left, so the shader_view block (and its service) is gone from %s.", name, podsvc.ConfigPath), nil
		}
		return fmt.Sprintf("Removed view %q from %s (if it was there). Shader views left: %s.", name, podsvc.ConfigPath, strings.Join(ed.Views, ", ")), nil
	}

	// The server exits after a while with nobody watching (so the Pod can
	// sleep): start it again whenever the bot asks for a view.
	svcState := ""
	for _, s := range st.Services {
		if s.Name == shaderViewService {
			svcState = s.State
		}
	}
	if svcState != podsvc.StateRunning && svcState != podsvc.StateStarting {
		st2, err := mgr.PodServiceAction(tc.ctx, tc.pod, shaderViewService, "start")
		if err != nil {
			return "", fmt.Errorf("the view is declared, but its service would not start: %v\n\n%s", err, formatPodServices(st2))
		}
		st = st2
	}
	svcLine := ""
	for _, s := range st.Services {
		if s.Name == shaderViewService {
			svcLine = fmt.Sprintf("Service: %s (loopback port %d): %s", s.Name, ed.Port, s.State)
			if s.Message != "" {
				svcLine += " — " + s.Message
			}
			svcLine += fmt.Sprintf(" [log %s]", s.LogPath)
		}
	}
	if svcLine == "" {
		svcLine = fmt.Sprintf("Service: %s (loopback port %d): not reported yet (check with pod_services action=status)", shaderViewService, ed.Port)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Live view %q shows %s on the user's own graphics card and reloads it within a second of every save.\n", name, src)
	fmt.Fprintf(&b, "View: %s\n", name)
	b.WriteString(svcLine + "\n")
	b.WriteString(note)
	b.WriteString("Only the Pod's owner can open it: as a Webview tile, with the Open button on this step or \"Restore views\" in the Pod's menu. Pointer drags feed iMouse; the user can pause and restart iTime. Compile errors show on the view with your file's line numbers.\n")
	b.WriteString("You cannot see this view: use shader_screenshot or shader_filmstrip to look at frames yourself.\n")
	fmt.Fprintf(&b, "Shader views: %s. They live in a Ratchet-managed block of %s (the rest of the file is untouched); shader_view remove=true name=%s takes this one away. The server stops by itself after %d minutes with nobody watching, and the tile (or another shader_view call) starts it again.", strings.Join(ed.Views, ", "), podsvc.ConfigPath, name, shaderViewIdleExit/60)
	return b.String(), nil
}
