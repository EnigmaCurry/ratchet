package tts

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// DefaultPronunciations returns the built-in global TTS pronunciation guide as
// a fresh slice (safe for callers to mutate).
func DefaultPronunciations() []model.TTSPronunciationRule {
	return []model.TTSPronunciationRule{
		{Term: "doctl", Spoken: "Doe cuttle"},
		{Term: "d.rymcg.tech", Spoken: "D dot rye mik Jee dot tech"},
	}
}

// NormalizePronunciations canonicalizes a user-supplied rule list: trims both
// fields, collapses internal newline/tab runs to single spaces, drops empty
// entries, caps lengths (Term 160 runes / Spoken 320 runes) and total count
// (250 rules), and deduplicates case-insensitively on Term while preserving the
// user's display order (a later duplicate's Spoken overwrites the earlier slot
// in place, so last-edit wins without changing position). The result is always
// non-nil.
func NormalizePronunciations(in []model.TTSPronunciationRule) []model.TTSPronunciationRule {
	out := []model.TTSPronunciationRule{}
	seen := make(map[string]int, len(in))
	for _, r := range in {
		term := capRunesTTS(strings.TrimSpace(collapseInlineWhitespace(r.Term)), 160)
		spoken := capRunesTTS(strings.TrimSpace(collapseInlineWhitespace(r.Spoken)), 320)
		if term == "" || spoken == "" {
			continue
		}
		key := strings.ToLower(term)
		if idx, ok := seen[key]; ok {
			out[idx].Spoken = spoken
			continue
		}
		seen[key] = len(out)
		out = append(out, model.TTSPronunciationRule{Term: term, Spoken: spoken})
		if len(out) >= 250 {
			break
		}
	}
	return out
}

// ParsePronunciationsJSON decodes a user's stored pronunciation JSON. An empty
// string means "never customized" and returns the defaults with isCustom=false;
// any valid JSON array (including "[]") returns the normalized list with
// isCustom=true. Invalid JSON falls back to the defaults with isCustom=false.
func ParsePronunciationsJSON(raw string) ([]model.TTSPronunciationRule, bool) {
	if strings.TrimSpace(raw) == "" {
		return DefaultPronunciations(), false
	}
	var parsed []model.TTSPronunciationRule
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return DefaultPronunciations(), false
	}
	return NormalizePronunciations(parsed), true
}

// ApplyPronunciations rewrites text in a single left-to-right pass, replacing
// the longest matching Term at each position with its Spoken form. Matching is
// case-insensitive and rune-aware, word-boundary guarded, and never re-scans
// substituted output, so recursive/infinite replacement is impossible.
func ApplyPronunciations(text string, rules []model.TTSPronunciationRule) string {
	if text == "" || len(rules) == 0 {
		return text
	}

	type ref struct {
		term    []rune
		termStr string
		spoken  string
	}
	refs := make([]ref, 0, len(rules))
	for _, r := range rules {
		term := strings.TrimSpace(r.Term)
		if term == "" || r.Spoken == "" {
			continue
		}
		termRunes := []rune(term)
		refs = append(refs, ref{term: termRunes, termStr: string(termRunes), spoken: r.Spoken})
	}
	if len(refs) == 0 {
		return text
	}
	// Longest match first, stable so ties keep the caller's display order.
	sort.SliceStable(refs, func(i, j int) bool { return len(refs[i].term) > len(refs[j].term) })

	textRunes := []rune(text)
	var out strings.Builder
	out.Grow(len(textRunes))
	for ri := 0; ri < len(textRunes); {
		if n := pauseMarkerRuneLen(textRunes[ri:]); n > 0 {
			for _, r := range textRunes[ri : ri+n] {
				out.WriteRune(r)
			}
			ri += n
			continue
		}
		matched := false
		for _, rr := range refs {
			tLen := len(rr.term)
			if ri+tLen > len(textRunes) {
				continue
			}
			if !strings.EqualFold(string(textRunes[ri:ri+tLen]), rr.termStr) {
				continue
			}
			// Boundary guards: never match inside a longer word/identifier.
			if isWordRune(rr.term[0]) && ri > 0 && isWordRune(textRunes[ri-1]) {
				continue
			}
			if isWordRune(rr.term[tLen-1]) && ri+tLen < len(textRunes) && isWordRune(textRunes[ri+tLen]) {
				continue
			}
			out.WriteString(rr.spoken)
			ri += tLen
			matched = true
			break
		}
		if !matched {
			out.WriteRune(textRunes[ri])
			ri++
		}
	}
	return out.String()
}

// pauseMarkerRuneLen returns the rune length of a leading Caramel pause tag
// (<p:\d+>) at rs[0:], or 0 when rs does not begin with one.
func pauseMarkerRuneLen(rs []rune) int {
	if len(rs) < 5 || rs[0] != '<' || (rs[1] != 'p' && rs[1] != 'P') || rs[2] != ':' {
		return 0
	}
	i := 3
	for i < len(rs) && rs[i] >= '0' && rs[i] <= '9' {
		i++
	}
	if i == 3 || i >= len(rs) || rs[i] != '>' {
		return 0
	}
	return i + 1
}

// isWordRune reports whether r is a letter or digit (i.e. part of a word).
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// collapseInlineWhitespace replaces each internal run of newlines/tabs with a
// single space, preserving ordinary spaces.
func collapseInlineWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inRun := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			if !inRun {
				b.WriteByte(' ')
				inRun = true
			}
			continue
		}
		inRun = false
		b.WriteRune(r)
	}
	return b.String()
}

// capRunesTTS truncates s to at most n runes.
func capRunesTTS(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
