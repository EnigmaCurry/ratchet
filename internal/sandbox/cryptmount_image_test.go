package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSandboxDockerfileCryptmountHeredocMatchesSource keeps the cryptmount
// source the sandbox Dockerfile builds (a heredoc, so the Dockerfile builds on
// its own) identical to internal/sandbox/cryptmount/main.go, which go vet and
// go test compile.
func TestSandboxDockerfileCryptmountHeredocMatchesSource(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("cryptmount", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	const open = "COPY <<'EOF' /src/cryptmount/main.go\n"
	df := EmbeddedSandboxDockerfile
	i := strings.Index(df, open)
	if i < 0 {
		t.Fatalf("sandbox Dockerfile has no %q heredoc", strings.TrimSpace(open))
	}
	body := df[i+len(open):]
	j := strings.Index(body, "\nEOF\n")
	if j < 0 {
		t.Fatal("cryptmount heredoc is not closed by EOF")
	}
	if body[:j+1] != string(src) {
		t.Fatal("the cryptmount heredoc in internal/sandbox/sandbox.Dockerfile drifted from internal/sandbox/cryptmount/main.go; " +
			"paste main.go between the COPY <<'EOF' line and EOF again, then cp internal/sandbox/sandbox.Dockerfile deploy/sandbox/Dockerfile")
	}
	for _, want := range []string{
		"FROM golang:1.26-trixie AS cryptmount\n",
		"CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/cryptmount main.go\n",
		"COPY --from=cryptmount /out/cryptmount " + cryptmountPath + "\n",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("sandbox Dockerfile missing %q", want)
		}
	}
	// The final stage is still the Debian one (the image's runtime).
	if k := strings.LastIndex(df, "\nFROM "); k < 0 || !strings.HasPrefix(df[k:], "\nFROM debian:trixie-slim\n") {
		t.Error("the last stage of the sandbox Dockerfile must be FROM debian:trixie-slim")
	}
}
