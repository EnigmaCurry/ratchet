package bashgate

import "strings"

// MatchGlob reports whether text matches pattern using Ratchet's bash-gate
// glob semantics:
//   - '*' (and '**') matches any sequence of 0 or more runes, including '/' and whitespace.
//   - '?' matches any single rune.
//   - '[abc]', '[a-z]', '[!a-z]' / '[^a-z]' match a single rune class (unclosed '[' is literal).
//   - '\x' matches rune x literally.
//   - Matching is case-sensitive and runs in guaranteed O(|pattern| * |text|) time
//     with zero exponential backtracking.
func MatchGlob(pattern, text string) bool {
	p := []rune(pattern)
	t := []rune(text)

	// Tokenize pattern into match atoms so escapes and character classes are
	// handled cleanly in a linear-memory two-pointer / DP matcher.
	type atomKind int
	const (
		atomLiteral atomKind = iota
		atomStar
		atomAny
		atomClass
	)
	type atom struct {
		kind    atomKind
		ch      rune
		negated bool
		ranges  [][2]rune
	}

	atoms := make([]atom, 0, len(p))
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			if i+1 < len(p) {
				i++
				atoms = append(atoms, atom{kind: atomLiteral, ch: p[i]})
			} else {
				atoms = append(atoms, atom{kind: atomLiteral, ch: '\\'})
			}
		case '*':
			// Collapse consecutive '*' (including '**') into a single star.
			if len(atoms) == 0 || atoms[len(atoms)-1].kind != atomStar {
				atoms = append(atoms, atom{kind: atomStar})
			}
		case '?':
			atoms = append(atoms, atom{kind: atomAny})
		case '[':
			// Parse character class up to matching ']'.
			j := i + 1
			neg := false
			if j < len(p) && (p[j] == '!' || p[j] == '^') {
				neg = true
				j++
			}
			var ranges [][2]rune
			closed := false
			first := true
			for j < len(p) {
				if p[j] == ']' && !first {
					closed = true
					break
				}
				first = false
				lo := p[j]
				if lo == '\\' && j+1 < len(p) {
					j++
					lo = p[j]
				}
				if j+2 < len(p) && p[j+1] == '-' && p[j+2] != ']' {
					hi := p[j+2]
					j += 2
					if hi == '\\' && j+1 < len(p) {
						j++
						hi = p[j]
					}
					if lo <= hi {
						ranges = append(ranges, [2]rune{lo, hi})
					} else {
						ranges = append(ranges, [2]rune{hi, lo})
					}
				} else {
					ranges = append(ranges, [2]rune{lo, lo})
				}
				j++
			}
			if !closed {
				// Unclosed '[': treat as literal '['.
				atoms = append(atoms, atom{kind: atomLiteral, ch: '['})
			} else {
				atoms = append(atoms, atom{kind: atomClass, negated: neg, ranges: ranges})
				i = j
			}
		default:
			atoms = append(atoms, atom{kind: atomLiteral, ch: p[i]})
		}
	}

	matchAtom := func(a atom, r rune) bool {
		switch a.kind {
		case atomAny:
			return true
		case atomLiteral:
			return a.ch == r
		case atomClass:
			in := false
			for _, rg := range a.ranges {
				if r >= rg[0] && r <= rg[1] {
					in = true
					break
				}
			}
			if a.negated {
				return !in
			}
			return in
		default:
			return false
		}
	}

	// Standard greedy-star backtracking with remembered last star position:
	// guaranteed O(|atoms| * |t|) worst-case, O(|atoms| + |t|) typical.
	ai, ti := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(t) {
		if ai < len(atoms) && atoms[ai].kind == atomStar {
			starIdx = ai
			matchIdx = ti
			ai++
		} else if ai < len(atoms) && matchAtom(atoms[ai], t[ti]) {
			ai++
			ti++
		} else if starIdx != -1 {
			ai = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for ai < len(atoms) && atoms[ai].kind == atomStar {
		ai++
	}
	return ai == len(atoms)
}

// EscapeGlobLiteral escapes glob metacharacters in s so it matches literally.
func EscapeGlobLiteral(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
