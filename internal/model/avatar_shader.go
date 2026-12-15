package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// A bot may draw its own avatar: the "shader" head runs a GLSL fragment shader
// that the bot wrote, kept in avatar_config. The source is untrusted. It is
// compiled, timed and if need be switched off in each viewer's browser
// (web/shader-head.js), which then reports how it fared so the bot can fix it.
// Nothing here runs it; the server only bounds what is stored.

const (
	// AvatarShaderMaxBytes is the longest shader source that is stored.
	AvatarShaderMaxBytes = 12288

	// The avatar_config keys of the shader head: the source, the name of that
	// version of it, and the latest report of how it fared.
	AvatarShaderKey       = "shader"
	AvatarShaderIDKey     = "shaderId"
	AvatarShaderStatusKey = "shaderStatus"

	// AvatarShaderMessageMax bounds a browser's report of a compile error.
	AvatarShaderMessageMax = 2000
)

var (
	shaderDirectiveRe = regexp.MustCompile(`(?m)^[ \t]*#[ \t]*(version|extension|pragma|line|include)\b`)
	shaderSamplerRe   = regexp.MustCompile(`\bsampler\w*`)
	shaderMainRe      = regexp.MustCompile(`\bvoid\s+main\s*\(`)
	shaderMainImageRe = regexp.MustCompile(`\bvoid\s+mainImage\s*\(`)
)

// AvatarShaderStatus is one browser's report of how a bot's shader fared:
// whether it runs, and if not at what stage it was stopped and why.
type AvatarShaderStatus struct {
	ID         string  `json:"id"`
	OK         bool    `json:"ok"`
	Stage      string  `json:"stage,omitempty"` // source, webgl, compile, cost, runtime or blocked
	Message    string  `json:"message,omitempty"`
	Resolution int     `json:"resolution,omitempty"` // pixels square it is drawn at
	FrameMS    float64 `json:"frameMs,omitempty"`
	At         string  `json:"at"`
}

// AvatarShaderStages are the stages at which a browser can stop a shader.
var AvatarShaderStages = []string{"source", "webgl", "compile", "cost", "runtime", "blocked"}

// ValidateAvatarShader says what is wrong with a shader's source before any
// browser sees it. The browser makes the same checks (checkShaderSource in
// web/shader-head.js) and is the one that finds out whether it compiles.
func ValidateAvatarShader(src string) error {
	if strings.TrimSpace(src) == "" {
		return fmt.Errorf("the shader source is empty")
	}
	if len(src) > AvatarShaderMaxBytes {
		return fmt.Errorf("the shader source is %d bytes; the limit is %d", len(src), AvatarShaderMaxBytes)
	}
	line := 1
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c == '\n' {
			line++
		} else if c != '\t' && c != '\r' && (c < 32 || c > 126) {
			return fmt.Errorf("line %d has a character that GLSL does not allow (only plain ASCII is)", line)
		}
	}
	if shaderDirectiveRe.MatchString(src) {
		return fmt.Errorf("#version, #extension, #pragma, #line and #include are not allowed")
	}
	if shaderSamplerRe.MatchString(src) {
		return fmt.Errorf("textures are not available: remove the sampler")
	}
	if shaderMainRe.MatchString(src) {
		return fmt.Errorf("do not define main(): write void mainImage(out vec4 fragColor, in vec2 fragCoord)")
	}
	if !shaderMainImageRe.MatchString(src) {
		return fmt.Errorf("the shader must define void mainImage(out vec4 fragColor, in vec2 fragCoord)")
	}
	return nil
}

// AvatarShaderID names one version of a shader's source. The same source
// always has the same name, so a report of it stays good if it is set again.
func AvatarShaderID(src string) string {
	sum := sha256.Sum256([]byte(src))
	return hex.EncodeToString(sum[:8])
}

// CleanAvatarShaderMessage makes a browser's report safe to keep and to show
// to the bot: printable ASCII and line breaks only, and no longer than
// AvatarShaderMessageMax.
func CleanAvatarShaderMessage(msg string) string {
	var b strings.Builder
	for _, r := range msg {
		if b.Len() >= AvatarShaderMessageMax {
			break
		}
		if r == '\n' || (r >= 32 && r <= 126) {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
