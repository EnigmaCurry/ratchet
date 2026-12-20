package actor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/shader"
)

const userServices = `# my services
[[service]]
name = "web"
command = "python3 -m http.server 8000"
port = 8000

[[view]]
name = "site"
service = "web"
path = "/"
`

func mustEdit(t *testing.T, old, name, src string, remove bool) (string, shaderViewEdit) {
	t.Helper()
	out, ed, err := editShaderViewBlock([]byte(old), name, src, remove)
	if err != nil {
		t.Fatalf("edit %s: %v", name, err)
	}
	return string(out), ed
}

func viewOf(t *testing.T, file, name string) podsvc.View {
	t.Helper()
	cfg, err := podsvc.Parse([]byte(file))
	if err != nil {
		t.Fatalf("result does not parse: %v\n%s", err, file)
	}
	for _, v := range cfg.Views {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no view %q in\n%s", name, file)
	return podsvc.View{}
}

func TestEditShaderViewBlockAddsToANewFile(t *testing.T) {
	out, ed := mustEdit(t, "", "shader-wave", "/workspace/shaders/wave.frag", false)
	if !ed.Changed || ed.Port != shaderViewBasePort || strings.Join(ed.Views, ",") != "shader-wave" {
		t.Fatalf("edit %+v", ed)
	}
	v := viewOf(t, out, "shader-wave")
	if v.Service != shaderViewService || v.Port != shaderViewBasePort || v.Mode != podsvc.ViewModeIframe || v.Path != "/?src=%2Fworkspace%2Fshaders%2Fwave.frag" || v.Title != "Shader: wave.frag" {
		t.Fatalf("view %+v", v)
	}
	cfg, _ := podsvc.Parse([]byte(out))
	s, _ := cfg.Service(shaderViewService)
	want := []string{"python3", shaderViewDir + "/server.py", "--port", fmt.Sprint(shaderViewBasePort), "--idle-exit", fmt.Sprint(shaderViewIdleExit)}
	if strings.Join(s.Argv, " ") != strings.Join(want, " ") || s.Cwd != shaderViewDir || s.Autostart || s.Restart != podsvc.RestartOnFailure || s.Port != shaderViewBasePort {
		t.Fatalf("service %+v", s)
	}
	if !strings.HasPrefix(out, shaderViewBegin+"\n") || !strings.HasSuffix(out, shaderViewEnd+"\n") {
		t.Fatalf("markers:\n%s", out)
	}
}

func TestEditShaderViewBlockIsIdempotentAndKeepsTheUsersFile(t *testing.T) {
	out1, ed1 := mustEdit(t, userServices, "shader-wave", "/workspace/shaders/wave.frag", false)
	if !strings.HasPrefix(out1, userServices+"\n"+shaderViewBegin) {
		t.Fatalf("the user's part is not kept as it was:\n%s", out1)
	}
	out2, ed2 := mustEdit(t, out1, "shader-wave", "/workspace/shaders/wave.frag", false)
	if ed2.Changed || out2 != out1 || ed2.Port != ed1.Port {
		t.Fatalf("second call changed the file (%+v):\n%s", ed2, out2)
	}
	// A second shader: both views, one service, the user's part untouched.
	out3, ed3 := mustEdit(t, out2, "shader-zz", "/workspace/b c.glsl", false)
	if strings.Join(ed3.Views, ",") != "shader-wave,shader-zz" || !strings.HasPrefix(out3, userServices) {
		t.Fatalf("views %v\n%s", ed3.Views, out3)
	}
	if v := viewOf(t, out3, "shader-zz"); v.Path != "/?src=%2Fworkspace%2Fb+c.glsl" {
		t.Fatalf("path %q", v.Path)
	}
	if v := viewOf(t, out3, "site"); v.Port != 8000 {
		t.Fatalf("the user's view %+v", v)
	}
	if strings.Count(out3, "[[service]]") != 2 {
		t.Fatalf("services:\n%s", out3)
	}
	// Pointing a view at another file updates it in place.
	out4, _ := mustEdit(t, out3, "shader-wave", "/workspace/shaders/other.frag", false)
	if v := viewOf(t, out4, "shader-wave"); v.Path != "/?src=%2Fworkspace%2Fshaders%2Fother.frag" {
		t.Fatalf("path %q", v.Path)
	}
	// Text after the block (the user added more later) is kept too.
	tail := "\n[[service]]\nname = \"job\"\ncommand = \"true\"\n"
	out5, _ := mustEdit(t, out4+tail, "shader-wave", "/workspace/x.frag", false)
	if !strings.HasSuffix(out5, shaderViewEnd+"\n"+tail) || !strings.HasPrefix(out5, userServices) {
		t.Fatalf("the text after the block moved:\n%s", out5)
	}
	// Removing every view takes the block away and gives back the user's file.
	out6, ed6 := mustEdit(t, out4, "shader-wave", "", true)
	if strings.Join(ed6.Views, ",") != "shader-zz" {
		t.Fatalf("views left %v", ed6.Views)
	}
	out7, ed7 := mustEdit(t, out6, "shader-zz", "", true)
	if len(ed7.Views) != 0 || out7 != userServices {
		t.Fatalf("after removing every view:\n%q", out7)
	}
	// Removing what is not there changes nothing.
	if out8, ed8 := mustEdit(t, userServices, "shader-none", "", true); ed8.Changed || out8 != userServices {
		t.Fatalf("remove of nothing changed the file")
	}
}

func TestEditShaderViewBlockAvoidsTheUsersPorts(t *testing.T) {
	user := fmt.Sprintf("[[service]]\nname = \"a\"\ncommand = \"x\"\nport = %d\n\n[[view]]\nname = \"b\"\nport = %d\n", shaderViewBasePort, shaderViewBasePort+1)
	_, ed := mustEdit(t, user, "shader-x", "/workspace/x.frag", false)
	if ed.Port != shaderViewBasePort+2 {
		t.Fatalf("port %d", ed.Port)
	}
}

func TestEditShaderViewBlockRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ file, view, want string }{
		"user view of that name":   {userServices, "site", `view named "site" of its own`},
		"user service of the name": {"[[service]]\nname = \"ratchet-shader-view\"\ncommand = \"x\"\n", "shader-x", "already declares a service"},
		"user file with errors":    {"[[service]]\nname = \"BAD\"\ncommand = \"x\"\n", "shader-x", "has errors"},
		"begin without end":        {userServices + shaderViewBegin + "\n", "shader-x", "no \"# <<< ratchet shader_view\""},
		"end without begin":        {userServices + shaderViewEnd + "\n", "shader-x", "without its"},
		"two blocks":               {shaderViewBegin + "\n" + shaderViewEnd + "\n" + shaderViewBegin + "\n" + shaderViewEnd + "\n", "shader-x", "two shader_view blocks"},
		"block edited badly":       {shaderViewBegin + "\n[[service]]\nname = 1\n" + shaderViewEnd + "\n", "shader-x", "shader_view block"},
	} {
		if _, _, err := editShaderViewBlock([]byte(tc.file), tc.view, "/workspace/x.frag", false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestEditShaderViewBlockQuotesOddNames(t *testing.T) {
	out, _ := mustEdit(t, "", "shader-q", "/workspace/a \"b\"\\c\u202e.frag", false)
	v := viewOf(t, out, "shader-q")
	if v.Title != "Shader: a \"b\"\\c.frag" {
		t.Fatalf("title %q", v.Title)
	}
	if strings.ContainsRune(out, '\u202e') {
		t.Fatal("a format character went into the file unescaped")
	}
}

func TestDefaultShaderViewName(t *testing.T) {
	for in, want := range map[string]string{
		"/workspace/shaders/wave.frag":                    "shader-wave",
		"/workspace/My Cool_Shader.v2.glsl":               "shader-my-cool_shader-v2",
		"/workspace/---.frag":                             "shader",
		"/workspace/" + strings.Repeat("a", 60) + ".frag": "shader-" + strings.Repeat("a", 25),
		"/workspace/日本.frag":                              "shader",
	} {
		got := defaultShaderViewName(in)
		if got != want || !podsvc.ValidName(got) {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// shaderViewSandbox is a fake with the Pod services the tool drives: reload
// reads the services file the tool wrote, and start runs a service.
type shaderViewSandbox struct {
	*fakeSandbox
	svcMu   sync.Mutex
	calls   []string
	running map[string]bool
	// onRead, when set, runs at each read of the services file (n counts
	// them from 1), before the read: a stand-in for another writer.
	onRead   func(n int)
	reads    int
	yieldOne bool // yield to other goroutines in each read, to let calls interleave
}

func (f *shaderViewSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	if path == podsvc.ConfigPath {
		f.svcMu.Lock()
		f.reads++
		n, hook := f.reads, f.onRead
		f.svcMu.Unlock()
		if hook != nil {
			hook(n)
		}
		if f.yieldOne {
			time.Sleep(time.Millisecond)
		}
	}
	return f.fakeSandbox.ReadFileBytes(ctx, pod, path, maxBytes)
}

func (f *shaderViewSandbox) setFile(path, data string) {
	f.mu.Lock()
	f.writtenFiles[path] = data
	f.mu.Unlock()
}

func (f *shaderViewSandbox) file(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writtenFiles[path]
}

func (f *shaderViewSandbox) StatWorkspaceFile(ctx context.Context, pod model.Pod, path string) (model.WorkspaceFileStat, error) {
	f.mu.Lock()
	_, ok := f.writtenFiles[path]
	f.mu.Unlock()
	if !ok {
		return model.WorkspaceFileStat{}, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, path)
	}
	return f.fakeSandbox.StatWorkspaceFile(ctx, pod, path)
}

func (f *shaderViewSandbox) status() podsvc.Status {
	data := f.file(podsvc.ConfigPath)
	f.svcMu.Lock()
	defer f.svcMu.Unlock()
	cfg, err := podsvc.Parse([]byte(data))
	st := podsvc.Status{PodID: "pod-s", ContainerRunning: true, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: data != ""}
	if err != nil {
		st.ConfigError = err.Error()
		return st
	}
	for _, s := range cfg.Services {
		state := podsvc.StateStopped
		if f.running[s.Name] {
			state = podsvc.StateRunning
		}
		st.Services = append(st.Services, podsvc.ServiceStatus{Name: s.Name, State: state, Port: s.Port, LogPath: podsvc.LogPathFor(s.Name)})
	}
	st.Views = cfg.Views
	return st
}
func (f *shaderViewSandbox) PodServices(context.Context, model.Pod) (podsvc.Status, error) {
	return f.status(), nil
}
func (f *shaderViewSandbox) ReloadPodServices(context.Context, model.Pod) (podsvc.Status, error) {
	f.svcMu.Lock()
	f.calls = append(f.calls, "reload")
	f.svcMu.Unlock()
	return f.status(), nil
}
func (f *shaderViewSandbox) PodServiceAction(_ context.Context, _ model.Pod, name, action string) (podsvc.Status, error) {
	f.svcMu.Lock()
	f.calls = append(f.calls, action+":"+name)
	f.running[name] = action != "stop"
	f.svcMu.Unlock()
	return f.status(), nil
}
func (f *shaderViewSandbox) PodServiceLogs(context.Context, model.Pod, string, int) (string, error) {
	return "", nil
}

func newShaderViewEngine(t *testing.T, previewDomain string) (*Engine, *shaderViewSandbox, *toolCtx) {
	t.Helper()
	sb := &shaderViewSandbox{fakeSandbox: newFakeSandbox(), running: map[string]bool{}}
	sb.writtenFiles["/workspace/shaders/wave.frag"] = goodShader
	e := NewEngine(Deps{Cfg: config.Config{PreviewDomain: previewDomain}, Sandbox: sb, Hub: NewEventHub()})
	tc := &toolCtx{engine: e, ctx: context.Background(), pod: model.Pod{ID: "pod-s", Slug: "s"}, bot: model.Bot{ID: "bot-s", Name: "s", DefaultCwd: "/workspace/shaders"}}
	return e, sb, tc
}

func TestToolShaderViewNeedsThePreviewDomain(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "")
	before := len(sb.writtenFiles)
	_, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag"})
	if err == nil || !strings.Contains(err.Error(), "RATCHET_PREVIEW_DOMAIN") || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Fatalf("err %v", err)
	}
	if len(sb.writtenFiles) != before || len(sb.calls) != 0 {
		t.Fatalf("it touched the Pod: %v %v", sb.writtenFiles, sb.calls)
	}
}

func TestToolShaderView(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	sb.writtenFiles[podsvc.ConfigPath] = userServices
	out, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"View: shader-wave", "/workspace/shaders/wave.frag", "Service: ratchet-shader-view (loopback port 47615): running", "Only the Pod's owner", "You cannot see this view"} {
		if !strings.Contains(out, want) {
			t.Fatalf("result lacks %q:\n%s", want, out)
		}
	}
	if strings.Join(sb.calls, ",") != "reload,start:ratchet-shader-view" {
		t.Fatalf("calls %v", sb.calls)
	}
	for _, f := range shader.LiveFiles() {
		if sb.writtenFiles[shaderViewDir+"/"+f.Name] != string(f.Data) {
			t.Fatalf("%s not written into the Pod", f.Name)
		}
	}
	file := sb.writtenFiles[podsvc.ConfigPath]
	if !strings.HasPrefix(file, userServices) {
		t.Fatalf("the user's services were not kept:\n%s", file)
	}
	viewOf(t, file, "shader-wave")

	// Again: the file is the same, and a running service is left alone.
	sb.calls = nil
	if _, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "/workspace/shaders/wave.frag"}); err != nil {
		t.Fatal(err)
	}
	if sb.writtenFiles[podsvc.ConfigPath] != file || strings.Join(sb.calls, ",") != "reload" {
		t.Fatalf("second call: calls %v\n%s", sb.calls, sb.writtenFiles[podsvc.ConfigPath])
	}

	// A named view, then remove both.
	if out, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag", "name": "big-wave"}); err != nil || !strings.Contains(out, "Shader views: big-wave, shader-wave") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := e.dispatchTool(tc, "shader_view", map[string]any{"name": "big-wave", "remove": true}); err != nil || !strings.Contains(out, "Shader views left: shader-wave") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag", "remove": true}); err != nil || !strings.Contains(out, "no shader views are left") {
		t.Fatalf("%v\n%s", err, out)
	}
	if sb.writtenFiles[podsvc.ConfigPath] != userServices {
		t.Fatalf("after removing every view:\n%q", sb.writtenFiles[podsvc.ConfigPath])
	}
}

func TestToolShaderViewArguments(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	sb.writtenFiles["/workspace/notashader.txt"] = "hello"
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "path is required"},
		{map[string]any{"path": "/etc/passwd"}, "inside /workspace"},
		{map[string]any{"path": "/workspace/.ratchet/x.frag"}, ".ratchet"},
		{map[string]any{"path": "wave.frag", "name": "Bad Name"}, "must match"},
		{map[string]any{"path": "missing.frag"}, "not found"},
	} {
		if _, err := e.dispatchTool(tc, "shader_view", c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
	// A file that is not a shader yet is shown anyway, with a note.
	out, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "/workspace/notashader.txt"})
	if err != nil || !strings.Contains(out, "Note: shader file does not define mainImage") || !strings.Contains(out, "View: shader-notashader") {
		t.Fatalf("%v\n%s", err, out)
	}
	// A broken services file is left alone.
	sb.writtenFiles[podsvc.ConfigPath] = "[[service]]\nname = 1\n"
	if _, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag"}); err == nil || !strings.Contains(err.Error(), "has errors") {
		t.Fatalf("err %v", err)
	}
	if sb.writtenFiles[podsvc.ConfigPath] != "[[service]]\nname = 1\n" {
		t.Fatal("a broken services file was rewritten")
	}
}

func TestToolShaderViewLockedPod(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	e.deps.IsPodLocked = func(model.Pod) bool { return true }
	tc.pod.Encrypted = true
	if _, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag"}); err == nil {
		t.Fatal("a locked Pod was edited")
	}
	if len(sb.calls) != 0 {
		t.Fatalf("calls %v", sb.calls)
	}
}

// Two shader_view calls in one Pod at once (two bots, or a bot and a task)
// both keep their view: the edit is made under the Pod's lock.
func TestToolShaderViewConcurrentCallsKeepEveryView(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	sb.yieldOne = true
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := *tc
			_, err := e.dispatchTool(&c, "shader_view", map[string]any{"path": "wave.frag", "name": fmt.Sprintf("v%d", i)})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	file := sb.file(podsvc.ConfigPath)
	for i := 0; i < n; i++ {
		viewOf(t, file, fmt.Sprintf("v%d", i))
	}
}

// A save of the services file by someone else between shader_view's read and
// its write (the UI, a bot's write_file) is not lost: the file is read again
// just before the write, and the edit is made on the new text.
func TestToolShaderViewKeepsAConcurrentSave(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	sb.setFile(podsvc.ConfigPath, userServices)
	saved := userServices + "\n[[service]]\nname = \"job\"\ncommand = \"true\"\n"
	sb.onRead = func(n int) {
		if n == 2 { // after the first read, before the check that precedes the write
			sb.setFile(podsvc.ConfigPath, saved)
		}
	}
	if _, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag"}); err != nil {
		t.Fatal(err)
	}
	file := sb.file(podsvc.ConfigPath)
	if !strings.HasPrefix(file, saved) {
		t.Fatalf("the other save was lost:\n%s", file)
	}
	viewOf(t, file, "shader-wave")

	// A file that changes at every read is left alone after a few tries.
	sb.onRead = func(n int) { sb.setFile(podsvc.ConfigPath, fmt.Sprintf("# save %d\n", n)) }
	_, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": "wave.frag", "name": "other"})
	if err == nil || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(sb.file(podsvc.ConfigPath), "[[view]]") {
		t.Fatalf("it wrote anyway:\n%s", sb.file(podsvc.ConfigPath))
	}
}

func TestToolShaderViewRefusesControlCharactersAndRatchetPaths(t *testing.T) {
	e, sb, tc := newShaderViewEngine(t, "preview.example.com")
	sb.setFile("/workspace/.ratchet/x.frag", goodShader)
	sb.setFile("/workspace/a\nView: other.frag", goodShader)
	for _, c := range []struct{ path, want string }{
		{"/workspace/a\nView: other.frag", "control or invisible characters"},
		{"/workspace/a\x00.frag", "control or invisible characters"},
		{"/workspace/a\u202e.frag", "control or invisible characters"},
		{"/workspace/a\u2028.frag", "control or invisible characters"},
		{"/workspace/.ratchet/x.frag", "must not be inside /workspace/.ratchet"},
		{"/workspace/shaders/../.ratchet/x.frag", "must not be inside /workspace/.ratchet"},
	} {
		if _, err := e.dispatchTool(tc, "shader_view", map[string]any{"path": c.path}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.path, err, c.want)
		}
	}
	if sb.file(podsvc.ConfigPath) != "" || len(sb.calls) != 0 {
		t.Fatalf("a refused path touched the Pod: %v", sb.calls)
	}
}

// A view of the user's own that uses the managed service is named in the
// refusal, rather than called an error in the file.
func TestEditShaderViewBlockNamesAUserViewOfTheManagedService(t *testing.T) {
	out, _ := mustEdit(t, userServices, "shader-wave", "/workspace/w.frag", false)
	mine := "\n[[view]]\nname = \"mine\"\nservice = \"ratchet-shader-view\"\npath = \"/\"\n"
	for _, file := range []string{out + mine, userServices + mine + "\n" + strings.TrimPrefix(out, userServices)} {
		_, _, err := editShaderViewBlock([]byte(file), "shader-x", "/workspace/x.frag", false)
		if err == nil || !strings.Contains(err.Error(), "(mine)") || !strings.Contains(err.Error(), "which shader_view manages") || strings.Contains(err.Error(), "has errors") {
			t.Fatalf("err %v", err)
		}
	}
	// With no block at all it is still named (the file was already invalid).
	_, _, err := editShaderViewBlock([]byte(userServices+mine), "shader-x", "/workspace/x.frag", false)
	if err == nil || !strings.Contains(err.Error(), "(mine)") {
		t.Fatalf("err %v", err)
	}
	// A real error in the user's part is still reported as one.
	_, _, err = editShaderViewBlock([]byte(userServices+mine+"[[service]]\nname = \"BAD\"\ncommand = \"x\"\n"), "shader-x", "/workspace/x.frag", false)
	if err == nil || !strings.Contains(err.Error(), "has errors") {
		t.Fatalf("err %v", err)
	}
}

// A path holding a newline and a marker stays one quoted TOML string: the
// block is not ended early, and the view reads back the same path.
func TestEditShaderViewBlockEscapesNewlines(t *testing.T) {
	if got := tomlString("a\nb\"c\\d\te\u202e"); got != `"a\u000Ab\"c\\d\u0009e\u202E"` {
		t.Fatalf("tomlString = %s", got)
	}
	evil := "/workspace/a\n" + shaderViewEnd + "\n[[service]]\nname = \"x\"\n.frag"
	out, ed := mustEdit(t, userServices, "shader-evil", evil, false)
	if strings.Count(out, "\n"+shaderViewEnd) != 1 || strings.Count(out, "\n[[service]]") != 2 {
		t.Fatalf("the path broke out of its string:\n%s", out)
	}
	if strings.Contains(out, "\nShader: a\n") {
		t.Fatal("a raw newline went into the title")
	}
	v := viewOf(t, out, "shader-evil")
	if v.Path != shaderViewPath(evil) {
		t.Fatalf("path %q", v.Path)
	}
	// And the next edit reads the view back with the same file path.
	out2, ed2 := mustEdit(t, out, "shader-evil", evil, false)
	if ed2.Changed || out2 != out || ed2.Port != ed.Port {
		t.Fatalf("not idempotent:\n%s", out2)
	}
}

// When the edited file would not parse (here: one view too many), nothing is
// returned to write, and the bot is told why.
func TestEditShaderViewBlockFinalParseGuard(t *testing.T) {
	var b strings.Builder
	for i := 0; i < podsvc.MaxViews; i++ {
		fmt.Fprintf(&b, "[[view]]\nname = \"v%d\"\nport = %d\n\n", i, 9000+i)
	}
	if _, err := podsvc.Parse([]byte(b.String())); err != nil {
		t.Fatalf("the user's file itself must be valid: %v", err)
	}
	out, _, err := editShaderViewBlock([]byte(b.String()), "shader-x", "/workspace/x.frag", false)
	if err == nil || out != nil || !strings.Contains(err.Error(), "could not fit its view") || !strings.Contains(err.Error(), "too many views") {
		t.Fatalf("out %q err %v", out, err)
	}
}
