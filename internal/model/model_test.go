package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFormatToolResultForPrompt(t *testing.T) {
	wantTag := `[tool_call_id: call_123 — once you fix this error, call resolve_tool_error(tool_call_id="call_123", resolution="...")]`

	// Unresolved error without trailing newline gets "\n" + tag.
	got := FormatToolResultForPrompt("error: file not found", "call_123", false)
	if got != "error: file not found\n"+wantTag {
		t.Fatalf("unresolved error without newline = %q", got)
	}

	// Unresolved bash non-zero exit_code with trailing newline appends tag directly.
	gotExit := FormatToolResultForPrompt("exit_code: 127\njq: command not found\n", "  call_123  ", false)
	if gotExit != "exit_code: 127\njq: command not found\n"+wantTag {
		t.Fatalf("unresolved exit_code with newline = %q", gotExit)
	}

	// Arbitrary provider tool_call_id with '/' and ':' is preserved and quoted cleanly.
	providerID := "toolu_01/abc:def"
	gotProvider := FormatToolResultForPrompt("error: timeout", providerID, false)
	if !strings.Contains(gotProvider, `[tool_call_id: toolu_01/abc:def — once you fix this error, call resolve_tool_error(tool_call_id="toolu_01/abc:def", resolution="...")]`) {
		t.Fatalf("provider tool_call_id format mismatch = %q", gotProvider)
	}

	// Resolved error omits reminder tag completely.
	if r := FormatToolResultForPrompt("error: file not found", "call_123", true); r != "error: file not found" {
		t.Fatalf("resolved error should be untouched, got %q", r)
	}

	// Successful tool results (including exit_code: 0) and empty tool_call_id are untouched.
	for _, tc := range []struct {
		content string
		id      string
	}{
		{"exit_code: 0\nall good\n", "call_ok"},
		{"1: package main\n", "call_read"},
		{"error: missing id", ""},
		{"error: whitespace id", "   "},
	} {
		if out := FormatToolResultForPrompt(tc.content, tc.id, false); out != tc.content {
			t.Fatalf("FormatToolResultForPrompt(%q, %q, false) = %q, want %q", tc.content, tc.id, out, tc.content)
		}
	}
}

func TestCapToolErrorResolution(t *testing.T) {
	if got := CapToolErrorResolution("  Fixed missing import  "); got != "Fixed missing import" {
		t.Fatalf("short trim = %q", got)
	}
	long := strings.Repeat("✓", MaxToolErrorResolutionRunes+75)
	capped := CapToolErrorResolution(long)
	if !utf8.ValidString(capped) {
		t.Fatal("capped string is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(capped); n != MaxToolErrorResolutionRunes {
		t.Fatalf("rune count = %d, want %d", n, MaxToolErrorResolutionRunes)
	}
}
