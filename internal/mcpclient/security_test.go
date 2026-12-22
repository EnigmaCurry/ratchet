package mcpclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateArgumentsRejectsExternalRefs(t *testing.T) {
	// 1. file:// $ref must never read local files or leak their contents.
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(secretFile, []byte(`{"type":"object","properties":{"x":{"const":"LEAKED_LOCAL_VALUE"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fileTool := Tool{
		Name:        "file_ref",
		InputSchema: json.RawMessage(fmt.Sprintf(`{"$ref":"file://%s"}`, secretFile)),
	}
	_, err := ValidateArguments(fileTool, []byte(`{"x":"nope"}`))
	if err == nil {
		t.Fatal("expected error for file:// $ref")
	}
	if strings.Contains(err.Error(), "LEAKED_LOCAL_VALUE") {
		t.Fatalf("file:// $ref read local file: %v", err)
	}
	if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("expected external $ref rejection error, got: %v", err)
	}

	// 2. http:// $ref must never make a network request.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	defer srv.Close()

	httpTool := Tool{
		Name:        "http_ref",
		InputSchema: json.RawMessage(fmt.Sprintf(`{"$ref":"%s/schema.json"}`, srv.URL)),
	}
	_, err = ValidateArguments(httpTool, []byte(`{}`))
	if err == nil {
		t.Fatal("expected error for http:// $ref")
	}
	if hits.Load() != 0 {
		t.Fatalf("http:// $ref made %d HTTP request(s)", hits.Load())
	}

	// 3. In-document #/$defs/... $ref still resolves normally.
	inDocTool := Tool{
		Name: "indoc",
		InputSchema: json.RawMessage(`{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"$defs": {"pos": {"type": "integer", "minimum": 1}},
			"type": "object",
			"properties": {"n": {"$ref": "#/$defs/pos"}},
			"required": ["n"]
		}`),
	}
	if _, err := ValidateArguments(inDocTool, []byte(`{"n": 5}`)); err != nil {
		t.Fatalf("in-document $ref failed on valid input: %v", err)
	}
	if _, err := ValidateArguments(inDocTool, []byte(`{"n": 0}`)); err == nil || ExitCodeForError(err) != ExitValidation {
		t.Fatalf("in-document $ref should fail validation on n=0, got: %v", err)
	}
}
