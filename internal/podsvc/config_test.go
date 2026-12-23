package podsvc

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const sample = `
# Pod services
[[service]]
name = "web"
command = "python3 -m http.server 8000"
cwd = "/workspace/projects/site"
port = 8000
env = { PYTHONUNBUFFERED = "1" }

[[service]]
name = "worker"
command = ["node", "worker.js", "--queue", "jobs"]
restart = "always"
autostart = false

[[view]]
name = "site"
service = "web"
path = "/index.html"
title = "My site"

[[view]]
name = "raw"
port = 9000
mode = "chrome"
`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(sample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Services) != 2 || len(cfg.Views) != 2 {
		t.Fatalf("got %d services, %d views", len(cfg.Services), len(cfg.Views))
	}
	web := cfg.Services[0]
	if web.Name != "web" || web.Shell != "python3 -m http.server 8000" || web.Cwd != "/workspace/projects/site" ||
		web.Port != 8000 || web.Restart != RestartOnFailure || !web.Autostart || web.Env["PYTHONUNBUFFERED"] != "1" {
		t.Fatalf("web = %+v", web)
	}
	w := cfg.Services[1]
	if len(w.Argv) != 4 || w.Argv[0] != "node" || w.Shell != "" || w.Cwd != "/workspace" || w.Restart != RestartAlways || w.Autostart {
		t.Fatalf("worker = %+v", w)
	}
	if v := cfg.Views[0]; v.Port != 8000 || v.Service != "web" || v.Path != "/index.html" || v.Mode != ViewModeIframe || v.Title != "My site" {
		t.Fatalf("site view = %+v", v)
	}
	if v := cfg.Views[1]; v.Port != 9000 || v.Path != "/" || v.Mode != ViewModeChrome {
		t.Fatalf("raw view = %+v", v)
	}
}

func TestParseEmpty(t *testing.T) {
	for _, in := range []string{"", "\n# nothing\n"} {
		cfg, err := Parse([]byte(in))
		if err != nil || len(cfg.Services) != 0 || len(cfg.Views) != 0 || cfg.Services == nil || cfg.Views == nil {
			t.Fatalf("Parse(%q) = %+v, %v", in, cfg, err)
		}
	}
}

func mustFail(t *testing.T, in string, want string) {
	t.Helper()
	cfg, err := Parse([]byte(in))
	if err == nil {
		t.Fatalf("Parse accepted %q: %+v", in, cfg)
	}
	if len(cfg.Services) != 0 || len(cfg.Views) != 0 {
		t.Fatalf("a failed parse returned entries: %+v", cfg)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not mention %q", err.Error(), want)
	}
}

func svc(body string) string { return "[[service]]\n" + body + "\n" }

func TestParseRejects(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"syntax", "[[service]\nname=", "line"},
		{"unknown top key", "foo = 1\n", `unknown key "foo"`},
		{"unknown service key", svc(`name="a"
command="x"
user="root"`), `unknown key "service.user"`},
		{"unknown view key", svc(`name="a"
command="x"
port=1`) + "[[view]]\nname=\"v\"\nservice=\"a\"\nhost=\"evil\"\n", `unknown key "view.host"`},
		{"no name", svc(`command="x"`), "name is required"},
		{"bad charset", svc(`name="Web"
command="x"`), "must match"},
		{"leading dash", svc(`name="-a"
command="x"`), "must match"},
		{"slash", svc(`name="a/b"
command="x"`), "must match"},
		{"name too long", svc(`name="` + strings.Repeat("a", 33) + `"
command="x"`), "must match"},
		{"unicode name", svc(`name="wéb"
command="x"`), "must match"},
		{"dup service", svc(`name="a"
command="x"`) + svc(`name="a"
command="y"`), "duplicate name"},
		{"no command", svc(`name="a"`), "command is required"},
		{"empty command", svc(`name="a"
command="  "`), "command is empty"},
		{"command number", svc(`name="a"
command=5`), "string or a list"},
		{"command list mixed", svc(`name="a"
command=["a", 1]`), "is not a string"},
		{"command list empty", svc(`name="a"
command=[]`), "list is empty"},
		{"command nul escape", svc(`name="a"
command="echo \u0000 hi"`), "NUL"},
		{"argv nul escape", svc(`name="a"
command=["echo", "\u0000"]`), "NUL"},
		{"command too long", svc(`name="a"
command="` + strings.Repeat("x", MaxCommandBytes+1) + `"`), "longer than"},
		{"too many args", svc(`name="a"
command=[` + strings.Repeat(`"x",`, MaxArgs+1) + `]`), "more than"},
		{"cwd relative", svc(`name="a"
command="x"
cwd="projects"`), "absolute"},
		{"cwd escape", svc(`name="a"
command="x"
cwd="/workspace/../etc"`), ".."},
		{"cwd outside", svc(`name="a"
command="x"
cwd="/etc"`), "inside /workspace"},
		{"cwd prefix trick", svc(`name="a"
command="x"
cwd="/workspace2"`), "inside /workspace"},
		{"cwd newline", svc(`name="a"
command="x"
cwd="/workspace/a\nb"`), "control"},
		{"env bad name", svc(`name="a"
command="x"
env={ "A-B" = "1" }`), "env name"},
		{"env equals in name", svc(`name="a"
command="x"
env={ "A=B" = "1" }`), "env name"},
		{"env reserved", svc(`name="a"
command="x"
env={ RATCHET_SVC_CMD = "rm -rf /" }`), "reserved"},
		{"env non-string", svc(`name="a"
command="x"
env={ A = 1 }`), "must be a string"},
		{"env nul", svc(`name="a"
command="x"
env={ A = "\u0000" }`), "NUL"},
		{"env value long", svc(`name="a"
command="x"
env={ A = "` + strings.Repeat("v", MaxEnvValueLen+1) + `" }`), "longer than"},
		{"env nested", svc(`name="a"
command="x"
env={ A = { B = "c" } }`), "env A must be a string"},
		{"port zero", svc(`name="a"
command="x"
port=0`), "1-65535"},
		{"port big", svc(`name="a"
command="x"
port=70000`), "1-65535"},
		{"port string", svc(`name="a"
command="x"
port="80"`), "line"},
		{"restart bad", svc(`name="a"
command="x"
restart="sometimes"`), "restart must be"},
		{"autostart string", svc(`name="a"
command="x"
autostart="yes"`), "line"},
		{"view unknown service", svc(`name="a"
command="x"
port=1`) + "[[view]]\nname=\"v\"\nservice=\"b\"\n", "not declared"},
		{"view service without port", svc(`name="a"
command="x"`) + "[[view]]\nname=\"v\"\nservice=\"a\"\n", "has no port"},
		{"view both", svc(`name="a"
command="x"
port=1`) + "[[view]]\nname=\"v\"\nservice=\"a\"\nport=2\n", "not both"},
		{"view neither", "[[view]]\nname=\"v\"\n", "service or port is required"},
		{"view dup", "[[view]]\nname=\"v\"\nport=1\n[[view]]\nname=\"v\"\nport=2\n", "duplicate name"},
		{"view path scheme", "[[view]]\nname=\"v\"\nport=1\npath=\"http://evil/\"\n", "single"},
		{"view path host", "[[view]]\nname=\"v\"\nport=1\npath=\"//evil.example/\"\n", "single"},
		{"view path backslash", "[[view]]\nname=\"v\"\nport=1\npath=\"/\\\\evil\"\n", "single"},
		{"view path js", "[[view]]\nname=\"v\"\nport=1\npath=\"javascript:alert(1)\"\n", "single"},
		{"view path control", "[[view]]\nname=\"v\"\nport=1\npath=\"/a\\tb\"\n", "control"},
		{"view path reserved", "[[view]]\nname=\"v\"\nport=1\npath=\"/__ratchet_preview/enter\"\n", "__ratchet_preview"},
		{"view path reserved root", "[[view]]\nname=\"v\"\nport=1\npath=\"/__ratchet_preview/\"\n", "__ratchet_preview"},
		{"view path reserved dots", "[[view]]\nname=\"v\"\nport=1\npath=\"/app/../__ratchet_preview/x\"\n", "__ratchet_preview"},
		{"view path reserved encoded", "[[view]]\nname=\"v\"\nport=1\npath=\"/%5F_ratchet_preview/x\"\n", "__ratchet_preview"},
		{"view path bad escape", "[[view]]\nname=\"v\"\nport=1\npath=\"/a%zz\"\n", "valid URL path"},
		{"view mode", "[[view]]\nname=\"v\"\nport=1\nmode=\"tab\"\n", "mode must be"},
		{"view title control", "[[view]]\nname=\"v\"\nport=1\ntitle=\"a\\u001bb\"\n", "control"},
		{"view title long", "[[view]]\nname=\"v\"\nport=1\ntitle=\"" + strings.Repeat("t", MaxTitleLen+1) + "\"\n", "longer than"},
		{"service as table", "[service]\nname=\"a\"\n", "array of tables"},
		{"view as string", "view = \"x\"\n", "array of tables"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustFail(t, c.in, c.want) })
	}
}

func TestParseAllOrNothing(t *testing.T) {
	in := svc(`name="good"
command="x"`) + svc(`name="BAD"
command="y"`)
	mustFail(t, in, "must match")
}

func TestParseLimits(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxServices; i++ {
		fmt.Fprintf(&b, "[[service]]\nname=\"s%d\"\ncommand=\"x\"\n", i)
	}
	if _, err := Parse([]byte(b.String())); err != nil {
		t.Fatalf("%d services refused: %v", MaxServices, err)
	}
	fmt.Fprintf(&b, "[[service]]\nname=\"extra\"\ncommand=\"x\"\n")
	mustFail(t, b.String(), "too many services")

	b.Reset()
	for i := 0; i <= MaxViews; i++ {
		fmt.Fprintf(&b, "[[view]]\nname=\"v%d\"\nport=1\n", i)
	}
	mustFail(t, b.String(), "too many views")

	var e strings.Builder
	e.WriteString("[[service]]\nname=\"a\"\ncommand=\"x\"\n[service.env]\n")
	for i := 0; i <= MaxEnvVars; i++ {
		fmt.Fprintf(&e, "V%d = \"x\"\n", i)
	}
	mustFail(t, e.String(), "more than")
}

func TestParseHostileBytes(t *testing.T) {
	mustFail(t, strings.Repeat("#", MaxFileBytes+1), "larger than")
	mustFail(t, "name = \"\xff\xfe\"\n", "UTF-8")
	mustFail(t, "a = 1\x00\n", "NUL")

	// Deep nesting must be refused quickly, inside the size cap.
	for _, deep := range []string{
		"a = " + strings.Repeat("[", 30000) + strings.Repeat("]", 30000),
		"a = " + strings.Repeat("{b=", 10000) + "1" + strings.Repeat("}", 10000),
		"a = " + strings.Repeat("[", 60000),
	} {
		start := time.Now()
		_, err := Parse([]byte(deep))
		if err == nil {
			t.Fatal("deep nesting accepted")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("deep nesting took %v", time.Since(start))
		}
	}
	// Brackets in strings and comments are not nesting (they count only toward the per-line cap).
	ok := svc(`name="a"
command="echo [[[[[[[[ {{{{{{{{ '''"   # [[[[[[[[[[[[
`)
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("brackets in strings refused: %v", err)
	}
}

func TestServiceEqualAndSameRun(t *testing.T) {
	cfg, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Services[0]
	b := a
	b.Env = map[string]string{"PYTHONUNBUFFERED": "1"}
	if !a.Equal(b) {
		t.Fatal("equal services differ")
	}
	b.Restart = RestartAlways
	if a.Equal(b) || !a.SameRun(b) {
		t.Fatal("restart change: want !Equal, SameRun")
	}
	b.Env = map[string]string{"PYTHONUNBUFFERED": "0"}
	if a.SameRun(b) {
		t.Fatal("env change must not be SameRun")
	}
	if got := a.EnvNames(); len(got) != 1 || got[0] != "PYTHONUNBUFFERED" {
		t.Fatalf("EnvNames = %v", got)
	}
}

// Paths beside the preview host's own stay valid views: only one that
// resolves into /__ratchet_preview/ is refused.
func TestParseViewPathNearReserved(t *testing.T) {
	for _, p := range []string{"/__ratchet_previewer/", "/__ratchet_preview", "/app?next=/__ratchet_preview/enter", "/app#/__ratchet_preview/", "/a/__ratchet_preview/"} {
		cfg, err := Parse([]byte("[[view]]\nname=\"v\"\nport=1\npath=\"" + p + "\"\n"))
		if err != nil {
			t.Fatalf("path %q: %v", p, err)
		}
		if cfg.Views[0].Path != p {
			t.Fatalf("path %q became %q", p, cfg.Views[0].Path)
		}
	}
}

func TestCommandAndEnvText(t *testing.T) {
	for want, s := range map[string]Service{
		"a | b":                 {Shell: "a | b"},
		`echo "a b" "" "q\"\n"`: {Argv: []string{"echo", "a b", "", "q\"\n"}},
	} {
		if got := s.CommandText(); got != want {
			t.Errorf("CommandText = %s, want %s", got, want)
		}
	}
	if got := (Service{Env: map[string]string{"B": "2\n", "A": "1"}}).EnvText(); got != `A="1", B="2\n"` {
		t.Errorf("EnvText = %s", got)
	}
}
