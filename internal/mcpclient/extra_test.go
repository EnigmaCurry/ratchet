package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateArgumentsComplexSchemasAndBadJSON(t *testing.T) {
	tool := Tool{
		Name: "query",
		InputSchema: json.RawMessage(`{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type": "object",
			"properties": {
				"target": {
					"anyOf": [
						{"type": "string", "minLength": 2},
						{"type": "integer", "minimum": 1}
					]
				}
			},
			"required": ["target"]
		}`),
	}

	// Valid string and valid integer both pass anyOf.
	if _, err := ValidateArguments(tool, []byte(`{"target":"abc"}`)); err != nil {
		t.Fatalf("valid string failed: %v", err)
	}
	if _, err := ValidateArguments(tool, []byte(`{"target":42}`)); err != nil {
		t.Fatalf("valid int failed: %v", err)
	}

	// Invalid type fails anyOf with ValidationError naming $.target.
	_, err := ValidateArguments(tool, []byte(`{"target":true}`))
	if err == nil || ExitCodeForError(err) != ExitValidation || !strings.Contains(err.Error(), "target") {
		t.Fatalf("invalid anyOf err=%v", err)
	}

	// Non-object JSON fails with ValidationError.
	_, err = ValidateArguments(tool, []byte(`[1, 2, 3]`))
	if err == nil || ExitCodeForError(err) != ExitValidation {
		t.Fatalf("non-object err=%v", err)
	}

	// Trailing tokens fail with ValidationError.
	_, err = ValidateArguments(tool, []byte(`{"target":"ok"} {"extra":1}`))
	if err == nil || ExitCodeForError(err) != ExitValidation {
		t.Fatalf("trailing JSON err=%v", err)
	}

	// Syntax error fails with ValidationError.
	_, err = ValidateArguments(tool, []byte(`{"target":`))
	if err == nil || ExitCodeForError(err) != ExitValidation {
		t.Fatalf("syntax error err=%v", err)
	}
}

func TestPaginationLoopDetection(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": ProtocolVersion},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools":      []map[string]any{{"name": "t1"}},
					"nextCursor": "stuck-cursor",
				},
			})
		}
	}))
	defer ts.Close()

	ht, err := NewHTTPTransport(ExpandedServer{
		ResolvedServer: ResolvedServer{Name: "loop", URL: ts.URL},
	}, nil, NewRedactor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(ht, NewRedactor())
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err = c.ListTools(context.Background())
	if err == nil || ExitCodeForError(err) != ExitTransport || !strings.Contains(err.Error(), "loop") {
		t.Fatalf("expected pagination loop TransportError, got %v", err)
	}
}

func TestDotenvPrecedenceAndQuotedValues(t *testing.T) {
	dir := t.TempDir()
	podEnv := filepath.Join(dir, ".env")
	botDir := filepath.Join(dir, "bots", "ops")
	if err := os.MkdirAll(botDir, 0o755); err != nil {
		t.Fatal(err)
	}
	botEnv := filepath.Join(botDir, ".env")

	if err := os.WriteFile(podEnv, []byte("# comment\nSHARED=from-pod\nPOD_ONLY='quoted # value'\nexport EXP=\"val\\n2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(botEnv, []byte("SHARED=from-bot\nBOT_ONLY=bot-tok # inline comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		PodConfigPath: filepath.Join(dir, "mcp.json"),
		BotConfigPath: filepath.Join(botDir, "mcp.json"),
		BotName:       "ops",
	}
	lookup, err := BuildEnvLookup(func(k string) (string, bool) {
		if k == "PROC_WINS" {
			return "from-process", true
		}
		return "", false
	}, DefaultDotenvPaths(cfg, ""))
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"PROC_WINS": "from-process",
		"SHARED":    "from-bot",
		"POD_ONLY":  "quoted # value",
		"BOT_ONLY":  "bot-tok",
		"EXP":       "val\n2",
	}
	for k, want := range cases {
		got, ok := lookup(k)
		if !ok || got != want {
			t.Errorf("lookup(%q) = (%q, %v), want (%q, true)", k, got, ok, want)
		}
	}
}

func TestEmbeddedResourceBlobSavedToFile(t *testing.T) {
	outDir := t.TempDir()
	var buf bytes.Buffer
	res := &CallToolResult{
		Content: []ContentBlock{
			{
				Type: "resource",
				Resource: &EmbeddedResource{
					URI:      "file:///report.pdf",
					MIMEType: "application/pdf",
					Blob:     "JVBERi0xLjQ=", // "%PDF-1.4"
				},
			},
		},
	}
	if err := FormatCallResult(&buf, "docs", "export", res, OutputOptions{OutputDir: outDir}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "[resource blob saved:") || !strings.Contains(out, ".pdf") {
		t.Fatalf("unexpected resource output:\n%s", out)
	}
	if strings.Contains(out, "JVBERi0") {
		t.Fatalf("base64 leaked to stdout:\n%s", out)
	}
}
