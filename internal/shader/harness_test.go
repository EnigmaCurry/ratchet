package shader

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func decodeConfig(t *testing.T, page []byte) harnessConfig {
	t.Helper()
	m := regexp.MustCompile(`<script id="ratchet-shader-config" type="text/plain">([^<]*)</script>`).FindSubmatch(page)
	if m == nil {
		t.Fatalf("no config in page")
	}
	raw, err := base64.StdEncoding.DecodeString(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	var c harnessConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBuildPageEmbedsConfigSafely(t *testing.T) {
	src := "void mainImage(out vec4 c, in vec2 p) { c = vec4(1.0); } // </script><pre id=\"ratchet-shader-result\">"
	page, err := BuildPage(Wrap(src), 320, 180, []float64{0, 1.5})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(page), "</script><pre") || strings.Count(string(page), resultOpen) != 0 {
		t.Fatal("shader source reached the page unencoded")
	}
	c := decodeConfig(t, page)
	if c.Width != 320 || c.Height != 180 || len(c.Times) != 2 || c.Times[1] != 1.5 || c.FrameRate != 60 || c.Fragment != Wrap(src) {
		t.Fatalf("config %+v", c)
	}
	if _, err := BuildPage("x", 8, 8, []float64{0}); err == nil {
		t.Error("tiny frame accepted")
	}
	if _, err := BuildPage("x", 640, 360, make([]float64, 16)); err == nil {
		t.Error("over budget accepted")
	}
}

// fakeDump builds what the harness prints for frames of w x h whose pixel at
// WebGL row y (bottom first) column x is colour(i, x, y).
func fakeDump(w, h int, times []float64, colour func(i, x, y int) [3]byte) []byte {
	var b strings.Builder
	b.WriteString(`<html><body><script id="ratchet-shader-config" type="text/plain">eyJ9</script>`)
	var frames []harnessFrame
	for i, tm := range times {
		px := make([]byte, 0, w*h*3)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := colour(i, x, y)
				px = append(px, c[:]...)
			}
		}
		fmt.Fprintf(&b, frameOpen+"%s</pre>", i, base64.StdEncoding.EncodeToString(px))
		frames = append(frames, harnessFrame{Time: tm, MS: 3})
	}
	raw, _ := json.Marshal(harnessOut{OK: true, Renderer: "SwiftShader", Compiled: true, Linked: true, Frames: frames})
	b.WriteString(resultOpen + base64.StdEncoding.EncodeToString(raw) + resultClose + "</body></html>")
	return []byte(b.String())
}

func TestParseResultFlipsRows(t *testing.T) {
	dump := fakeDump(4, 3, []float64{0, 1}, func(i, x, y int) [3]byte { return [3]byte{byte(x), byte(y), byte(i)} })
	res, err := ParseResult(dump, 4, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || len(res.Frames) != 2 || res.Renderer != "SwiftShader" {
		t.Fatalf("%+v", res)
	}
	// Image row 0 (top) is WebGL row 2.
	if c := res.Frames[1].Image.NRGBAAt(3, 0); c.R != 3 || c.G != 2 || c.B != 1 || c.A != 255 {
		t.Fatalf("top-right of frame 1 = %v", c)
	}
	if c := res.Frames[0].Image.NRGBAAt(0, 2); c.R != 0 || c.G != 0 || c.B != 0 {
		t.Fatalf("bottom-left = %v", c)
	}
	if _, err := ParseResult(dump, 5, 3); err == nil {
		t.Error("wrong size accepted")
	}
	if _, err := ParseResult([]byte("<html></html>"), 4, 3); err == nil {
		t.Error("missing result accepted")
	}
	missing := strings.Replace(string(dump), fmt.Sprintf(frameOpen, 1), "<pre>", 1)
	if _, err := ParseResult([]byte(missing), 4, 3); err == nil {
		t.Error("missing frame accepted")
	}
}

func TestParseResultCompileFailure(t *testing.T) {
	raw, _ := json.Marshal(harnessOut{Stage: "compile", CompileLog: "ERROR: 0:1: x"})
	res, err := ParseResult([]byte(resultOpen+base64.StdEncoding.EncodeToString(raw)+resultClose), 4, 4)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Compiled || res.Stage != "compile" || len(res.Frames) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestMaxOutputBytesCoversFullBudget(t *testing.T) {
	if n := MaxOutputBytes(MaxWidth, MaxHeight, 1); n < MaxWidth*MaxHeight*4 || n > 16<<20 {
		t.Fatalf("MaxOutputBytes = %d", n)
	}
}
