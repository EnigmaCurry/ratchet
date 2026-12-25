package actor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/shader"
	"github.com/google/uuid"
)

// Shader tools: shader_screenshot and shader_filmstrip let a bot see a GLSL ES
// 3.00 fragment shader it wrote (Ratchet's mainImage convention, documented in
// docs/design.md and internal/shader), rendered on the CPU inside its own Pod.

const shaderConventionHint = "GLSL ES 3.00 fragment shader file defining `void mainImage(out vec4 fragColor, in vec2 fragCoord)` (Shadertoy style; no #version, no main(), no textures); it may read iResolution (vec3), iTime, iTimeDelta, iFrameRate (float), iFrame (int), iMouse (vec4, zero) and iDate (vec4)"

func shaderToolDefinitions() []model.ToolDefinition {
	return []model.ToolDefinition{
		toolDef("shader_screenshot", "Render one frame of a "+shaderConventionHint+", on the CPU inside this Pod, at iTime = time, and see it: returns the compile log (with your file's line numbers), frame statistics as text, and loads the image into your vision input. The PNG is saved under /workspace/screenshots/shaders/ (or output_path) so you can show it to the user with ![shader](/workspace/...png).", objSchema(map[string]any{
			"path":            strProp("Path to the shader file in /workspace (absolute, or relative to default_cwd)."),
			"time":            numProp("iTime in seconds (default 0)."),
			"width":           intProp(fmt.Sprintf("Frame width in pixels (%d..%d, default %d).", shader.MinDim, shader.MaxWidth, shader.DefaultWidth)),
			"height":          intProp(fmt.Sprintf("Frame height in pixels (%d..%d, default %d).", shader.MinDim, shader.MaxHeight, shader.DefaultHeight)),
			"output_path":     strProp("Optional /workspace/...png path for the saved image."),
			"timeout_seconds": intProp(fmt.Sprintf("Wall-clock limit for the render (1..%d, default %d); a shader that runs longer is killed.", shader.MaxTimeout, shader.DefaultTimeout)),
		}, "path")),
		toolDef("shader_filmstrip", "Render several moments of a "+shaderConventionHint+", on the CPU inside this Pod, side by side in one labelled image (rows of 4, each frame titled t=<seconds>s) so you can judge motion: returns the compile log, per-frame statistics and a frames differ/identical hint as text, and loads the image into your vision input. Give times, or start/end/count. Saved under /workspace/screenshots/shaders/ (or output_path).", objSchema(map[string]any{
			"path":            strProp("Path to the shader file in /workspace (absolute, or relative to default_cwd)."),
			"times":           strProp(fmt.Sprintf("Comma-separated iTime values in seconds, e.g. \"0,0.5,1,2\" (1..%d values). Overrides start/end/count.", shader.MaxFrames)),
			"start":           numProp("First iTime in seconds when times is not given (default 0)."),
			"end":             numProp("Last iTime in seconds when times is not given (default 2)."),
			"count":           intProp(fmt.Sprintf("Number of evenly spaced frames from start to end (2..%d, default %d).", shader.MaxFrames, shader.DefaultFilmCount)),
			"width":           intProp(fmt.Sprintf("Width of each frame in pixels (%d..%d, default %d).", shader.MinDim, shader.MaxWidth, shader.DefaultFilmWidth)),
			"height":          intProp(fmt.Sprintf("Height of each frame in pixels (%d..%d, default %d).", shader.MinDim, shader.MaxHeight, shader.DefaultFilmHeight)),
			"output_path":     strProp("Optional /workspace/...png path for the saved filmstrip."),
			"timeout_seconds": intProp(fmt.Sprintf("Wall-clock limit for the whole render (1..%d, default %d); a shader that runs longer is killed.", shader.MaxTimeout, shader.DefaultTimeout)),
		}, "path")),
	}
}

// shaderRequest is a validated shader tool call.
type shaderRequest struct {
	Path       string // cleaned /workspace path of the shader file
	OutPath    string // cleaned /workspace path of the PNG to write ("" = default)
	Times      []float64
	Width      int
	Height     int
	Timeout    time.Duration
	Filmstrip  bool
	OutputKind string // "screenshot" | "filmstrip"
}

// strictFloatArg reads an optional finite number.
func strictFloatArg(args map[string]any, key string, def float64) (float64, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return def, nil
	}
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case json.Number:
		x, err := n.Float64()
		if err != nil {
			return 0, fmt.Errorf("%s must be a number", key)
		}
		f = x
	case string:
		if strings.TrimSpace(n) == "" {
			return def, nil
		}
		times, err := shader.ParseTimes(n)
		if err != nil || len(times) != 1 {
			return 0, fmt.Errorf("%s must be a number", key)
		}
		f = times[0]
	default:
		return 0, fmt.Errorf("%s must be a number", key)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s must be a finite number", key)
	}
	return f, nil
}

// resolveWorkspacePath turns a tool path argument into a clean /workspace path.
func resolveWorkspacePath(raw, defaultCwd, what string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%s is required", what)
	}
	if !strings.HasPrefix(p, "/") {
		base := defaultCwd
		if base == "" {
			base = "/workspace"
		}
		p = filepath.Join(base, p)
	}
	clean := filepath.Clean(p)
	if clean == "/workspace" || !strings.HasPrefix(clean, "/workspace/") {
		return "", fmt.Errorf("%s must be a file inside /workspace", what)
	}
	return clean, nil
}

// parseShaderArgs validates the arguments of either shader tool.
func parseShaderArgs(args map[string]any, defaultCwd string, filmstrip bool) (shaderRequest, error) {
	req := shaderRequest{Filmstrip: filmstrip, OutputKind: "screenshot"}
	if filmstrip {
		req.OutputKind = "filmstrip"
	}
	var err error
	req.Path, err = resolveWorkspacePath(strArg(args, "path"), defaultCwd, "path")
	if err != nil {
		return req, err
	}
	if out := strings.TrimSpace(strArg(args, "output_path")); out != "" {
		req.OutPath, err = resolveWorkspacePath(out, defaultCwd, "output_path")
		if err != nil {
			return req, err
		}
		if req.OutPath == "/workspace/.ratchet" || strings.HasPrefix(req.OutPath, "/workspace/.ratchet/") {
			return req, fmt.Errorf("output_path must not be inside /workspace/.ratchet")
		}
		if !strings.EqualFold(filepath.Ext(req.OutPath), ".png") {
			return req, fmt.Errorf("output_path must end in .png")
		}
	}

	defW, defH := shader.DefaultWidth, shader.DefaultHeight
	if filmstrip {
		defW, defH = shader.DefaultFilmWidth, shader.DefaultFilmHeight
	}
	w, hasW, err := optionalStrictIntArg(args, "width")
	if err != nil {
		return req, err
	}
	h, hasH, err := optionalStrictIntArg(args, "height")
	if err != nil {
		return req, err
	}
	if !hasW {
		w = defW
	}
	if !hasH {
		h = defH
	}
	if err := shader.CheckDims(w, h); err != nil {
		return req, err
	}
	req.Width, req.Height = w, h

	tmo, hasTmo, err := optionalStrictIntArg(args, "timeout_seconds")
	if err != nil {
		return req, err
	}
	if !hasTmo {
		tmo = shader.DefaultTimeout
	}
	if tmo < 1 || tmo > shader.MaxTimeout {
		return req, fmt.Errorf("timeout_seconds must be between 1 and %d", shader.MaxTimeout)
	}
	req.Timeout = time.Duration(tmo) * time.Second

	if !filmstrip {
		t, err := strictFloatArg(args, "time", 0)
		if err != nil {
			return req, err
		}
		if err := shader.CheckTime(t); err != nil {
			return req, err
		}
		req.Times = []float64{t}
	} else if ts := strings.TrimSpace(strArg(args, "times")); ts != "" {
		req.Times, err = shader.ParseTimes(ts)
		if err != nil {
			return req, err
		}
	} else {
		start, err := strictFloatArg(args, "start", 0)
		if err != nil {
			return req, err
		}
		end, err := strictFloatArg(args, "end", 2)
		if err != nil {
			return req, err
		}
		count, hasCount, err := optionalStrictIntArg(args, "count")
		if err != nil {
			return req, err
		}
		if !hasCount {
			count = shader.DefaultFilmCount
		}
		req.Times, err = shader.EvenTimes(start, end, count)
		if err != nil {
			return req, err
		}
	}
	if err := shader.CheckBudget(req.Width, req.Height, len(req.Times)); err != nil {
		return req, err
	}
	return req, nil
}

// shaderOutputPath is where the rendered PNG is saved when output_path is not
// given: /workspace/screenshots/shaders/<file stem>-<UTC stamp>-<suffix>-<kind>.png.
func shaderOutputPath(req shaderRequest, now time.Time, suffix string) string {
	if req.OutPath != "" {
		return req.OutPath
	}
	stem := strings.TrimSuffix(filepath.Base(req.Path), filepath.Ext(req.Path))
	var b strings.Builder
	for _, r := range stem {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	name := strings.Trim(b.String(), ".")
	if name == "" {
		name = "shader"
	}
	kind := "filmstrip"
	if !req.Filmstrip {
		kind = "t" + shader.FormatTime(req.Times[0])
	}
	// Milliseconds plus a random suffix keep two calls in one step (or one
	// second) from writing, and showing, the same file.
	return fmt.Sprintf("/workspace/screenshots/shaders/%s-%s-%s-%s.png", name, now.UTC().Format("20060102-150405.000"), suffix, kind)
}

func (e *Engine) toolShaderScreenshot(tc *toolCtx, args map[string]any) (string, error) {
	return e.runShaderTool(tc, args, false)
}

func (e *Engine) toolShaderFilmstrip(tc *toolCtx, args map[string]any) (string, error) {
	return e.runShaderTool(tc, args, true)
}

func (e *Engine) runShaderTool(tc *toolCtx, args map[string]any, filmstrip bool) (string, error) {
	if e.isPodLocked(tc.pod) {
		return "", model.ErrPodLocked
	}
	req, err := parseShaderArgs(args, tc.bot.DefaultCwd, filmstrip)
	if err != nil {
		return "", err
	}
	if req.OutPath != "" {
		if err := e.refuseProtectedOutput(tc, req.OutPath); err != nil {
			return "", err
		}
	}
	renderer, ok := e.deps.Sandbox.(model.ShaderRenderer)
	if !ok {
		return "", fmt.Errorf("shader rendering is not available on this server")
	}

	// The file must resolve (symlinks included) inside /workspace.
	st, err := e.deps.Sandbox.StatWorkspaceFile(tc.ctx, tc.pod, req.Path)
	if err != nil {
		return "", err
	}
	if st.IsDir {
		return "", fmt.Errorf("%s is a directory, not a shader file", req.Path)
	}
	if st.Size > shader.MaxSourceBytes {
		return "", fmt.Errorf("shader file is %d bytes; the limit is %d", st.Size, shader.MaxSourceBytes)
	}
	srcBytes, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, st.Path, shader.MaxSourceBytes)
	if err != nil {
		return "", err
	}
	if err := shader.ValidateSource(srcBytes); err != nil {
		return "", err
	}
	src := string(srcBytes)
	page, err := shader.BuildPage(shader.Wrap(src), req.Width, req.Height, req.Times)
	if err != nil {
		return "", err
	}

	started := time.Now()
	dump, err := renderer.RenderShaderPage(tc.ctx, tc.pod, page, req.Timeout, shader.MaxOutputBytes(req.Width, req.Height, len(req.Times)))
	wall := time.Since(started)
	if err != nil {
		if errors.Is(err, model.ErrShaderTimeout) {
			return "", fmt.Errorf("the render of %s did not finish within %s and was killed (an endless or very slow loop? try fewer frames, a smaller size, or a larger timeout_seconds up to %d)", req.Path, req.Timeout, shader.MaxTimeout)
		}
		return "", err
	}
	res, err := shader.ParseResult(dump, req.Width, req.Height)
	if err != nil {
		return "", err
	}
	if !res.Compiled && res.Stage == "compile" {
		log := shader.MapLog(res.CompileLog, req.Path, src)
		if log == "" {
			log = "(the compiler gave no message)"
		}
		return "", fmt.Errorf("%s did not compile (no image):\n%s", req.Path, log)
	}
	if res.Compiled && !res.Linked && res.Stage == "link" {
		return "", fmt.Errorf("%s did not link (no image):\n%s", req.Path, shader.MapLog(res.LinkLog, req.Path, src))
	}
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = "unknown failure"
		}
		return "", fmt.Errorf("rendering %s failed at the %s stage: %s", req.Path, res.Stage, msg)
	}
	// Fail safe: only a software renderer may have drawn this untrusted
	// shader. The flags force ANGLE on SwiftShader; if Chromium ever picks
	// anything else, refuse the result rather than trust it.
	if !strings.Contains(res.Renderer, "SwiftShader") {
		return "", fmt.Errorf("refusing the render of %s: the renderer reported %q, not the SwiftShader software renderer this tool requires", req.Path, res.Renderer)
	}
	if len(res.Frames) != len(req.Times) {
		return "", fmt.Errorf("the renderer returned %d frames, want %d", len(res.Frames), len(req.Times))
	}

	var img image.Image
	if filmstrip {
		img = shader.Filmstrip(res.Frames)
	} else {
		img = res.Frames[0].Image
	}
	var pngBuf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pngBuf, img); err != nil {
		return "", fmt.Errorf("encode PNG: %w", err)
	}
	outPath := shaderOutputPath(req, time.Now(), uuid.NewString()[:6])
	if _, err := e.deps.Sandbox.WriteWorkspaceFile(tc.ctx, tc.pod, outPath, bytes.NewReader(pngBuf.Bytes())); err != nil {
		return "", err
	}
	e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{outPath}, "shader_"+req.OutputKind)

	b := img.Bounds()
	var out strings.Builder
	if filmstrip {
		cols, rows := shader.FilmLayout(len(res.Frames))
		fmt.Fprintf(&out, "Rendered %d frames of %s at %dx%d each into a %dx%d filmstrip (%d columns x %d rows, labelled t=<seconds>s).\n", len(res.Frames), req.Path, req.Width, req.Height, b.Dx(), b.Dy(), cols, rows)
	} else {
		fmt.Fprintf(&out, "Rendered %s at iTime=%s (%dx%d).\n", req.Path, shader.FormatTime(req.Times[0]), req.Width, req.Height)
	}
	fmt.Fprintf(&out, "Saved: %s (%d bytes). Show it to the user with ![%s](%s).\n", outPath, pngBuf.Len(), filepath.Base(req.Path), outPath)
	fmt.Fprintf(&out, "Renderer: %s (CPU, in this Pod); total %.1fs.\n", res.Renderer, wall.Seconds())
	if log := shader.MapLog(res.CompileLog, req.Path, src); log != "" {
		out.WriteString("Compiler messages:\n" + log + "\n")
	}
	out.WriteString("Statistics (colours 0..1; contrast is the standard deviation of luma):\n")
	out.WriteString(shader.Report(res.Frames) + "\n")

	// Vision: hand the same PNG to the model, as view_image does.
	note := e.addShaderVisionImage(tc, outPath, pngBuf.Bytes())
	out.WriteString(note)
	return strings.TrimRight(out.String(), "\n"), nil
}

// addShaderVisionImage queues the rendered PNG for the model's vision input,
// respecting view_image's per-step budget.
func (e *Engine) addShaderVisionImage(tc *toolCtx, path string, pngBytes []byte) string {
	if len(pngBytes) > maxViewImageBytes {
		return "The image is larger than the 10 MiB vision limit and was not loaded; render a smaller size to see it."
	}
	entry := viewedWorkspaceImage{
		Path:    path,
		MIME:    "image/png",
		Size:    len(pngBytes),
		DataURL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
	}
	// The same path written again this step (a reused output_path) holds the
	// new picture now: replace the queued one so image and statistics agree.
	for i := range tc.viewedImages {
		if tc.viewedImages[i].Path == path {
			tc.viewedImages[i] = entry
			return "The image is loaded into your vision input (replacing the earlier picture at this path)."
		}
	}
	if len(tc.viewedImages) >= maxVisionImagesPerPrompt {
		return fmt.Sprintf("Not loaded into vision: %d images are already loaded this step; call view_image on %s next step to see it.", maxVisionImagesPerPrompt, path)
	}
	tc.viewedImages = append(tc.viewedImages, entry)
	return "The image is loaded into your vision input."
}
