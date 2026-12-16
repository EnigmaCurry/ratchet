package model

import "testing"

func TestIsToolResultError(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"error: file not found", true},
		{"error: timeout\nextra line", true},
		{"exit_code: 1\nfailed\n", true},
		{"exit_code: 127\njq: command not found\n", true},
		{"exit_code: -1", true},
		{"exit_code: 0\nall good\n", false},
		{"1: package main\n", false},
		{"", false},
		{"not an error: text", false},
	} {
		if got := IsToolResultError(tc.content); got != tc.want {
			t.Fatalf("IsToolResultError(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}
