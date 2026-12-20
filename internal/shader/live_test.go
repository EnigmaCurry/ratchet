package shader

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateParity = flag.Bool("update-parity", false, "rewrite testdata/live_parity.json from Wrap and MapLog")

// parityCase is one row of testdata/live_parity.json: the live view's JS
// wrap() and mapLog() (web/shader-view.test.mjs) must give Go's answers.
type parityCase struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Src     string `json:"src"`
	Log     string `json:"log"`
	Wrapped string `json:"wrapped"`
	Mapped  string `json:"mapped"`
}

func parityInputs() []parityCase {
	src := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  vec2 uv = fragCoord / iResolution.xy;\n  fragColor = vec4(uv, 0.5 + 0.5 * sin(iTime), 1.0);\n}\n"
	return []parityCase{
		{Name: "plain", Path: "/workspace/shaders/wave.frag", Src: src},
		{Name: "version line blanked", Path: "/workspace/a.glsl", Src: "#version 300 es\n" + src, Log: "ERROR: 0:3: 'uv' : undeclared identifier"},
		{Name: "indented version and CRLF", Path: "/workspace/b.glsl", Src: "  #  version 100\r\nvoid mainImage(out vec4 c, in vec2 p) {\r\n  c = vec4(1.0);\r\n}\r\n", Log: "ERROR: 0:3: 'c' : bad\r\nERROR: 0:9: past the end\r\n"},
		{Name: "every source string", Path: "/workspace/c.frag", Src: src,
			Log: "WARNING: 0:2: 'uv' : unused\nERROR: 1:3: 'mainImage' : no matching overloaded function found\nERROR: 2:7: 'iTime' : redefinition\nERROR: 7:1: odd source\nERROR: 2 compilation errors.  No code generated.\n\n\x00"},
		{Name: "no space after colon and trailing spaces", Path: "/workspace/d.frag", Src: "x\ny\n", Log: "  ERROR:0:1:'x' : syntax error   \n  WARNING: 0:2:   spaced message   "},
		{Name: "empty log", Path: "/workspace/e.frag", Src: src, Log: " \n\x00 "},
		{Name: "line zero", Path: "/workspace/f.frag", Src: src, Log: "ERROR: 0:0: '' : no main"},
	}
}

func parityExpected() []parityCase {
	cases := parityInputs()
	for i := range cases {
		cases[i].Wrapped = Wrap(cases[i].Src)
		cases[i].Mapped = MapLog(cases[i].Log, cases[i].Path, cases[i].Src)
	}
	return cases
}

// TestLiveParityFixture keeps testdata/live_parity.json equal to what Wrap and
// MapLog say now (go test ./internal/shader -run Parity -update-parity
// rewrites it), so the JS test compares the live view with the Go code.
func TestLiveParityFixture(t *testing.T) {
	want, err := json.MarshalIndent(parityExpected(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	path := filepath.Join("testdata", "live_parity.json")
	if *updateParity {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/shader -run Parity -update-parity)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale: run go test ./internal/shader -run Parity -update-parity", path)
	}
}

// The Pod gets the same guard as the avatar's shader head: web/build.mjs
// copies web/shader-guard.js, and the copy must not drift.
func TestLiveGuardIsWebCopy(t *testing.T) {
	web, err := os.ReadFile(filepath.Join("..", "..", "web", "shader-guard.js"))
	if err != nil {
		t.Fatal(err)
	}
	live, err := os.ReadFile(filepath.Join("live", "shader-guard.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(web, live) {
		t.Fatal("internal/shader/live/shader-guard.js differs from web/shader-guard.js: run node web/build.mjs")
	}
}

func TestLiveFiles(t *testing.T) {
	files := LiveFiles()
	names := map[string][]byte{}
	for _, f := range files {
		if len(f.Data) == 0 {
			t.Fatalf("%s is empty", f.Name)
		}
		names[f.Name] = f.Data
	}
	for _, n := range []string{"index.html", "live.js", "shader-guard.js", "server.py", "config.js"} {
		if names[n] == nil {
			t.Fatalf("missing %s", n)
		}
	}
	cfg := string(names["config.js"])
	for _, part := range []string{WrapperPrefix(), WrapperSuffix()} {
		enc, _ := json.Marshal(part)
		if !strings.Contains(cfg, string(enc)) {
			t.Fatalf("config.js does not carry the wrapper %q", part[:20])
		}
	}
	if !strings.Contains(string(names["index.html"]), `src="./live.js"`) || !strings.Contains(string(names["live.js"]), `import("./config.js")`) {
		t.Fatal("the page does not load live.js and config.js")
	}
}
