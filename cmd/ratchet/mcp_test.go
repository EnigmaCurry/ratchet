package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunMCPSubcommand(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(cfgPath, []byte(`{"mcpServers":{"demo":{"command":"echo","description":"demo server"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := runMCP([]string{"servers", "--config", cfgPath}); code != 0 {
		t.Fatalf("runMCP servers exit=%d, want 0", code)
	}
	if code := runMCP([]string{"unknown-cmd", "--config", cfgPath}); code != 2 {
		t.Fatalf("runMCP unknown-cmd exit=%d, want 2", code)
	}
}
