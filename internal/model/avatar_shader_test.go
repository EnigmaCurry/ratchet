package model

import (
	"strings"
	"testing"
)

func TestValidateAvatarShader(t *testing.T) {
	good := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  fragColor = vec4(fragCoord / iResolution.xy, 0.5 + 0.5 * sin(iTime), 1.0);\n}\n"
	if err := ValidateAvatarShader(good); err != nil {
		t.Fatalf("a plain shader was refused: %v", err)
	}
	bad := map[string]string{
		"empty":        "  \n",
		"too long":     good + strings.Repeat("// padding\n", AvatarShaderMaxBytes/11+1),
		"non-ASCII":    "// café\n" + good,
		"a control":    "void mainImage(out vec4 c, in vec2 p) { c = vec4(1.0); }\x00",
		"#version":     "#version 300 es\n" + good,
		"#extension":   "  #  extension GL_EXT_frag_depth : enable\n" + good,
		"a sampler":    "uniform sampler2D tex;\n" + good,
		"its own main": "void main() { gl_FragColor = vec4(1.0); }\n" + good,
		"no mainImage": "vec4 colour() { return vec4(1.0); }\n",
	}
	for name, src := range bad {
		if err := ValidateAvatarShader(src); err == nil {
			t.Errorf("a shader with %s was accepted", name)
		}
	}
	// #define and its kin are ordinary GLSL and stay allowed.
	if err := ValidateAvatarShader("#define TAU 6.2831853\n" + good); err != nil {
		t.Errorf("#define was refused: %v", err)
	}
}

func TestAvatarShaderIDAndMessage(t *testing.T) {
	if a, b := AvatarShaderID("one"), AvatarShaderID("one"); a != b || len(a) != 16 {
		t.Fatalf("AvatarShaderID is not a steady 16 characters: %q %q", a, b)
	}
	if AvatarShaderID("one") == AvatarShaderID("two") {
		t.Fatal("two sources share an id")
	}
	got := CleanAvatarShaderMessage("ERROR: line 3\x00\x1b[31m: café\nnext" + strings.Repeat("x", 5000))
	if strings.ContainsAny(got, "\x00\x1bé") || len(got) > AvatarShaderMessageMax || !strings.HasPrefix(got, "ERROR: line 3[31m: caf\nnext") {
		t.Fatalf("message not cleaned: %q", got[:60])
	}
}
