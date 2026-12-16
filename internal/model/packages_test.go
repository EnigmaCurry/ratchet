package model

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestValidateAptPackagesValidAndDedup(t *testing.T) {
	got, err := ValidateAptPackages([]string{
		"  emacs-nox  ",
		"",
		"   ",
		"\t",
		"ffmpeg",
		"g++",
		"libstdc++-12-dev",
		"python3.12-venv",
		"x11-apps",
		"a",
		"a" + strings.Repeat("b", 63), // 64 chars (max allowed)
		"ffmpeg",                      // duplicate
		"emacs-nox",                   // duplicate
	})
	if err != nil {
		t.Fatalf("ValidateAptPackages unexpected error: %v", err)
	}
	want := []string{
		"emacs-nox",
		"ffmpeg",
		"g++",
		"libstdc++-12-dev",
		"python3.12-venv",
		"x11-apps",
		"a",
		"a" + strings.Repeat("b", 63),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ValidateAptPackages = %#v, want %#v", got, want)
	}

	empty, err := ValidateAptPackages([]string{"", "   ", "\t"})
	if err != nil || len(empty) != 0 {
		t.Fatalf("ValidateAptPackages(empty) = (%#v, %v), want (nil, nil)", empty, err)
	}
	nilRes, err := ValidateAptPackages(nil)
	if err != nil || nilRes != nil {
		t.Fatalf("ValidateAptPackages(nil) = (%#v, %v), want (nil, nil)", nilRes, err)
	}
}

func TestValidateAptPackagesMaxCount(t *testing.T) {
	pkgs64 := make([]string, 0, 66)
	for i := 0; i < MaxAptPackages; i++ {
		pkgs64 = append(pkgs64, fmt.Sprintf("pkg-%02d", i))
	}
	// Duplicates should not trip the 64-unique-packages ceiling.
	pkgs64 = append(pkgs64, "pkg-00", "pkg-01")
	got, err := ValidateAptPackages(pkgs64)
	if err != nil {
		t.Fatalf("expected 64 unique packages to succeed, got: %v", err)
	}
	if len(got) != MaxAptPackages {
		t.Fatalf("len(got) = %d, want %d", len(got), MaxAptPackages)
	}

	pkgs65 := append(append([]string(nil), got...), "pkg-64")
	if _, err := ValidateAptPackages(pkgs65); err == nil {
		t.Fatal("expected 65 unique packages to fail validation")
	}
}

func TestValidateAptPackagesRejectsInjectionsAndInvalidSyntax(t *testing.T) {
	badInputs := []struct {
		name string
		raw  []string
	}{
		{"shell semicolon", []string{"emacs-nox; rm -rf /"}},
		{"shell pipe", []string{"jq|cat"}},
		{"shell subshell", []string{"$(id)"}},
		{"shell backticks", []string{"`id`"}},
		{"shell redirect", []string{"jq>/tmp/pwn"}},
		{"shell ampersand", []string{"jq&&id"}},
		{"leading double dash option", []string{"--allow-unauthenticated"}},
		{"leading single dash option", []string{"-o"}},
		{"leading dot", []string{".hidden"}},
		{"leading plus", []string{"+plus"}},
		{"version pin equals", []string{"pkg=1.0"}},
		{"path traversal", []string{"../foo"}},
		{"local deb path", []string{"./evil.deb"}},
		{"absolute path", []string{"/tmp/evil.deb"}},
		{"arch colon", []string{"libc6:amd64"}},
		{"double quotes", []string{`"jq"`}},
		{"single quotes", []string{`'jq'`}},
		{"internal space", []string{"emacs-nox ffmpeg"}},
		{"internal newline", []string{"emacs-nox\nRUN id"}},
		{"trailing newline", []string{"emacs-nox\n"}},
		{"bare newline", []string{"\n"}},
		{"carriage return", []string{"emacs-nox\r"}},
		{"uppercase", []string{"Emacs-Nox"}},
		{"too long 65 chars", []string{"a" + strings.Repeat("b", 64)}},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ValidateAptPackages(tc.raw); err == nil {
				t.Fatalf("expected error for %q (%#v), got %#v", tc.name, tc.raw, got)
			}
		})
	}
}

func TestParseAptPackageInput(t *testing.T) {
	parsed := ParseAptPackageInput("emacs-nox, ffmpeg\n  ripgrep\tsqlite3\r\ng++")
	got, err := ValidateAptPackages(parsed)
	if err != nil {
		t.Fatalf("ValidateAptPackages(ParseAptPackageInput): %v", err)
	}
	want := []string{"emacs-nox", "ffmpeg", "ripgrep", "sqlite3", "g++"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	// Malicious free-form inputs split via ParseAptPackageInput must still fail ValidateAptPackages.
	for _, attack := range []string{
		"emacs-nox; rm -rf /",
		"ffmpeg --option",
		"jq, pkg=1.0",
		"../foo",
	} {
		if res, err := ValidateAptPackages(ParseAptPackageInput(attack)); err == nil {
			t.Fatalf("expected ParseAptPackageInput + ValidateAptPackages to reject %q, got %#v", attack, res)
		}
	}
}
