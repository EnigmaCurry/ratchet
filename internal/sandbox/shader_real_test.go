package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/shader"
)

// Real rendering checks of the shader tools' renderer: shaderRenderScript run
// in a throwaway container made like the sandbox image (debian:trixie-slim and
// Playwright's Chromium headless shell, installed the same way), with no GPU
// device and no network. Skipped under -short, without podman/docker, or when
// the image cannot be built (no network). The image is kept as a cache.

const shaderTestImage = "localhost/ratchet-shadertest:trixie"

const shaderTestContainerfile = `FROM docker.io/library/debian:trixie-slim
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates nodejs npm procps python3 coreutils util-linux && rm -rf /var/lib/apt/lists/*
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser
RUN mkdir -p /opt/ratchet-browser \
    && PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser npx --yes playwright@1.58.2 install --with-deps chromium \
    && CHROME_PATH="$(find /opt/ratchet-browser -type f \( -name chrome-headless-shell -o -name headless_shell \) -perm -111 | sort | head -n 1)" \
    && if [ -z "$CHROME_PATH" ]; then CHROME_PATH="$(find /opt/ratchet-browser -type f -name chrome -perm -111 | sort | head -n 1)"; fi \
    && test -n "$CHROME_PATH" \
    && ln -sf "$CHROME_PATH" /usr/local/bin/ratchet-chromium \
    && chmod -R a+rX /opt/ratchet-browser \
    && rm -rf /root/.npm /root/.cache /tmp/* /var/lib/apt/lists/*
RUN groupadd -g 1000 ratchet && useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet && mkdir -p /workspace/home && chown -R 1000:1000 /workspace
USER 1000:1000
WORKDIR /workspace
`

type shaderBox struct {
	t   *testing.T
	rt  string
	ctr string
}

func newShaderBox(t *testing.T) *shaderBox {
	t.Helper()
	if testing.Short() {
		t.Skip("real shader render test skipped with -short")
	}
	rt := containerRuntime()
	if rt == "" {
		t.Skip("neither podman nor docker is available")
	}
	if exec.Command(rt, "image", "inspect", shaderTestImage).Run() != nil {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(shaderTestContainerfile), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(rt, "build", "-t", shaderTestImage, "-f", filepath.Join(dir, "Containerfile"), dir).CombinedOutput()
		if err != nil {
			t.Skipf("cannot build %s (%v): %s", shaderTestImage, err, lastLines(out, 5))
		}
	}
	name := "ratchet-shadertest-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// No --device, no added capabilities, no network. --init gives the box
	// an init that reaps orphans, as tini does in real Pods.
	if out, err := exec.Command(rt, "run", "-d", "--rm", "--init", "--network", "none", "--name", name, shaderTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("%s run: %v: %s", rt, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(rt, "rm", "-f", "-t", "0", name).Run() })
	return &shaderBox{t: t, rt: rt, ctr: name}
}

// render runs shaderRenderScript with page on stdin, as RenderShaderPage does.
func (b *shaderBox) render(page []byte, timeoutSecs int) (stdout []byte, stderr string, code int, elapsed time.Duration) {
	b.t.Helper()
	args := append([]string{"exec", "-i", "-e", "PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser", b.ctr}, shaderRenderCmd(timeoutSecs)...)
	var so, se bytes.Buffer
	cmd := exec.Command(b.rt, args...)
	cmd.Stdin = bytes.NewReader(page)
	cmd.Stdout = &so
	cmd.Stderr = &se
	start := time.Now()
	err := cmd.Run()
	elapsed = time.Since(start)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return so.Bytes(), se.String(), ee.ExitCode(), elapsed
	}
	if err != nil {
		b.t.Fatalf("exec: %v", err)
	}
	return so.Bytes(), se.String(), 0, elapsed
}

func (b *shaderBox) sh(script string) string {
	b.t.Helper()
	out, err := exec.Command(b.rt, "exec", b.ctr, "sh", "-c", script).CombinedOutput()
	if err != nil {
		b.t.Fatalf("exec %q: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// leftoverScript counts render processes (by name or arguments, headless_shell
// included) and zombies still in the box, and the render directories.
const leftoverScript = `ps -eo pid=,ppid=,stat=,comm=,args= | awk -v me=$$ '$1 != me && $2 != me && ($3 ~ /Z/ || /headless_shell|chrom|ratchet-shader/) { n++ } END { printf "%d ", n+0 }'
ls -d /dev/shm/ratchet-shader.* /tmp/ratchet-shader.* 2>/dev/null | wc -l`

// assertNoLeftovers fails unless every render process has exited and been
// reaped and every render directory is gone (allowing the init a moment).
func (b *shaderBox) assertNoLeftovers() {
	b.t.Helper()
	got := ""
	for i := 0; i < 40; i++ {
		if got = b.sh(leftoverScript); got == "0 0" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.t.Fatalf("left behind (processes dirs) = %s:\n%s\n%s", got, b.sh(`ps -eo pid,stat,comm,args`), b.sh(`ls -la /dev/shm /tmp`))
}

func (b *shaderBox) mustRender(src string, w, h int, times []float64) (shader.Result, time.Duration) {
	b.t.Helper()
	page, err := shader.BuildPage(shader.Wrap(src), w, h, times)
	if err != nil {
		b.t.Fatal(err)
	}
	out, stderr, code, elapsed := b.render(page, 30)
	if code != 0 {
		b.t.Fatalf("render exit %d: %s", code, stderr)
	}
	if len(out) > shader.MaxOutputBytes(w, h, len(times)) {
		b.t.Fatalf("output %d bytes exceeds the limit %d", len(out), shader.MaxOutputBytes(w, h, len(times)))
	}
	res, err := shader.ParseResult(out, w, h)
	if err != nil {
		b.t.Fatal(err)
	}
	return res, elapsed
}

const knownShader = `// colours a test can predict exactly
void mainImage(out vec4 fragColor, in vec2 fragCoord) {
    vec2 uv = fragCoord / iResolution.xy;
    float r = step(0.5, uv.x);          // right half red
    float b = step(0.5, uv.y);          // top half blue (fragCoord.y grows upward)
    float g = iTime * 0.5;              // 0 at t=0, 1 at t=2
    float f = float(iFrame) / 255.0;    // iFrame = 120 at t=2
    fragColor = vec4(r, g, b, 0.0);     // alpha is ignored
    if (fragCoord.x < 1.0 && fragCoord.y < 1.0) fragColor = vec4(f, iResolution.x / 1000.0, iResolution.y / 1000.0, 1.0);
}
`

const marchShader = `float map(vec3 p) { vec3 q = mod(p, 2.0) - 1.0; return min(length(q) - 0.4, p.y + 1.0); }
vec3 nrm(vec3 p) {
    vec2 e = vec2(1e-3, 0.0);
    return normalize(vec3(map(p + e.xyy) - map(p - e.xyy), map(p + e.yxy) - map(p - e.yxy), map(p + e.yyx) - map(p - e.yyx)));
}
void mainImage(out vec4 fragColor, in vec2 fragCoord) {
    vec2 uv = (fragCoord - 0.5 * iResolution.xy) / iResolution.y;
    vec3 ro = vec3(0.0, 0.0, iTime), rd = normalize(vec3(uv, 1.0));
    float t = 0.0;
    for (int i = 0; i < 200; i++) { float d = map(ro + rd * t); if (d < 1e-4 || t > 100.0) break; t += d; }
    vec3 col = vec3(0.0);
    if (t < 100.0) {
        vec3 p = ro + rd * t; vec3 n = nrm(p);
        float sh = 1.0, s = 0.02;
        for (int k = 0; k < 64; k++) {
            float h = map(p + n * 0.01 + normalize(vec3(1.0, 2.0, -1.0)) * s);
            sh = min(sh, 8.0 * h / s); s += clamp(h, 0.01, 0.2); if (s > 10.0) break;
        }
        col = (0.5 + 0.5 * n) * max(sh, 0.1) * exp(-0.05 * t);
    }
    fragColor = vec4(col, 1.0);
}
`

func TestShaderRenderReal(t *testing.T) {
	b := newShaderBox(t)
	if got := b.sh(`ls /dev/dri 2>/dev/null | wc -l`); got != "0" {
		t.Fatalf("test container has a GPU device: /dev/dri has %s entries", got)
	}

	t.Run("known colours at two times", func(t *testing.T) {
		const w, h = 64, 32
		res, elapsed := b.mustRender(knownShader, w, h, []float64{0, 2})
		t.Logf("renderer: %s (%s), %s", res.Renderer, res.Version, elapsed)
		if !strings.Contains(res.Renderer, "SwiftShader") {
			t.Fatalf("renderer is not SwiftShader (software): %q", res.Renderer)
		}
		if !res.OK || len(res.Frames) != 2 {
			t.Fatalf("result not ok: %+v", res)
		}
		b.assertNoLeftovers()
		check := func(f shader.Frame, x, y int, want [3]uint8) {
			t.Helper()
			c := f.Image.NRGBAAt(x, y)
			if [3]uint8{c.R, c.G, c.B} != want || c.A != 255 {
				t.Errorf("t=%v pixel (%d,%d) = %v, want rgb %v alpha 255", f.Time, x, y, c, want)
			}
		}
		// Image rows run top-down: (5,5) is top-left, so blue (top half) and not red.
		check(res.Frames[0], 5, 5, [3]uint8{0, 0, 255})
		check(res.Frames[0], w-5, 5, [3]uint8{255, 0, 255})
		check(res.Frames[0], w-5, h-5, [3]uint8{255, 0, 0})
		check(res.Frames[1], 5, h-5, [3]uint8{0, 255, 0})
		check(res.Frames[1], w-5, h-5, [3]uint8{255, 255, 0})
		// Bottom-left pixel (fragCoord 0.5,0.5): iFrame and iResolution.
		check(res.Frames[0], 0, h-1, [3]uint8{0, 16, 8})   // 64/1000*255=16.3, 32/1000*255=8.2
		check(res.Frames[1], 0, h-1, [3]uint8{120, 16, 8}) // iFrame = 120 at t=2
	})

	t.Run("compile error maps to the file's lines", func(t *testing.T) {
		src := "#version 300 es\nvoid mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  vec2 uv = fragCoord / iResolution.xy;\n  fragColor = vec4(uv, foo, 1.0);\n}\n"
		res, _ := b.mustRender(src, 32, 32, []float64{0})
		if res.Compiled || res.Stage != "compile" || len(res.Frames) != 0 {
			t.Fatalf("expected a compile failure with no frames: %+v", res)
		}
		log := shader.MapLog(res.CompileLog, "/workspace/bad.frag", src)
		t.Logf("mapped log:\n%s", log)
		if !strings.Contains(log, "/workspace/bad.frag:4: error:") || !strings.Contains(log, "'foo'") || !strings.Contains(log, "4 |   fragColor = vec4(uv, foo, 1.0);") {
			t.Fatalf("log not mapped to line 4: %q (raw %q)", log, res.CompileLog)
		}
	})

	t.Run("missing mainImage names the wrapper", func(t *testing.T) {
		src := "void mainImage(out vec4 c) { c = vec4(1.0); }\n"
		res, _ := b.mustRender(src, 32, 32, []float64{0})
		log := shader.MapLog(res.CompileLog, "x.frag", src)
		if res.Compiled || !strings.Contains(log, "wrapper main()") {
			t.Fatalf("expected a wrapper main() message, got %q", log)
		}
	})

	t.Run("endless loop is killed at the timeout", func(t *testing.T) {
		src := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  float a = 0.0;\n  for (int i = 0; i >= 0; i++) { a += sin(float(i) + fragCoord.x); if (a > 1e30) break; }\n  fragColor = vec4(a);\n}\n"
		page, err := shader.BuildPage(shader.Wrap(src), 640, 360, []float64{0})
		if err != nil {
			t.Fatal(err)
		}
		const tmo = 3
		_, stderr, code, elapsed := b.render(page, tmo)
		t.Logf("exit %d after %s", code, elapsed)
		if err := shaderExitError(code, elapsed, tmo*time.Second, stderr); !errors.Is(err, model.ErrShaderTimeout) {
			t.Fatalf("want timeout, got exit %d (%v) after %s", code, err, elapsed)
		}
		if elapsed > (tmo+shaderKillGrace+5)*time.Second {
			t.Fatalf("render took %s, longer than timeout+grace", elapsed)
		}
		// Nothing is left running, and the private directory is gone.
		b.assertNoLeftovers()
	})

	t.Run("no writable shm refuses", func(t *testing.T) {
		page, _ := shader.BuildPage(shader.Wrap(knownShader), 32, 32, []float64{0})
		args := append([]string{"exec", "-i", "-e", "RATCHET_SHADER_SHM=/proc/self", b.ctr}, shaderRenderCmd(10)...)
		cmd := exec.Command(b.rt, args...)
		cmd.Stdin = bytes.NewReader(page)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 91 {
			t.Fatalf("want exit 91, got %v: %s", err, out)
		}
		if left := b.sh(`ls -d /tmp/ratchet-shader.* 2>/dev/null | wc -l`); left != "0" {
			t.Fatal("fell back to /tmp")
		}
	})

	t.Run("filmstrip frames differ for an animated shader", func(t *testing.T) {
		times, _ := shader.EvenTimes(0, 2, 8)
		res, elapsed := b.mustRender(marchShader, 320, 180, times)
		t.Logf("ray-marcher filmstrip 8x320x180: %s", elapsed)
		_, summary := shader.MotionSummary(res.Frames)
		if !strings.Contains(summary, "every frame differs") {
			t.Fatalf("frames should all differ: %s", summary)
		}
		strip := shader.Filmstrip(res.Frames)
		if strip.Bounds().Dx() != shader.FilmGap+4*(320+shader.FilmGap) {
			t.Fatalf("filmstrip width %d", strip.Bounds().Dx())
		}
		t.Logf("stats:\n%s", shader.Report(res.Frames))
	})

	t.Run("through the Docker exec API", func(t *testing.T) {
		// RenderShaderPage's exec path (stdin page, streamed and capped stdout,
		// exit mapping) against podman's Docker-compatible API.
		if b.rt != "podman" {
			t.Skip("needs podman system service")
		}
		tmp := t.TempDir()
		// Podman's API exec defaults to exit_command_delay=300 (five minutes) so
		// late exec-inspect calls still find the session, leaving two conmon
		// processes per exec sleeping long after the container is removed.
		// StartExecStream inspects immediately on stream EOF, so a 5s delay is
		// plenty and lets conmon clean up each exec session before teardown.
		conf := filepath.Join(tmp, "containers.conf")
		if err := os.WriteFile(conf, []byte("[engine]\nexit_command_delay = 5\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(tmp, "podman.sock")
		svc := exec.Command("podman", "system", "service", "--time=0", "unix://"+sock)
		svc.Env = append(os.Environ(), "CONTAINERS_CONF_OVERRIDE="+conf)
		if err := svc.Start(); err != nil {
			t.Skipf("podman system service: %v", err)
		}
		var dc *DockerClient
		t.Cleanup(func() {
			if dc != nil {
				dc.transport.CloseIdleConnections()
			}
			stopCmdGracefully(svc, 5*time.Second)
			drainPodmanExecSessions(t, b.ctr, 15*time.Second)
		})
		for i := 0; i < 100; i++ {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		var err error
		dc, err = NewDockerClient("unix://" + sock)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		page, _ := shader.BuildPage(shader.Wrap(knownShader), 64, 32, []float64{2})
		out, err := renderShaderInContainer(ctx, dc, b.ctr, page, 20, shader.MaxOutputBytes(64, 32, 1))
		if err != nil {
			t.Fatal(err)
		}
		res, err := shader.ParseResult(out, 64, 32)
		if err != nil || !res.OK {
			t.Fatalf("%v %+v", err, res)
		}
		if c := res.Frames[0].Image.NRGBAAt(60, 30); c.R != 255 || c.G != 255 || c.B != 0 {
			t.Fatalf("pixel %v", c)
		}
		if _, err := renderShaderInContainer(ctx, dc, b.ctr, page, 20, 1000); err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("output cap not enforced: %v", err)
		}
		loop := "void mainImage(out vec4 c, in vec2 p) { float a = 0.0; for (int i = 0; i >= 0; i++) { a += sin(float(i) + p.x); if (a > 1e30) break; } c = vec4(a); }\n"
		lp, _ := shader.BuildPage(shader.Wrap(loop), 320, 180, []float64{0})
		start := time.Now()
		if _, err := renderShaderInContainer(ctx, dc, b.ctr, lp, 2, shader.MaxOutputBytes(320, 180, 1)); !errors.Is(err, model.ErrShaderTimeout) {
			t.Fatalf("want ErrShaderTimeout, got %v", err)
		}
		t.Logf("endless loop through the API: ErrShaderTimeout after %s", time.Since(start))
		b.assertNoLeftovers()
	})

	t.Run("timings", func(t *testing.T) {
		simple := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  vec2 uv = fragCoord / iResolution.xy;\n  fragColor = vec4(uv, 0.5 + 0.5 * sin(iTime), 1.0);\n}\n"
		res, el := b.mustRender(simple, 640, 360, []float64{1})
		t.Logf("simple 640x360: total %s, draw %.0f ms", el, res.Frames[0].MS)
		res, el = b.mustRender(marchShader, 640, 360, []float64{1})
		t.Logf("ray-marcher 640x360: total %s, draw %.0f ms", el, res.Frames[0].MS)
		times, _ := shader.EvenTimes(0, 2, 8)
		res, el = b.mustRender(marchShader, 640, 360, times)
		ms := 0.0
		for _, f := range res.Frames {
			ms += f.MS
		}
		t.Logf("ray-marcher filmstrip 8x640x360: total %s, draws %.0f ms", el, ms)
	})
}

// stopCmdGracefully asks cmd to exit with SIGTERM and waits up to timeout
// before falling back to SIGKILL.
func stopCmdGracefully(cmd *exec.Cmd, timeout time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
	}
}

// drainPodmanExecSessions waits for every API exec conmon for ctr to finish its
// exit-command cleanup and exit, and removes any stopped exec sessions still
// recorded on ctr before the container itself is removed.
func drainPodmanExecSessions(t *testing.T, ctr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	cleaned := false
	for {
		if !hasExecConmon(ctr) {
			ids := podmanExecIDs(ctr)
			if len(ids) == 0 {
				return
			}
			if cleaned {
				for _, id := range ids {
					_ = exec.Command("podman", "container", "cleanup", "--stopped-only", "--rm", "--exec", id, ctr).Run()
				}
			}
			cleaned = true
		}
		if time.Now().After(deadline) {
			t.Errorf("podman exec sessions for %s did not clean up within %s (conmon=%v, execIDs=%v)",
				ctr, timeout, hasExecConmon(ctr), podmanExecIDs(ctr))
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func podmanExecIDs(ctr string) []string {
	out, err := exec.Command("podman", "container", "inspect", "--format", "{{range .ExecIDs}}{{.}}\n{{end}}", ctr).Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func hasExecConmon(ctr string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid := ent.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", pid, "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if filepath.Base(args[0]) != "conmon" {
			continue
		}
		var matchName, isExec bool
		for i := 1; i < len(args); i++ {
			switch {
			case args[i] == "-e" || args[i] == "--exec":
				isExec = true
			case args[i] == "-n" || args[i] == "--name":
				if i+1 < len(args) && args[i+1] == ctr {
					matchName = true
					i++
				}
			case strings.HasPrefix(args[i], "--name="):
				if strings.TrimPrefix(args[i], "--name=") == ctr {
					matchName = true
				}
			}
		}
		if matchName && isExec {
			return true
		}
	}
	return false
}
