// Package shader holds Ratchet's convention for a bot's GLSL ES 3.00 fragment
// shader (Shadertoy-style mainImage), the wrapper that turns such a file into
// a complete fragment shader, and the host-side helpers of the shader bot
// tools: the headless render harness page, compile-log line mapping, frame
// statistics and the filmstrip layout. Rendering itself happens only inside a
// Pod's container (see internal/sandbox/shader.go); nothing here runs GLSL.
//
// The wrapper is the one place a browser live view must reuse: Wrap, with
// wrapper_prefix.glsl and wrapper_suffix.glsl, produces the exact fragment
// source the bot tools compile.
package shader

import (
	_ "embed"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

//go:embed wrapper_prefix.glsl
var wrapperPrefix string

//go:embed wrapper_suffix.glsl
var wrapperSuffix string

// Source-string numbers used by the wrapper's #line directives, so a compile
// log names which part a message belongs to: 0 is the bot's file (with its own
// line numbers), 1 the wrapper's main(), 2 the wrapper's prefix.
const (
	SourceUser   = 0
	SourceMain   = 1
	SourcePrefix = 2
)

// Limits enforced by the shader tools.
const (
	MaxSourceBytes    = 64 << 10             // the bot's shader file
	MinDim            = 16                   // width/height, pixels
	MaxWidth          = 1920                 // pixels
	MaxHeight         = 1080                 // pixels
	MaxTotalPixels    = MaxWidth * MaxHeight // summed over all frames of one call
	MaxFrames         = 16                   // filmstrip frames
	MaxAbsTime        = 1e6                  // |iTime| in seconds
	DefaultTimeout    = 20                   // seconds, wall clock, whole render
	MaxTimeout        = 60                   // seconds
	MaxLogBytes       = 16 << 10             // compile/link log returned to the bot
	FrameRate         = 60.0                 // iFrameRate; iFrame = round(iTime*60)
	DefaultWidth      = 640
	DefaultHeight     = 360
	DefaultFilmWidth  = 320
	DefaultFilmHeight = 180
	DefaultFilmCount  = 8
)

// WrapperPrefix returns the GLSL placed before the bot's file (without the
// #line marker Wrap adds).
func WrapperPrefix() string { return wrapperPrefix }

// WrapperSuffix returns the GLSL placed after the bot's file (without the
// #line marker Wrap adds).
func WrapperSuffix() string { return wrapperSuffix }

var versionLineRE = regexp.MustCompile(`^\s*#\s*version\b`)

// Wrap turns the bot's file into a complete GLSL ES 3.00 fragment shader.
// A "#version" line in the file is blanked (the wrapper supplies it), keeping
// the file's line numbers, and the file is preceded by "#line 1 0" and the
// wrapper's main() by "#line 1 1", so compiler messages carry the file's own
// line numbers (source string 0) or name the wrapper's main (1).
func Wrap(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		if versionLineRE.MatchString(l) {
			lines[i] = ""
		}
	}
	var b strings.Builder
	b.WriteString(wrapperPrefix)
	if !strings.HasSuffix(wrapperPrefix, "\n") {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "#line 1 %d\n", SourceUser)
	b.WriteString(strings.Join(lines, "\n"))
	fmt.Fprintf(&b, "\n#line 1 %d\n", SourceMain)
	b.WriteString(wrapperSuffix)
	return b.String()
}

// ValidateSource checks the bot's file before it is sent to the renderer.
func ValidateSource(src []byte) error {
	if len(src) == 0 {
		return fmt.Errorf("shader file is empty")
	}
	if len(src) > MaxSourceBytes {
		return fmt.Errorf("shader file is %d bytes; the limit is %d", len(src), MaxSourceBytes)
	}
	for _, c := range src {
		if c == 0 {
			return fmt.Errorf("shader file contains a NUL byte (not a text file?)")
		}
	}
	if !strings.Contains(string(src), "mainImage") {
		return fmt.Errorf("shader file does not define mainImage: write `void mainImage(out vec4 fragColor, in vec2 fragCoord)` (see the shader convention)")
	}
	return nil
}

var logLineRE = regexp.MustCompile(`^(ERROR|WARNING):\s*(\d+):(\d+):\s?(.*)$`)

// MapLog rewrites a GLSL info log (ANGLE's "ERROR: S:L: message" lines) so
// each message names the bot's file and line, and quotes that line. Messages
// in the wrapper are labelled as such. Other lines pass through. The result is
// capped at MaxLogBytes.
func MapLog(log, path, src string) string {
	log = strings.ReplaceAll(log, "\x00", "")
	log = strings.TrimSpace(log)
	if log == "" {
		return ""
	}
	srcLines := strings.Split(src, "\n")
	var b strings.Builder
	for _, raw := range strings.Split(log, "\n") {
		line := strings.TrimRight(raw, "\r ")
		if line == "" {
			continue
		}
		m := logLineRE.FindStringSubmatch(line)
		if m == nil {
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		kind := strings.ToLower(m[1])
		srcNo, _ := strconv.Atoi(m[2])
		lineNo, _ := strconv.Atoi(m[3])
		msg := strings.TrimSpace(m[4])
		switch srcNo {
		case SourceUser:
			if lineNo >= 1 && lineNo <= len(srcLines) {
				fmt.Fprintf(&b, "%s:%d: %s: %s\n", path, lineNo, kind, msg)
				fmt.Fprintf(&b, "%6d | %s\n", lineNo, strings.TrimRight(srcLines[lineNo-1], "\r"))
			} else {
				fmt.Fprintf(&b, "%s: %s: %s\n", path, kind, msg)
			}
		case SourceMain:
			fmt.Fprintf(&b, "(wrapper main(), which calls mainImage(fragColor, gl_FragCoord.xy)): %s: %s\n", kind, msg)
		case SourcePrefix:
			fmt.Fprintf(&b, "(wrapper prefix, line %d): %s: %s\n", lineNo, kind, msg)
		default:
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if b.Len() > MaxLogBytes {
			break
		}
	}
	out := strings.TrimRight(b.String(), "\n")
	if len(out) > MaxLogBytes {
		out = out[:MaxLogBytes] + "\n…(log truncated)"
	}
	return out
}

// CheckDims validates a frame size.
func CheckDims(w, h int) error {
	if w < MinDim || w > MaxWidth {
		return fmt.Errorf("width must be between %d and %d", MinDim, MaxWidth)
	}
	if h < MinDim || h > MaxHeight {
		return fmt.Errorf("height must be between %d and %d", MinDim, MaxHeight)
	}
	return nil
}

// CheckTime validates one iTime value.
func CheckTime(t float64) error {
	if math.IsNaN(t) || math.IsInf(t, 0) {
		return fmt.Errorf("time must be a finite number")
	}
	if math.Abs(t) > MaxAbsTime {
		return fmt.Errorf("time must be within ±%g seconds", float64(MaxAbsTime))
	}
	return nil
}

// CheckBudget validates the number of frames and the total pixel count.
func CheckBudget(w, h, frames int) error {
	if frames < 1 || frames > MaxFrames {
		return fmt.Errorf("frame count must be between 1 and %d", MaxFrames)
	}
	if w*h*frames > MaxTotalPixels {
		return fmt.Errorf("%d frames of %dx%d is %d pixels; the limit per call is %d (use smaller frames or fewer of them)", frames, w, h, w*h*frames, MaxTotalPixels)
	}
	return nil
}

// ParseTimes parses a comma- or space-separated list of times in seconds.
func ParseTimes(s string) ([]float64, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == ';' })
	if len(fields) == 0 {
		return nil, fmt.Errorf("times is empty")
	}
	if len(fields) > MaxFrames {
		return nil, fmt.Errorf("at most %d times are allowed", MaxFrames)
	}
	out := make([]float64, 0, len(fields))
	for _, f := range fields {
		t, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(f), "s"), 64)
		if err != nil {
			return nil, fmt.Errorf("times: %q is not a number", f)
		}
		if err := CheckTime(t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// EvenTimes returns count evenly spaced times from start to end inclusive.
func EvenTimes(start, end float64, count int) ([]float64, error) {
	if err := CheckTime(start); err != nil {
		return nil, err
	}
	if err := CheckTime(end); err != nil {
		return nil, err
	}
	if count < 2 || count > MaxFrames {
		return nil, fmt.Errorf("count must be between 2 and %d", MaxFrames)
	}
	if end <= start {
		return nil, fmt.Errorf("end must be greater than start")
	}
	out := make([]float64, count)
	for i := range out {
		out[i] = start + (end-start)*float64(i)/float64(count-1)
	}
	out[count-1] = end
	return out, nil
}

// FrameIndex is the iFrame value for time t.
func FrameIndex(t float64) int {
	return int(math.Round(t * FrameRate))
}

// FormatTime renders a time compactly ("0", "1.5", "0.333").
func FormatTime(t float64) string {
	s := strconv.FormatFloat(t, 'f', 3, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimSuffix(s, ".")
	if s == "-0" || s == "" {
		s = "0"
	}
	return s
}
