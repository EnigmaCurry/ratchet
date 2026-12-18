package actor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/shader"
)

// shaderSandbox is a fakeSandbox that can also "render" shaders: it records
// the harness page and answers with a canned --dump-dom.
type shaderSandbox struct {
	*fakeSandbox
	pages    [][]byte
	timeouts []time.Duration
	dump     func(page []byte) []byte
	err      error
}

func (s *shaderSandbox) RenderShaderPage(ctx context.Context, pod model.Pod, page []byte, timeout time.Duration, maxOutput int) ([]byte, error) {
	s.pages = append(s.pages, page)
	s.timeouts = append(s.timeouts, timeout)
	if s.err != nil {
		return nil, s.err
	}
	out := s.dump(page)
	if len(out) > maxOutput {
		return nil, fmt.Errorf("output too big")
	}
	return out, nil
}

type fakeHarnessResult struct {
	OK         bool             `json:"ok"`
	Renderer   string           `json:"renderer"`
	Compiled   bool             `json:"compiled"`
	CompileLog string           `json:"compileLog"`
	Linked     bool             `json:"linked"`
	Stage      string           `json:"stage,omitempty"`
	Frames     []map[string]any `json:"frames"`
}

// pageConfig decodes the config the harness page carries.
func pageConfig(t *testing.T, page []byte) (w, h int, times []float64, fragment string) {
	t.Helper()
	const open = `<script id="ratchet-shader-config" type="text/plain">`
	i := bytes.Index(page, []byte(open))
	j := bytes.Index(page[i:], []byte("</script>"))
	raw, err := base64.StdEncoding.DecodeString(string(page[i+len(open) : i+j]))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Fragment string    `json:"fragment"`
		Width    int       `json:"width"`
		Height   int       `json:"height"`
		Times    []float64 `json:"times"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c.Width, c.Height, c.Times, c.Fragment
}

// animatedDump renders frame i as a solid grey of level 40*i (bottom half) and
// white (top half), as the harness would print it.
func animatedDump(t *testing.T) func(page []byte) []byte {
	return func(page []byte) []byte {
		w, h, times, _ := pageConfig(t, page)
		var b strings.Builder
		res := fakeHarnessResult{OK: true, Renderer: "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (LLVM 10.0.0)), SwiftShader driver)", Compiled: true, Linked: true}
		for i, tm := range times {
			px := make([]byte, w*h*3)
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					v := byte(40 * i)
					if y >= h/2 {
						v = 255
					}
					px[(y*w+x)*3], px[(y*w+x)*3+1], px[(y*w+x)*3+2] = v, v, v
				}
			}
			fmt.Fprintf(&b, `<pre id="ratchet-shader-frame-%d">%s</pre>`, i, base64.StdEncoding.EncodeToString(px))
			res.Frames = append(res.Frames, map[string]any{"time": tm, "ms": 5})
		}
		raw, _ := json.Marshal(res)
		b.WriteString(`<pre id="ratchet-shader-result">` + base64.StdEncoding.EncodeToString(raw) + `</pre>`)
		return []byte(b.String())
	}
}

func compileErrorDump(log string) func([]byte) []byte {
	return func([]byte) []byte {
		raw, _ := json.Marshal(fakeHarnessResult{Stage: "compile", CompileLog: log})
		return []byte(`<pre id="ratchet-shader-result">` + base64.StdEncoding.EncodeToString(raw) + `</pre>`)
	}
}

const goodShader = "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  fragColor = vec4(fragCoord / iResolution.xy, 0.0, 1.0);\n}\n"

func newShaderEngine(t *testing.T) (*Engine, *shaderSandbox, *toolCtx) {
	t.Helper()
	sb := &shaderSandbox{fakeSandbox: newFakeSandbox()}
	sb.dump = animatedDump(t)
	sb.writtenFiles["/workspace/shaders/wave.frag"] = goodShader
	e := NewEngine(Deps{Sandbox: sb, Hub: NewEventHub()})
	tc := &toolCtx{engine: e, ctx: context.Background(), pod: model.Pod{ID: "pod-s", Slug: "s"}, bot: model.Bot{ID: "bot-s", Name: "s", DefaultCwd: "/workspace/shaders"}}
	return e, sb, tc
}

func TestShaderToolsListedOnlyWithARenderer(t *testing.T) {
	has := func(defs []model.ToolDefinition) (a, b bool) {
		for _, d := range defs {
			a = a || d.Function.Name == "shader_screenshot"
			b = b || d.Function.Name == "shader_filmstrip"
		}
		return
	}
	e, _, _ := newShaderEngine(t)
	if a, b := has(e.toolDefinitions(model.Pod{}, model.Bot{})); !a || !b {
		t.Fatal("shader tools missing with a ShaderRenderer sandbox")
	}
	plain := NewEngine(Deps{Sandbox: newFakeSandbox()})
	if a, b := has(plain.toolDefinitions(model.Pod{}, model.Bot{})); a || b {
		t.Fatal("shader tools listed without a renderer")
	}
	for _, d := range shaderToolDefinitions() {
		for k, p := range d.Function.Parameters["properties"].(map[string]any) {
			typ := p.(map[string]any)["type"]
			if typ != "string" && typ != "integer" && typ != "number" && typ != "boolean" {
				t.Errorf("%s.%s has non-primitive type %v", d.Function.Name, k, typ)
			}
		}
	}
}

func TestParseShaderArgs(t *testing.T) {
	ok := func(args map[string]any, film bool) shaderRequest {
		t.Helper()
		r, err := parseShaderArgs(args, "/workspace/shaders", film)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return r
	}
	bad := func(args map[string]any, film bool, want string) {
		t.Helper()
		_, err := parseShaderArgs(args, "/workspace/shaders", film)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err %v, want %q", args, err, want)
		}
	}

	r := ok(map[string]any{"path": "wave.frag"}, false)
	if r.Path != "/workspace/shaders/wave.frag" || r.Width != 640 || r.Height != 360 || len(r.Times) != 1 || r.Times[0] != 0 || r.Timeout != 20*time.Second {
		t.Fatalf("%+v", r)
	}
	r = ok(map[string]any{"path": "/workspace/a.frag", "time": 2.5, "width": float64(100), "height": float64(50), "timeout_seconds": float64(5), "output_path": "out/x.PNG"}, false)
	if r.Times[0] != 2.5 || r.Width != 100 || r.Timeout != 5*time.Second || r.OutPath != "/workspace/shaders/out/x.PNG" {
		t.Fatalf("%+v", r)
	}
	if r := ok(map[string]any{"path": "a.frag", "time": "1.5"}, false); r.Times[0] != 1.5 {
		t.Fatalf("string time: %+v", r)
	}

	bad(map[string]any{}, false, "path is required")
	bad(map[string]any{"path": "/etc/passwd"}, false, "inside /workspace")
	bad(map[string]any{"path": "../../etc/passwd"}, false, "inside /workspace")
	bad(map[string]any{"path": "/workspace"}, false, "inside /workspace")
	bad(map[string]any{"path": "a.frag", "output_path": "/tmp/x.png"}, false, "inside /workspace")
	bad(map[string]any{"path": "a.frag", "output_path": "/workspace/.ratchet/x.png"}, false, ".ratchet")
	bad(map[string]any{"path": "a.frag", "output_path": "x.jpg"}, false, ".png")
	bad(map[string]any{"path": "a.frag", "width": float64(4000)}, false, "width")
	bad(map[string]any{"path": "a.frag", "width": 10.5}, false, "integer")
	bad(map[string]any{"path": "a.frag", "height": float64(2)}, false, "height")
	bad(map[string]any{"path": "a.frag", "timeout_seconds": float64(0)}, false, "timeout_seconds")
	bad(map[string]any{"path": "a.frag", "timeout_seconds": float64(61)}, false, "timeout_seconds")
	bad(map[string]any{"path": "a.frag", "time": math.Inf(1)}, false, "finite")
	bad(map[string]any{"path": "a.frag", "time": "soon"}, false, "number")
	bad(map[string]any{"path": "a.frag", "time": 1e7}, false, "within")
	bad(map[string]any{"path": "a.frag", "time": true}, false, "number")

	r = ok(map[string]any{"path": "a.frag"}, true)
	if len(r.Times) != 8 || r.Times[0] != 0 || r.Times[7] != 2 || r.Width != 320 || r.Height != 180 || !r.Filmstrip {
		t.Fatalf("filmstrip defaults %+v", r)
	}
	r = ok(map[string]any{"path": "a.frag", "times": "0, 1,3", "start": 9.0, "count": float64(2)}, true)
	if len(r.Times) != 3 || r.Times[2] != 3 {
		t.Fatalf("times override %+v", r)
	}
	r = ok(map[string]any{"path": "a.frag", "start": 1.0, "end": 2.0, "count": float64(3)}, true)
	if len(r.Times) != 3 || r.Times[1] != 1.5 {
		t.Fatalf("start/end/count %+v", r)
	}
	bad(map[string]any{"path": "a.frag", "count": float64(1)}, true, "count")
	bad(map[string]any{"path": "a.frag", "count": float64(17)}, true, "count")
	bad(map[string]any{"path": "a.frag", "start": 2.0, "end": 1.0}, true, "end must be greater")
	bad(map[string]any{"path": "a.frag", "times": "0,x"}, true, "not a number")
	bad(map[string]any{"path": "a.frag", "times": strings.Repeat("1,", 17)}, true, "at most")
	bad(map[string]any{"path": "a.frag", "count": float64(16), "width": float64(640), "height": float64(360)}, true, "limit per call")
}

func TestShaderOutputPath(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 8, 7, 123e6, time.UTC)
	got := shaderOutputPath(shaderRequest{Path: "/workspace/x/my wave!.frag", Times: []float64{1.5}}, now, "abc123")
	if got != "/workspace/screenshots/shaders/my_wave_-20261218-090807.123-abc123-t1.5.png" {
		t.Fatal(got)
	}
	got = shaderOutputPath(shaderRequest{Path: "/workspace/x/.frag", Times: []float64{0, 1}, Filmstrip: true}, now, "abc123")
	if got != "/workspace/screenshots/shaders/shader-20261218-090807.123-abc123-filmstrip.png" {
		t.Fatal(got)
	}
	if got := shaderOutputPath(shaderRequest{OutPath: "/workspace/o.png"}, now, "abc123"); got != "/workspace/o.png" {
		t.Fatal(got)
	}
}

// savedPath pulls the "Saved: <path>" out of a tool result.
func savedPath(t *testing.T, out string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Saved: ") {
			return strings.Fields(l)[1]
		}
	}
	t.Fatalf("no Saved line:\n%s", out)
	return ""
}

func TestShaderToolsInOneStepKeepEachPicture(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	// Two filmstrips of the same file in one step, back to back: distinct
	// files, two vision images, each matching its own PNG.
	out1, err := e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "wave.frag", "times": "0,1", "width": float64(32), "height": float64(16)})
	if err != nil {
		t.Fatal(err)
	}
	out2, err := e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "wave.frag", "times": "5,6,7", "width": float64(32), "height": float64(16)})
	if err != nil {
		t.Fatal(err)
	}
	p1, p2 := savedPath(t, out1), savedPath(t, out2)
	if p1 == p2 {
		t.Fatalf("both calls wrote %s", p1)
	}
	if len(tc.viewedImages) != 2 {
		t.Fatalf("want 2 vision images, got %d", len(tc.viewedImages))
	}
	for i, p := range []string{p1, p2} {
		want := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(sb.writtenFiles[p]))
		if tc.viewedImages[i].Path != p || tc.viewedImages[i].DataURL != want {
			t.Fatalf("vision image %d does not match %s", i, p)
		}
	}

	// The same output_path twice: the queued image is replaced by the second.
	_, err = e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "wave.frag", "times": "0,1", "width": float64(32), "height": float64(16), "output_path": "/workspace/same.png"})
	if err != nil {
		t.Fatal(err)
	}
	out4, err := e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "wave.frag", "times": "0,1,2", "width": float64(32), "height": float64(16), "output_path": "/workspace/same.png"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out4, "replacing the earlier picture") || len(tc.viewedImages) != 3 {
		t.Fatalf("want replacement, %d images:\n%s", len(tc.viewedImages), out4)
	}
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(sb.writtenFiles["/workspace/same.png"]))
	if tc.viewedImages[2].DataURL != want {
		t.Fatal("vision kept the first picture at a reused output_path")
	}
}

func TestShaderScreenshotTool(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	out, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag", "time": 1.0, "width": float64(64), "height": float64(32), "output_path": "/workspace/shot.png"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Rendered /workspace/shaders/wave.frag at iTime=1 (64x32)", "Saved: /workspace/shot.png", "![wave.frag](/workspace/shot.png)", "SwiftShader", "t=1 (iFrame 60, drawn in 5 ms): avg_rgb=(0.500, 0.500, 0.500) near_black=50.0%", "loaded into your vision input"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	w, h, times, frag := pageConfig(t, sb.pages[0])
	if w != 64 || h != 32 || len(times) != 1 || times[0] != 1 || frag != shader.Wrap(goodShader) {
		t.Fatalf("page config %d %d %v", w, h, times)
	}
	img, err := png.Decode(strings.NewReader(sb.writtenFiles["/workspace/shot.png"]))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 32 {
		t.Fatalf("png %v", img.Bounds())
	}
	// WebGL rows are bottom-up: the fake's top half (y >= h/2) is white and
	// must end up at the top of the PNG.
	if r, _, _, _ := img.At(0, 0).RGBA(); r>>8 != 255 {
		t.Fatalf("top-left = %v", img.At(0, 0))
	}
	if len(tc.viewedImages) != 1 || tc.viewedImages[0].Path != "/workspace/shot.png" || !strings.HasPrefix(tc.viewedImages[0].DataURL, "data:image/png;base64,") {
		t.Fatalf("vision %+v", tc.viewedImages)
	}
	if strings.Contains(out, "base64") {
		t.Fatal("tool result leaks base64")
	}
}

func TestShaderFilmstripTool(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	out, err := e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "/workspace/shaders/wave.frag", "times": "0,0.5,1,1.5,2", "width": float64(40), "height": float64(20)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Rendered 5 frames") || !strings.Contains(out, "4 columns x 2 rows") || !strings.Contains(out, "motion: every frame differs") || !strings.Contains(out, "/workspace/screenshots/shaders/wave-") {
		t.Fatalf("result:\n%s", out)
	}
	if len(sb.pages) != 1 {
		t.Fatalf("one render call expected, got %d", len(sb.pages))
	}
	var saved string
	for p, v := range sb.writtenFiles {
		if strings.HasSuffix(p, "-filmstrip.png") {
			saved = v
		}
	}
	img, err := png.Decode(strings.NewReader(saved))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != shader.FilmGap+4*(40+shader.FilmGap) || img.Bounds().Dy() != shader.FilmGap+2*(20+shader.LabelHeight+shader.FilmGap) {
		t.Fatalf("filmstrip %v", img.Bounds())
	}
}

func TestShaderToolCompileErrorReturnsMappedLogAndNoImage(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	sb.dump = compileErrorDump("ERROR: 0:2: 'iResolutio' : undeclared identifier\nERROR: 1 compilation errors.  No code generated.\n")
	_, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag"})
	if err == nil || !strings.Contains(err.Error(), "did not compile (no image)") || !strings.Contains(err.Error(), "/workspace/shaders/wave.frag:2: error: 'iResolutio'") || !strings.Contains(err.Error(), "2 |   fragColor = vec4(fragCoord / iResolution.xy, 0.0, 1.0);") {
		t.Fatalf("err %v", err)
	}
	for p := range sb.writtenFiles {
		if strings.HasSuffix(p, ".png") {
			t.Fatalf("image written on compile error: %s", p)
		}
	}
	if len(tc.viewedImages) != 0 {
		t.Fatal("vision image on compile error")
	}
}

func TestShaderToolErrors(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	sb.err = model.ErrShaderTimeout
	_, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag", "timeout_seconds": float64(3)})
	if err == nil || !strings.Contains(err.Error(), "did not finish within 3s and was killed") {
		t.Fatalf("timeout err %v", err)
	}
	if sb.timeouts[0] != 3*time.Second {
		t.Fatalf("timeout passed %v", sb.timeouts[0])
	}
	sb.err = nil

	if _, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "missing.frag"}); err == nil {
		t.Fatal("missing file accepted")
	}
	sb.writtenFiles["/workspace/shaders/plain.frag"] = "void main() {}"
	if _, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "plain.frag"}); err == nil || !strings.Contains(err.Error(), "mainImage") {
		t.Fatalf("no-mainImage err %v", err)
	}
	sb.writtenFiles["/workspace/shaders/big.frag"] = "mainImage" + strings.Repeat(" ", shader.MaxSourceBytes)
	if _, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "big.frag"}); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("big err %v", err)
	}
	n := len(sb.pages)
	if _, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "/etc/passwd"}); err == nil {
		t.Fatal("path outside workspace accepted")
	}
	if len(sb.pages) != n {
		t.Fatal("renderer called for a rejected path")
	}

	// A locked encrypted Pod renders nothing.
	locked := NewEngine(Deps{Sandbox: sb, Hub: NewEventHub(), IsPodLocked: func(model.Pod) bool { return true }})
	tc.pod.Encrypted = true
	if _, err := locked.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked err %v", err)
	}
	if len(sb.pages) != n {
		t.Fatal("renderer called for a locked Pod")
	}
}

func TestShaderToolVisionBudget(t *testing.T) {
	e, _, tc := newShaderEngine(t)
	for i := 0; i < maxVisionImagesPerPrompt; i++ {
		tc.viewedImages = append(tc.viewedImages, viewedWorkspaceImage{Path: fmt.Sprintf("/workspace/%d.png", i)})
	}
	out, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag", "width": float64(32), "height": float64(32)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Not loaded into vision") || len(tc.viewedImages) != maxVisionImagesPerPrompt {
		t.Fatalf("budget not respected:\n%s", out)
	}
}

// rewriteResult edits the result JSON of a fake harness dump.
func rewriteResult(out []byte, edit func(m map[string]any)) []byte {
	const open = `<pre id="ratchet-shader-result">`
	i := bytes.Index(out, []byte(open))
	raw, _ := base64.StdEncoding.DecodeString(string(out[i+len(open) : len(out)-len("</pre>")]))
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	edit(m)
	raw, _ = json.Marshal(m)
	return append(append([]byte{}, out[:i+len(open)]...), []byte(base64.StdEncoding.EncodeToString(raw)+"</pre>")...)
}

func noPNGWritten(t *testing.T, sb *shaderSandbox, tc *toolCtx) {
	t.Helper()
	for p := range sb.writtenFiles {
		if strings.HasSuffix(p, ".png") {
			t.Fatalf("image written: %s", p)
		}
	}
	if len(tc.viewedImages) != 0 {
		t.Fatal("vision image queued")
	}
}

func TestShaderToolRefusesANonSoftwareRenderer(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	good := sb.dump
	sb.dump = func(page []byte) []byte {
		return rewriteResult(good(page), func(m map[string]any) {
			m["renderer"] = "ANGLE (NVIDIA, Vulkan 1.3 (NVIDIA GeForce RTX 4090))"
		})
	}
	_, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "wave.frag", "width": float64(32), "height": float64(32)})
	if err == nil || !strings.Contains(err.Error(), "not the SwiftShader software renderer") {
		t.Fatalf("err %v", err)
	}
	noPNGWritten(t, sb, tc)
}

func TestShaderToolRefusesADirectory(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	_, err := e.dispatchTool(tc, "shader_screenshot", map[string]any{"path": "/workspace/shaders"})
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("err %v", err)
	}
	if len(sb.pages) != 0 {
		t.Fatal("renderer called for a directory")
	}
}

func TestShaderToolRefusesAShortFrameCount(t *testing.T) {
	e, sb, tc := newShaderEngine(t)
	good := sb.dump
	sb.dump = func(page []byte) []byte {
		return rewriteResult(good(page), func(m map[string]any) {
			fr := m["frames"].([]any)
			m["frames"] = fr[:len(fr)-1]
		})
	}
	_, err := e.dispatchTool(tc, "shader_filmstrip", map[string]any{"path": "wave.frag", "times": "0,1,2", "width": float64(32), "height": float64(16)})
	if err == nil || !strings.Contains(err.Error(), "returned 2 frames, want 3") {
		t.Fatalf("err %v", err)
	}
	noPNGWritten(t, sb, tc)
}
