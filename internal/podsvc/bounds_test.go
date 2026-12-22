package podsvc

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// measure runs f and reports process CPU time (falling back to wall time on
// non-Unix platforms) and bytes allocated. Using process CPU time isolates
// work-bound assertions from OS scheduler preemption under parallel host load.
func measure(f func() error) (time.Duration, uint64, error) {
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	a0 := ms.TotalAlloc
	c0, hasCPU := procCPUTime()
	start := time.Now()
	err := f()
	var d time.Duration
	if hasCPU {
		if c1, ok := procCPUTime(); ok && c1 >= c0 {
			d = c1 - c0
		} else {
			d = time.Since(start)
		}
	} else {
		d = time.Since(start)
	}
	runtime.ReadMemStats(&ms)
	return d, ms.TotalAlloc - a0, err
}

// calibrateDecodeUnit measures the mean process CPU time to decode a small
// 512-key inline table on the current machine and build flags (including
// -race). Using the same key-lookup path as the worst-case hostile inputs
// makes the resulting work unit invariant to machine speed, -race
// instrumentation overhead (~30x on tight map/slice loops), and host CPU load.
func calibrateDecodeUnit() time.Duration {
	const reps = 4
	data := []byte(siblings("x = {\n", 8192, 512))
	var warm rawFile
	_, _ = decodeFile(data, &warm)
	d, _, _ := measure(func() error {
		for i := 0; i < reps; i++ {
			var raw rawFile
			_, _ = decodeFile(data, &raw)
		}
		return nil
	})
	unit := d / reps
	if unit < 250*time.Microsecond {
		unit = 250 * time.Microsecond
	}
	return unit
}

func fill(max int, gen func(i int) string) string {
	var b strings.Builder
	for i := 0; ; i++ {
		s := gen(i)
		if b.Len()+len(s) > max {
			return b.String()
		}
		b.WriteString(s)
	}
}

// quoteOddities are string forms a lexer-imitating pre-pass can get wrong.
// Each is followed, on the same line, by a long dotted key.
var quoteOddities = []string{
	`'''q''''`, `"""q""""`, `"""q"""""`, `'''q'''''`, `"a\"b"`, `'a\'`, `"a\\"`,
	`'a"b'`, `"a'b"`, `"""a\` + "\n" + `b"""`, `'#'`, `"#"`, `'''`, `"""`, `"unterminated`,
}

func hostileInputs() map[string]string {
	const n = MaxFileBytes
	long := func(parts int) string { return "c" + strings.Repeat(".c", parts) + ".b = 1" }
	in := map[string]string{
		// The first checker's inputs: quadratic in key parts in the old decoder.
		"header 32k parts": "[" + strings.Repeat("a.", 32000) + "a]",
		"dotted key 16k":   "x" + strings.Repeat(".a", 16000) + " = 1",
		"dotted key 32k":   "x" + strings.Repeat(".a", 32700) + " = 1",
		// The second checker's bypass: a multi-line string closed with extra
		// quotes hid the rest of the line from the old pre-pass.
		"bypass ''' 8k":    "x = { a = '''q'''', " + long(8000) + " }\n",
		"bypass \"\"\" 8k": "x = { a = \"\"\"q\"\"\"\", " + long(8000) + " }\n",
		"bypass ''' 32k":   "x = { a = '''q'''', " + long(32000) + " }\n",
		// Nesting on one line and across lines.
		"inline nest 1 line": "x=" + strings.Repeat("{a=", n/3) + "1" + strings.Repeat("}", n/3) + "\n",
		"inline nest lines":  "x={\n" + strings.Repeat("a={\n", n/4-2) + "b=1" + strings.Repeat("}", n/4-1) + "\n",
		"array nest lines":   "x=" + strings.Repeat("[\n", n/3) + strings.Repeat("]", n/3) + "\n",
		"aot of inline nest": "x=" + strings.Repeat("[{a=", n/5) + "1" + strings.Repeat("}]", n/5) + "\n",
		"one huge line":      "x = \"" + strings.Repeat("a", n-10) + "\"\n",
		"many lines":         strings.Repeat("\n", n),
		"bare cr":            "a = 1\rb.c.d = 2\n",
		// Accepted by the line limits, at the size cap: must stay cheap.
		"many 64-dot keys":       fill(n, func(i int) string { return fmt.Sprintf("k%d%s = 1\n", i, strings.Repeat(".a", MaxDotsPerLine)) }),
		"many 64-dot headers":    fill(n, func(i int) string { return fmt.Sprintf("[k%d%s]\n", i, strings.Repeat(".a", MaxDotsPerLine)) }),
		"keys in a 64-dot table": "[t" + strings.Repeat(".a", MaxDotsPerLine) + "]\n" + fill(n-200, func(i int) string { return fmt.Sprintf("k%d%s=1\n", i, strings.Repeat(".a", MaxDotsPerLine-2)) }),
		"32 brackets a line":     "x = [\n" + fill(n-20, func(i int) string { return strings.Repeat("[", MaxBracketsPerLine) + "\n" }) + "]\n",
		"inline nest 32/line":    "x={\n" + fill(n-20, func(i int) string { return strings.Repeat("a={", MaxBracketsPerLine) + "\n" }) + "}\n",
		"many tables":            fill(n, func(i int) string { return fmt.Sprintf("[t%d]\n", i) }),
		"many aot":               strings.Repeat("[[service]]\n", n/12),
		"inline table lines":     "x = {\n" + fill(n-10, func(i int) string { return fmt.Sprintf("k%d=1,\n", i) }) + "z=1}\n",
		"big array lines":        "x = [\n" + strings.Repeat("1,\n", n/3-8) + "1]\n",
		"escapes":                "x = \"\"\"\n" + fill(n-20, func(int) string { return strings.Repeat(`\u0041`, 100) + "\\\n" }) + "\"\"\"\n",
		"keys in one table":      "[t]\n" + fill(n-8, func(i int) string { return fmt.Sprintf("k%d=1\n", i) }),
		// The third checker's: the decoder is quadratic in sibling keys, and a
		// multi-line inline table packs about 11K of them into 20 lines.
		"env inline siblings":  siblings("[[service]]\nname=\"a\"\ncommand=\"x\"\nenv = {\n", n, 1<<30),
		"view inline siblings": siblings("[[view]]\nname=\"a\"\nport=1\ntitle = {\n", n, 1<<30),
		// The same at the '=' cap, and root keys at the cap followed by as
		// many sibling table headers as the line cap allows.
		"env siblings at cap": siblings("[[service]]\nname=\"a\"\ncommand=\"x\"\nenv = {\n", n, MaxEquals-4),
		"keys and headers at cap": fill(n, func(i int) string {
			switch {
			case i < MaxEquals:
				return fmt.Sprintf("k%x=1\n", i)
			case i < MaxLines-1:
				return fmt.Sprintf("[h%x]\n", i)
			}
			return strings.Repeat("x", n) // stops fill

		}),
	}
	for i, q := range quoteOddities {
		in[fmt.Sprintf("oddity %d", i)] = "x = { a = " + q + ", " + long(8000) + " }\n"
		q := q
		in[fmt.Sprintf("oddity %d at limit", i)] = fill(MaxFileBytes/2, func(j int) string {
			return fmt.Sprintf("x%d = { a = %s, %s }\n", j, q, long(MaxDotsPerLine-1))
		})
	}
	return in
}

// siblings packs up to max short "kN=1," keys into one multi-line inline
// table after head, at most 4000 bytes a line, within size bytes.
func siblings(head string, size, max int) string {
	var b, line strings.Builder
	b.WriteString(head)
	for i := 0; i < max; i++ {
		it := fmt.Sprintf("k%x=1,", i)
		if b.Len()+line.Len()+len(it)+16 > size {
			break
		}
		if line.Len()+len(it) > 4000 {
			b.WriteString(line.String() + "\n")
			line.Reset()
		}
		line.WriteString(it)
	}
	return b.String() + line.String() + "\nz=1}\n"
}

// TestParseBounded checks every hostile input is refused cheaply, through
// Parse (line limits, then the decoder) and through the decoder alone (the
// second wall: the line limits must not be the only defence).
//
// Work is bounded by process CPU time calibrated against decoding ordinaryBig()
// (plus the 64 MiB allocation cap) so the assertion catches super-linear
// blowups without depending on host CPU load, machine speed, or a fixed -race
// wall-clock multiplier.
func TestParseBounded(t *testing.T) {
	unit := calibrateDecodeUnit()
	parseLimit := max(150*unit, 500*time.Millisecond)
	// Inputs blocked by checkLines (such as >MaxEquals sibling keys, where
	// go-toml v2 is known O(k^2)) still run through decodeFile alone as a
	// second wall against runaway blowup or OOM, with a calibrated budget.
	decodeOnlyLimit := max(800*unit, 2*time.Second)
	t.Logf("calibrated decode unit=%v (parseLimit=%v, decodeOnlyLimit=%v)", unit.Round(time.Microsecond), parseLimit.Round(time.Millisecond), decodeOnlyLimit.Round(time.Millisecond))

	old := parseTimeout
	parseTimeout = 60 * time.Second
	defer func() { parseTimeout = old }()

	for name, in := range hostileInputs() {
		if len(in) > MaxFileBytes {
			in = in[:MaxFileBytes]
		}
		data := []byte(in)
		d, alloc, err := measure(func() error { _, err := Parse(data); return err })
		dd, dalloc, _ := measure(func() error { var raw rawFile; _, err := decodeFile(data, &raw); return err })
		dLimit := parseLimit
		if checkLines(data) != "" {
			dLimit = decodeOnlyLimit
		}
		t.Logf("%-24s %6d B  parse %9v %6.1f MB  decode %9v %6.1f MB", name, len(in),
			d.Round(time.Microsecond), float64(alloc)/1e6, dd.Round(time.Microsecond), float64(dalloc)/1e6)
		if err == nil {
			// Every input here is invalid for the schema or too big; none may pass.
			t.Errorf("%s: accepted", name)
		} else if errors.Is(err, ErrParseBusy) {
			t.Errorf("%s: timed out", name)
		}
		if d > parseLimit || alloc > 64<<20 {
			t.Errorf("%s: parse %v CPU and %d bytes (limit %v, 64 MiB)", name, d, alloc, parseLimit)
		}
		if dd > dLimit || dalloc > 64<<20 {
			t.Errorf("%s: decode alone %v CPU and %d bytes (limit %v, 64 MiB)", name, dd, dalloc, dLimit)
		}
	}
}

func TestParseLineLimits(t *testing.T) {
	base := svc("name=\"a\"\ncommand=\"x\"")
	for _, ok := range []string{
		base + "env.A = \"1\"\n",
		base + "[service.env]\nA = \"1\"\n",
		svc(`name="a"
command="curl -s https://example.com/a.b/c.d && ./run.sh --bind 127.0.0.1 --cfg x.y.z.toml v1.2.3"   # x.y`),
		svc("name=\"a\"\ncommand=\"" + strings.Repeat("ab ", 1300) + "\""),
		svc("name=\"a\"\ncommand=[\n" + strings.Repeat("  \"a.b.c.d.e.f.g.h\",\n", 60) + "]"),
		svc("name=\"a\"\ncommand=\"" + strings.Repeat(".", MaxDotsPerLine-1) + "\""),
		strings.ReplaceAll(base, "\n", "\r\n"),
		ordinaryBig(),
	} {
		if _, err := Parse([]byte(ok)); err != nil {
			t.Errorf("refused: %v\n%s", err, ok)
		}
	}
	// Every byte counts, inside strings and comments too.
	mustFail(t, "x = 1\na = \""+strings.Repeat(".", MaxDotsPerLine+1)+"\"\n", "line 2: more than 64 '.' characters")
	mustFail(t, "# "+strings.Repeat(".", MaxDotsPerLine+1)+"\n", "line 1: more than 64 '.'")
	mustFail(t, "a = \""+strings.Repeat("{", MaxBracketsPerLine+1)+"\"\n", "more than 32 '[' and '{'")
	mustFail(t, "a = \""+strings.Repeat("x", MaxLineBytes)+"\"\n", "line 1: longer than 4608 bytes")
	mustFail(t, strings.Repeat("\n", MaxLines+1), "more than 4096 lines")
	mustFail(t, "a = 1\rb = 2\n", "carriage return")
	mustFail(t, "a = \""+strings.Repeat("=", MaxEquals+1)+"\"\n", "more than 2048 '=' characters")
	mustFail(t, "a = \""+strings.Repeat("x", MaxLineBytes)+"\"\n", "argv list")
}

// ordinaryBig is a large but ordinary file: 16 services, each with a
// command carrying a few "=", every field set, and 48 environment variables,
// plus 32 views. It must stay well inside the '=' cap.
func ordinaryBig() string {
	var b strings.Builder
	for i := 0; i < MaxServices; i++ {
		fmt.Fprintf(&b, "[[service]]\nname = \"s%d\"\ncommand = \"FOO=1 BAR=2 ./run --port=%d --mode=dev --url='http://x/?a=1&b=2'\"\n", i, 8000+i)
		fmt.Fprintf(&b, "cwd = \"/workspace\"\nport = %d\nrestart = \"always\"\nautostart = true\n[service.env]\n", 8000+i)
		for j := 0; j < 48; j++ {
			fmt.Fprintf(&b, "VAR_%d = \"value-%d\"\n", j, j)
		}
	}
	for i := 0; i < MaxViews; i++ {
		fmt.Fprintf(&b, "[[view]]\nname = \"v%d\"\nservice = \"s%d\"\npath = \"/\"\nmode = \"iframe\"\ntitle = \"View %d\"\n", i, i%MaxServices, i)
	}
	return b.String()
}

// TestParseKeysStayOnOneLine checks the decoder holds what the dot limit's
// argument relies on: no key or header gathers parts across lines.
func TestParseKeysStayOnOneLine(t *testing.T) {
	for _, in := range []string{
		"a.\nb = 1\n", "a\n.b = 1\n", "\"a\nb\" = 1\n", "'a\nb' = 1\n", "[a.\nb]\n", "[a\n.b]\n",
		"[[a.\nb]]\n", "x = { a.\nb = 1 }\n", "a.\\\nb = 1\n", "\"\"\"a\nb\"\"\" = 1\n", "'''a\nb''' = 1\n",
	} {
		_, err := Parse([]byte(in))
		var pe *ParseError
		if !errors.As(err, &pe) || strings.Contains(err.Error(), "unknown key") {
			t.Errorf("%q: %v (want a syntax error)", in, err)
		}
	}
}

func TestParseWaitsAndTimesOut(t *testing.T) {
	ok := svc("name=\"a\"\ncommand=\"x\"")
	// Both slots taken: a parse gives up at its context instead of queueing.
	for i := 0; i < parseSlots; i++ {
		parseSem <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	start := time.Now()
	_, err := ParseContext(ctx, []byte(ok))
	cancel()
	for i := 0; i < parseSlots; i++ {
		<-parseSem
	}
	if !errors.Is(err, ErrParseBusy) || time.Since(start) > 5*time.Second {
		t.Fatalf("busy parse: %v after %v", err, time.Since(start))
	}
	// A decode that overruns the deadline is abandoned, and keeps its slot
	// until it ends, so runaway decodes never exceed the slots.
	release := make(chan struct{})
	old, oldT := decodeFile, parseTimeout
	decodeFile = func([]byte, *rawFile) ([]string, error) { <-release; return nil, nil }
	parseTimeout = 100 * time.Millisecond
	defer func() { decodeFile, parseTimeout = old, oldT }()
	start = time.Now()
	if _, err := Parse([]byte(ok)); !errors.Is(err, ErrParseBusy) || time.Since(start) > 5*time.Second {
		t.Fatalf("slow decode: %v after %v", err, time.Since(start))
	}
	if len(parseSem) != 1 {
		t.Fatalf("%d slots held, want the abandoned decode's", len(parseSem))
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for len(parseSem) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("slot never released")
		}
		time.Sleep(time.Millisecond)
	}
	decodeFile, parseTimeout = old, oldT
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatal(err)
	}
}

func TestParseTextIsVisible(t *testing.T) {
	mustFail(t, `[[service]]
name = "a"
command = "x"
port = 8000
[[view]]
name = "v"
service = "a"
title = "evil`+"\u202e"+`txt.exe"
`, "title")
	if got := cleanText("a\u202eb\u200bc\x1bd"); got != "abc d" {
		t.Fatalf("cleanText = %q", got)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(sample))
	for _, in := range hostileInputs() {
		if len(in) > 8192 {
			in = in[:8192]
		}
		f.Add([]byte(in))
	}
	f.Add([]byte("[[service]]\nname=\"a\"\ncommand=[\"a\",\"b\"]\nenv={A=\"\\u0000\"}\n"))
	f.Add([]byte("a = '''\n[[[[[[[[[[\n'''\n"))
	f.Add([]byte("a = \"x\\\n.b.c.d.e.f\"\n"))
	fuzzLimit := max(150*calibrateDecodeUnit(), 500*time.Millisecond)
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxFileBytes {
			return
		}
		var cfg Config
		d, alloc, err := measure(func() error {
			var perr error
			cfg, perr = Parse(data)
			return perr
		})
		if d > fuzzLimit || alloc > 64<<20 {
			t.Fatalf("parse took %v CPU and %d bytes (limit %v, 64 MiB)", d, alloc, fuzzLimit)
		}
		if err != nil && (len(cfg.Services) != 0 || len(cfg.Views) != 0) {
			t.Fatal("entries returned with an error")
		}
	})
}

func TestParseErrorsAreShortAndClean(t *testing.T) {
	long := strings.Repeat("k", 4000)
	_, err := Parse([]byte(long + " = 1\n\"x\\u001b[31m\" = 2\n"))
	if err == nil {
		t.Fatal("unknown keys accepted")
	}
	msg := err.Error()
	if len(msg) > 2000 || strings.ContainsAny(msg, "\x1b\n\r") {
		t.Fatalf("error %d bytes: %q", len(msg), msg)
	}
}

// TestParseRecoversFromDecoderPanic checks a panic in the decoder becomes a
// parse error and gives its slot back, instead of ending the process.
func TestParseRecoversFromDecoderPanic(t *testing.T) {
	old, oldT := decodeFile, parseTimeout
	decodeFile = func([]byte, *rawFile) ([]string, error) { panic("tracker: unreachable") }
	parseTimeout = 10 * time.Second
	defer func() { decodeFile, parseTimeout = old, oldT }()
	for i := 0; i < parseSlots+1; i++ {
		_, err := Parse([]byte(svc("name=\"a\"\ncommand=\"x\"")))
		var pe *ParseError
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), "decoder failed") {
			t.Fatalf("parse %d: %v (want a parse error)", i, err)
		}
	}
	if n := len(parseSem); n != 0 {
		t.Fatalf("%d slots still held", n)
	}
}
