package shader

import (
	"math"
	"strings"
	"testing"
)

func TestWrapKeepsLineNumbersAndStripsVersion(t *testing.T) {
	src := "#version 300 es\nvoid mainImage(out vec4 c, in vec2 p) {\n  c = vec4(1.0);\n}"
	w := Wrap(src)
	if !strings.HasPrefix(w, "#version 300 es\n") {
		t.Fatalf("wrapped source must start with the version line:\n%s", w)
	}
	if strings.Count(w, "#version") != 1 {
		t.Fatalf("the file's #version line must be blanked:\n%s", w)
	}
	i := strings.Index(w, "#line 1 0\n")
	j := strings.Index(w, "\n#line 1 1\n")
	if i < 0 || j < 0 || j < i {
		t.Fatalf("missing #line markers:\n%s", w)
	}
	body := w[i+len("#line 1 0\n") : j]
	lines := strings.Split(body, "\n")
	if len(lines) != 4 || lines[0] != "" || lines[2] != "  c = vec4(1.0);" {
		t.Fatalf("user lines not preserved one to one: %q", lines)
	}
	if !strings.Contains(w[j:], "mainImage(ratchetColor, gl_FragCoord.xy)") {
		t.Fatalf("wrapper main missing:\n%s", w[j:])
	}
	for _, u := range []string{"uniform vec3 iResolution;", "uniform float iTime;", "uniform int iFrame;", "uniform vec4 iMouse;", "uniform float iTimeDelta;", "uniform float iFrameRate;", "uniform vec4 iDate;", "precision highp float;"} {
		if !strings.Contains(WrapperPrefix(), u) {
			t.Errorf("prefix lacks %q", u)
		}
	}
}

func TestMapLog(t *testing.T) {
	src := "void mainImage(out vec4 c, in vec2 p) {\n  c = vec4(foo);\n}\n"
	log := "ERROR: 0:2: 'foo' : undeclared identifier\nERROR: 1:3: 'mainImage' : no matching overloaded function found\nERROR: 2:4: 'x' : prefix trouble\nWARNING: 0:99: far away\nERROR: 2 compilation errors.  No code generated.\n\x00"
	got := MapLog(log, "/workspace/a.frag", src)
	for _, want := range []string{
		"/workspace/a.frag:2: error: 'foo' : undeclared identifier\n     2 |   c = vec4(foo);",
		"(wrapper main(), which calls mainImage(fragColor, gl_FragCoord.xy)): error: 'mainImage'",
		"(wrapper prefix, line 4): error: 'x' : prefix trouble",
		"/workspace/a.frag: warning: far away",
		"ERROR: 2 compilation errors.  No code generated.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("mapped log lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x00") {
		t.Error("NUL kept")
	}
	if MapLog("  \x00\n", "a", src) != "" {
		t.Error("empty log should map to empty")
	}
	long := strings.Repeat("ERROR: 0:1: x\n", 5000)
	if m := MapLog(long, "a", src); len(m) > MaxLogBytes+40 {
		t.Errorf("log not capped: %d bytes", len(m))
	}
}

func TestValidateSource(t *testing.T) {
	ok := []byte("void mainImage(out vec4 c, in vec2 p) { c = vec4(1.0); }")
	if err := ValidateSource(ok); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string][]byte{
		"empty":   nil,
		"nul":     []byte("void mainImage()\x00"),
		"no main": []byte("void main() {}"),
		"big":     []byte("mainImage" + strings.Repeat(" ", MaxSourceBytes)),
	} {
		if ValidateSource(src) == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestLimits(t *testing.T) {
	if CheckDims(640, 360) != nil || CheckDims(MaxWidth, MaxHeight) != nil {
		t.Fatal("valid dims rejected")
	}
	for _, d := range [][2]int{{15, 100}, {100, 15}, {MaxWidth + 1, 100}, {100, MaxHeight + 1}} {
		if CheckDims(d[0], d[1]) == nil {
			t.Errorf("dims %v accepted", d)
		}
	}
	if CheckBudget(MaxWidth, MaxHeight, 1) != nil || CheckBudget(320, 180, MaxFrames) != nil {
		t.Fatal("valid budget rejected")
	}
	if CheckBudget(640, 360, 16) == nil || CheckBudget(100, 100, 0) == nil || CheckBudget(16, 16, MaxFrames+1) == nil {
		t.Fatal("over budget accepted")
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), MaxAbsTime * 2} {
		if CheckTime(v) == nil {
			t.Errorf("time %v accepted", v)
		}
	}
}

func TestParseTimes(t *testing.T) {
	got, err := ParseTimes(" 0, 0.5;1 2s ,-1.25")
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0, 0.5, 1, 2, -1.25}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	for _, bad := range []string{"", " , ", "1,x", "NaN", "1e9", strings.Repeat("1,", MaxFrames+1)} {
		if _, err := ParseTimes(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEvenTimes(t *testing.T) {
	got, err := EvenTimes(0, 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 0 || got[4] != 2 || got[2] != 1 {
		t.Fatalf("got %v", got)
	}
	for _, c := range []struct {
		s, e float64
		n    int
	}{{0, 2, 1}, {0, 2, MaxFrames + 1}, {2, 2, 4}, {3, 1, 4}, {math.NaN(), 1, 4}} {
		if _, err := EvenTimes(c.s, c.e, c.n); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestFormatTimeAndFrameIndex(t *testing.T) {
	for in, want := range map[float64]string{0: "0", 1.5: "1.5", 1.0 / 3: "0.333", -0.0001: "0", 2: "2", 10.25: "10.25"} {
		if got := FormatTime(in); got != want {
			t.Errorf("FormatTime(%v) = %q, want %q", in, got, want)
		}
	}
	if FrameIndex(2) != 120 || FrameIndex(0.5) != 30 {
		t.Error("FrameIndex")
	}
}
