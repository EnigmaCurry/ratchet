package model

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// MaxAptPackages is the maximum number of extra Debian/Ubuntu apt packages that
// may be configured on a single Pod.
const MaxAptPackages = 64

var aptPackageNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,63}$`)

// ParseAptPackageInput splits free-form user input (newline-, comma-, or
// whitespace-separated package names) into raw candidate tokens suitable for
// ValidateAptPackages.
func ParseAptPackageInput(text string) []string {
	tokens := strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == ','
	})
	if len(tokens) == 0 {
		return nil
	}
	return tokens
}

// ValidateAptPackages trims horizontal whitespace, skips empty tokens,
// deduplicates preserving order, enforces at most MaxAptPackages (64) packages,
// and validates every package name against strict Debian package syntax
// (^[a-z0-9][a-z0-9+.-]{0,63}$).
func ValidateAptPackages(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > 4096 {
		return nil, fmt.Errorf("too many apt packages: maximum is %d", MaxAptPackages)
	}
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, item := range raw {
		if strings.ContainsAny(item, "\r\n") {
			return nil, fmt.Errorf("invalid apt package name %q: newlines are not allowed", item)
		}
		pkg := strings.TrimSpace(item)
		if pkg == "" {
			continue
		}
		if !aptPackageNameRe.MatchString(pkg) {
			return nil, fmt.Errorf("invalid apt package name %q: must match ^[a-z0-9][a-z0-9+.-]{0,63}$", pkg)
		}
		if seen[pkg] {
			continue
		}
		seen[pkg] = true
		out = append(out, pkg)
		if len(out) > MaxAptPackages {
			return nil, fmt.Errorf("too many apt packages: maximum is %d", MaxAptPackages)
		}
	}
	return out, nil
}
