package bashgate

import "strings"

type globAtomKind uint8

const (
	atomLiteral globAtomKind = iota
	atomStar
	atomAny
	atomClass
)

type globAtom struct {
	kind    globAtomKind
	ch      rune
	negated bool
	ranges  [][2]rune
}

func parseGlobAtoms(pattern string) []globAtom {
	p := []rune(pattern)
	atoms := make([]globAtom, 0, len(p))
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			if i+1 < len(p) {
				i++
				atoms = append(atoms, globAtom{kind: atomLiteral, ch: p[i]})
			} else {
				atoms = append(atoms, globAtom{kind: atomLiteral, ch: '\\'})
			}
		case '*':
			// Collapse consecutive '*' (including '**') into a single star.
			if len(atoms) == 0 || atoms[len(atoms)-1].kind != atomStar {
				atoms = append(atoms, globAtom{kind: atomStar})
			}
		case '?':
			atoms = append(atoms, globAtom{kind: atomAny})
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
				atoms = append(atoms, globAtom{kind: atomLiteral, ch: '['})
			} else {
				atoms = append(atoms, globAtom{kind: atomClass, negated: neg, ranges: ranges})
				i = j
			}
		default:
			atoms = append(atoms, globAtom{kind: atomLiteral, ch: p[i]})
		}
	}
	return atoms
}

func matchGlobAtom(a globAtom, r rune) bool {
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

func globAtomNonEmpty(a globAtom) bool {
	switch a.kind {
	case atomLiteral, atomAny:
		return true
	case atomClass:
		if a.negated {
			return true
		}
		return len(a.ranges) > 0
	default:
		return false
	}
}

// MatchGlob reports whether text matches pattern using Ratchet's bash-gate
// glob semantics:
//   - '*' (and '**') matches any sequence of 0 or more runes, including '/' and whitespace.
//   - '?' matches any single rune.
//   - '[abc]', '[a-z]', '[!a-z]' / '[^a-z]' match a single rune class (unclosed '[' is literal).
//   - '\x' matches rune x literally.
//   - Matching is case-sensitive and runs in guaranteed O(|pattern| * |text|) time
//     with zero exponential backtracking.
func MatchGlob(pattern, text string) bool {
	atoms := parseGlobAtoms(pattern)
	t := []rune(text)

	// Standard greedy-star backtracking with remembered last star position:
	// guaranteed O(|atoms| * |t|) worst-case, O(|atoms| + |t|) typical.
	ai, ti := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(t) {
		if ai < len(atoms) && atoms[ai].kind == atomStar {
			starIdx = ai
			matchIdx = ti
			ai++
		} else if ai < len(atoms) && matchGlobAtom(atoms[ai], t[ti]) {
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

// TmplKind classifies one atom in a command wildcard template.
type TmplKind uint8

const (
	// TmplLit matches a single exact rune.
	TmplLit TmplKind = iota
	// TmplOptSpace matches either a single space ' ' or the empty string (used
	// for spaces adjacent to an unquoted dynamic word that may expand to zero words).
	TmplOptSpace
	// TmplStar matches zero or more arbitrary runes (a dynamic expansion or brace).
	TmplStar
)

// TmplAtom is one element in a parsed command's wildcard template.
type TmplAtom struct {
	Kind TmplKind
	Ch   rune
}

// maxIntersectCells bounds DP work for GlobIntersectsTemplate (DoS guard).
const maxIntersectCells = 4_000_000

// GlobIntersectsTemplate reports whether there exists at least one concrete
// command string accepted by BOTH the rule glob pattern AND the command
// wildcard template tmpl.
//
// Runs in O(|pattern| * |tmpl|) time and O(|tmpl|) memory; fails conservative
// (returns true) if the DP product exceeds maxIntersectCells.
func GlobIntersectsTemplate(pattern string, tmpl []TmplAtom) bool {
	pAtoms := parseGlobAtoms(pattern)
	n := len(pAtoms)
	m := len(tmpl)
	if (n+1)*(m+1) > maxIntersectCells {
		return true
	}

	cur := make([]bool, m+1)
	next := make([]bool, m+1)
	cur[0] = true

	closeRow := func(row []bool, pi int) {
		for j := 0; j < m; j++ {
			if !row[j] {
				continue
			}
			if tmpl[j].Kind == TmplStar || tmpl[j].Kind == TmplOptSpace {
				row[j+1] = true
			}
			if pi < n && pAtoms[pi].kind == atomStar {
				row[j+1] = true
			}
		}
	}

	for i := 0; i < n; i++ {
		closeRow(cur, i)
		for k := range next {
			next[k] = false
		}
		pa := pAtoms[i]
		for j := 0; j <= m; j++ {
			if !cur[j] {
				continue
			}
			if pa.kind == atomStar {
				next[j] = true
				continue
			}
			if j >= m {
				continue
			}
			switch tmpl[j].Kind {
			case TmplLit:
				if matchGlobAtom(pa, tmpl[j].Ch) {
					next[j+1] = true
				}
			case TmplOptSpace:
				if matchGlobAtom(pa, ' ') {
					next[j+1] = true
				}
			case TmplStar:
				if globAtomNonEmpty(pa) {
					next[j] = true
				}
			}
		}
		cur, next = next, cur
	}
	closeRow(cur, n)
	return cur[m]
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
