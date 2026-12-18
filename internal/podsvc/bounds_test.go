package podsvc

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// measure runs Parse and reports wall time and bytes allocated.
func measure(in string) (time.Duration, uint64, error) {
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	a0 := ms.TotalAlloc
	start := time.Now()
	_, err := Parse([]byte(in))
	d := time.Since(start)
	runtime.ReadMemStats(&ms)
	return d, ms.TotalAlloc - a0, err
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

func hostileInputs() map[string]string {
	const n = MaxFileBytes
	return map[string]string{
		// The checker's inputs: quadratic in key parts inside the decoder.
		"header 32k parts": "[" + strings.Repeat("a.", 32000) + "a]",
		"dotted key 16k":   "x" + strings.Repeat(".a", 16000) + " = 1",
		"dotted key 32k":   "x" + strings.Repeat(".a", 32700) + " = 1",
		"header 5 dots":    "[a.b.c.d.e.f]\n",
		"inline dotted":    "x = { " + strings.Repeat("a.", 100) + "b = 1 }\n",
		"aot dotted":       "[[" + strings.Repeat("s.", 50) + "s]]\n",
		// Allowed shapes at the size cap: must stay cheap.
		"many 4-dot headers": fill(n, func(i int) string { return fmt.Sprintf("[k%d.a.a.a.a]\n", i) }),
		"many 4-dot keys":    fill(n, func(i int) string { return fmt.Sprintf("k%d.a.a.a.a = 1\n", i) }),
		"many tables":        fill(n, func(i int) string { return fmt.Sprintf("[t%d]\n", i) }),
		"many aot":           strings.Repeat("[[service]]\n", n/12),
		"inline table":       "x = {" + strings.TrimSuffix(fill(n-10, func(i int) string { return fmt.Sprintf("k%d=1,", i) }), ",") + "}\n",
		"big array":          "x = [" + strings.Repeat("1,", n/2-8) + "1]\n",
		"escapes":            "x = \"" + strings.Repeat("\\u0041", n/6-4) + "\"\n",
		"multiline string":   "x = \"\"\"" + strings.Repeat("a\\\n", n/3-8) + "\"\"\"\n",
		"keys in one table":  "[t]\n" + fill(n-8, func(i int) string { return fmt.Sprintf("k%d=1\n", i) }),
		"nested 8 repeated":  strings.Repeat("x = [[[[[[[[1]]]]]]]]\n", n/22),
	}
}

func TestParseBounded(t *testing.T) {
	for name, in := range hostileInputs() {
		if len(in) > MaxFileBytes {
			in = in[:MaxFileBytes]
		}
		d, alloc, err := measure(in)
		t.Logf("%-20s %6d bytes  %10v  %6.1f MB  %v", name, len(in), d.Round(time.Microsecond), float64(alloc)/1e6, err != nil)
		if err == nil {
			// Every input here is invalid for the schema or too big; none may pass.
			t.Errorf("%s: accepted", name)
		}
		if d > time.Second || alloc > 100<<20 {
			t.Errorf("%s: %v and %d bytes allocated (limit 1 s, 100 MiB)", name, d, alloc)
		}
	}
}

func TestParseDotsPerLine(t *testing.T) {
	ok := svc("name=\"a\"\ncommand=\"x\"") + "env.A = \"1\"\n"
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("one-dot key refused: %v", err)
	}
	ok2 := svc("name=\"a\"\ncommand=\"x\"") + "[service.env]\nA = \"1\"\n"
	if _, err := Parse([]byte(ok2)); err != nil {
		t.Fatalf("[service.env] refused: %v", err)
	}
	// Dots inside strings and comments do not count.
	ok3 := svc(`name="a"
command="a.b.c.d.e.f.g.h"   # a.b.c.d.e.f
cwd='/workspace/x.y.z.w.v'`)
	if _, err := Parse([]byte(ok3)); err != nil {
		t.Fatalf("dots in strings refused: %v", err)
	}
	mustFail(t, "a.b.c.d.e.f = 1\n", "too many dotted key parts")
	mustFail(t, "x = 1\n[a.b.c.d.e.f]\n", "line 2: too many dotted")
}

func TestParseNestingLimit(t *testing.T) {
	deep := func(n int) string { return "x = " + strings.Repeat("[", n) + "1" + strings.Repeat("]", n) + "\n" }
	// At the limit the decoder runs (and rejects the unknown key); one more is
	// refused before decoding.
	mustFail(t, deep(MaxNesting), `unknown key "x"`)
	mustFail(t, deep(MaxNesting+1), "too deeply")
	mustFail(t, "x = "+strings.Repeat("{a=", MaxNesting+1)+"1"+strings.Repeat("}", MaxNesting+1)+"\n", "too deeply")
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(sample))
	for _, in := range hostileInputs() {
		if len(in) > 4096 {
			in = in[:4096]
		}
		f.Add([]byte(in))
	}
	f.Add([]byte("[[service]]\nname=\"a\"\ncommand=[\"a\",\"b\"]\nenv={A=\"\\u0000\"}\n"))
	f.Add([]byte("a = '''\n[[[[[[[[[[\n'''\n"))
	f.Add([]byte("a = \"x\\\n.b.c.d.e.f\"\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		start := time.Now()
		cfg, err := Parse(data)
		if time.Since(start) > 2*time.Second {
			t.Fatalf("slow parse: %v", time.Since(start))
		}
		if err != nil && (len(cfg.Services) != 0 || len(cfg.Views) != 0) {
			t.Fatal("entries returned with an error")
		}
	})
}

func TestParseErrorsAreShortAndClean(t *testing.T) {
	long := strings.Repeat("k", 5000)
	_, err := Parse([]byte(long + " = 1\n\"x\\u001b[31m\" = 2\n"))
	if err == nil {
		t.Fatal("unknown keys accepted")
	}
	msg := err.Error()
	if len(msg) > 2000 || strings.ContainsAny(msg, "\x1b\n\r") {
		t.Fatalf("error %d bytes: %q", len(msg), msg)
	}
}
