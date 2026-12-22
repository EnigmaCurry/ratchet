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
			if a, end, closed := parseGlobClass(p, i); closed {
				atoms = append(atoms, a)
				i = end
			} else {
				// Unclosed '[': treat as literal '['.
				atoms = append(atoms, globAtom{kind: atomLiteral, ch: '['})
			}
		default:
			atoms = append(atoms, globAtom{kind: atomLiteral, ch: p[i]})
		}
	}
	return atoms
}

// parseGlobClass parses the character class at p[i] == '['. end is the index of
// the closing ']'.
func parseGlobClass(p []rune, i int) (atom globAtom, end int, ok bool) {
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
		return globAtom{}, 0, false
	}
	return globAtom{kind: atomClass, negated: neg, ranges: ranges}, j, true
}

func matchGlobAtom(a globAtom, r rune) bool {
	if r < 0 { // sepRune, tildeRune: not a character
		return a.kind == atomLiteral && a.ch == r
	}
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
	return matchGlobAtoms(parseGlobAtoms(pattern), []rune(text))
}

func matchGlobAtoms(atoms []globAtom, t []rune) bool {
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
	// TmplLoopStart and TmplLoopEnd enclose a word that can become several file
	// names of the same form: the end may go back to the start after a space.
	TmplLoopStart
	TmplLoopEnd
	// TmplSkipStart and TmplSkipEnd enclose atoms that may be left out. Neither
	// pair is ever nested in another.
	TmplSkipStart
	TmplSkipEnd
)

// TmplAtom is one element in a parsed command's wildcard template.
type TmplAtom struct {
	Kind TmplKind
	Ch   rune
	// InName marks the TmplStar of a file name wildcard. It matches no '/', and
	// a space it matches is part of the name: it does not separate words.
	InName bool
}

// isTmplBreak is true for atoms at which a word begins or ends.
func isTmplBreak(a TmplAtom) bool {
	switch a.Kind {
	case TmplLit:
		return a.Ch == ' '
	case TmplStar:
		return false
	}
	return true
}

// jumpTargets returns, for each TmplLoopEnd, the index of its start and, for
// each TmplSkipStart, the index after its end.
func jumpTargets(tmpl []TmplAtom) (targets []int, loops bool) {
	open := -1
	for j, a := range tmpl {
		switch a.Kind {
		case TmplLoopStart, TmplSkipStart, TmplLoopEnd, TmplSkipEnd:
			if targets == nil {
				targets = make([]int, len(tmpl))
			}
		}
		switch a.Kind {
		case TmplLoopStart:
			targets[j] = j
		case TmplSkipStart:
			targets[j], open = len(tmpl), j
		case TmplSkipEnd:
			if open >= 0 {
				targets[open] = j + 1
			}
		case TmplLoopEnd:
			loops = true
			for k := j; k >= 0; k-- {
				if tmpl[k].Kind == TmplLoopStart {
					targets[j] = k
					break
				}
			}
		}
	}
	return targets, loops
}

// nameHasSpace reports whether the space at pattern[i] can be one inside a file
// name. Next to a wildcard or before an option it stands between two words.
func nameHasSpace(pattern []globAtom, i int) bool {
	return i+1 < len(pattern) && pattern[i+1].kind == atomLiteral && pattern[i+1].ch != '-'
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

	targets, loops := jumpTargets(tmpl)
	closeRow := func(row []bool, pi int) {
		star := pi < n && pAtoms[pi].kind == atomStar
		// Going back once is enough: a second pass then reaches all the rest.
		for pass := 0; pass == 0 || pass == 1 && star && loops; pass++ {
			for j := 0; j < m; j++ {
				if !row[j] {
					continue
				}
				if star || tmpl[j].Kind != TmplLit {
					row[j+1] = true
				}
				if tmpl[j].Kind == TmplSkipStart || star && tmpl[j].Kind == TmplLoopEnd {
					row[targets[j]] = true
				}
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
				if tmpl[j].InName && pa.kind == atomLiteral && (pa.ch == '/' || pa.ch == ' ' && !nameHasSpace(pAtoms, i)) {
					continue
				}
				if globAtomNonEmpty(pa) {
					next[j] = true
				}
			case TmplLoopEnd:
				if matchGlobAtom(pa, ' ') {
					next[targets[j]] = true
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

// ---------------------------------------------------------------------------
// GNU long-option prefix matching for ASK rules only (R5-B4 / Ruling C)
// ---------------------------------------------------------------------------

func isLongOptNameRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-'
}

// extractPatternLongOptions returns all literal `--name` long options present
// in an ASK rule glob pattern (e.g. `rm *--force*` -> `["--force"]`).
func extractPatternLongOptions(pattern string) []string {
	runes := []rune(pattern)
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(runes); i++ {
		if runes[i] == '\\' && i+1 < len(runes) {
			i++
			continue
		}
		if i+2 < len(runes) && runes[i] == '-' && runes[i+1] == '-' && isLongOptNameRune(runes[i+2]) && runes[i+2] != '-' {
			j := i + 2
			for j < len(runes) && isLongOptNameRune(runes[j]) {
				j++
			}
			opt := string(runes[i:j])
			if !seen[opt] {
				seen[opt] = true
				out = append(out, opt)
			}
			i = j - 1
		}
	}
	return out
}

// longOptAbbrevMatches reports whether command option token `--xyz` (without
// `=value`) is a valid GNU long-option prefix (at least `--` plus one char) of
// fullOpt from an ASK rule.
func longOptAbbrevMatches(cmdOpt, fullOpt string) bool {
	if len(cmdOpt) < 3 || !strings.HasPrefix(cmdOpt, "--") || cmdOpt[2] == '-' {
		return false
	}
	return strings.HasPrefix(fullOpt, cmdOpt)
}

// isBundledShortOpt reports whether tok is a single-dash multi-letter ASCII
// short-option cluster such as "-fr", "-vrf", or "-uf".
func isBundledShortOpt(tok string) bool {
	if len(tok) < 3 || tok[0] != '-' || tok[1] == '-' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// unbundleShortOpts splits bundled single-dash ASCII short options
// (e.g. "-fr" -> "-f -r", "-uf" -> "-u -f") for ASK-rule matching only.
// ALLOW rules MUST NEVER call this.
func unbundleShortOpts(text string) (string, bool) {
	tokens := strings.Split(text, " ")
	changed := false
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if isBundledShortOpt(tok) {
			changed = true
			for i := 1; i < len(tok); i++ {
				out = append(out, "-"+string(tok[i]))
			}
			continue
		}
		out = append(out, tok)
	}
	if !changed {
		return text, false
	}
	return strings.Join(out, " "), true
}

// unbundleShortOptsTemplate splits static bundled single-dash ASCII short
// options in a wildcard template for ASK-rule matching only.
func unbundleShortOptsTemplate(tmpl []TmplAtom) ([]TmplAtom, bool) {
	n := len(tmpl)
	out := make([]TmplAtom, 0, n)
	changed := false
	i := 0
	for i < n {
		atBoundary := i == 0 || isTmplBreak(tmpl[i-1])
		if atBoundary && tmpl[i].Kind == TmplLit {
			j := i
			for j < n && tmpl[j].Kind == TmplLit && tmpl[j].Ch != ' ' {
				j++
			}
			atEnd := j == n || isTmplBreak(tmpl[j])
			if atEnd {
				var b strings.Builder
				for k := i; k < j; k++ {
					b.WriteRune(tmpl[k].Ch)
				}
				tok := b.String()
				if isBundledShortOpt(tok) {
					changed = true
					for k := 1; k < len(tok); k++ {
						if k > 1 {
							out = append(out, TmplAtom{Kind: TmplLit, Ch: ' '})
						}
						out = append(out, TmplAtom{Kind: TmplLit, Ch: '-'}, TmplAtom{Kind: TmplLit, Ch: rune(tok[k])})
					}
					i = j
					continue
				}
			}
		}
		out = append(out, tmpl[i])
		i++
	}
	if !changed {
		return tmpl, false
	}
	return out, true
}

// MatchGlobForAsk matches an ASK rule glob pattern against a static command
// string. In addition to standard MatchGlob:
//  1. Bundled short options before "--" (e.g. "-fr", "-uf") are also checked
//     in unbundled form ("-f -r", "-u -f").
//  2. Any command token `--xyz` (at least `--` + 1 char, with or without
//     `=value`) that is a prefix of a long-option literal `--full` in pattern
//     is treated as potentially matching `--full` (both with `=value` and bare
//     `--full`).
//
// ALLOW rules MUST NEVER call this function.
func MatchGlobForAsk(pattern, text string) bool {
	if MatchGlob(pattern, text) {
		return true
	}
	candidates := []string{text}
	if unbundled, changed := unbundleShortOpts(text); changed {
		if MatchGlob(pattern, unbundled) {
			return true
		}
		candidates = append(candidates, unbundled)
	}
	ruleOpts := extractPatternLongOptions(pattern)
	if len(ruleOpts) == 0 {
		return false
	}
	for _, cand := range candidates {
		tokens := strings.Split(cand, " ")
		for _, fullOpt := range ruleOpts {
			changed := false
			withVal := make([]string, len(tokens))
			bare := make([]string, len(tokens))
			for i, tok := range tokens {
				withVal[i] = tok
				bare[i] = tok
				opt := tok
				suffix := ""
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					opt = tok[:eq]
					suffix = tok[eq:]
				}
				if longOptAbbrevMatches(opt, fullOpt) && (opt != fullOpt || suffix != "") {
					withVal[i] = fullOpt + suffix
					bare[i] = fullOpt
					changed = true
				}
			}
			if changed {
				if MatchGlob(pattern, strings.Join(withVal, " ")) || MatchGlob(pattern, strings.Join(bare, " ")) {
					return true
				}
			}
		}
		// Combined pass when a rule names multiple distinct long options.
		if len(ruleOpts) > 1 {
			changed := false
			withVal := make([]string, len(tokens))
			bare := make([]string, len(tokens))
			for i, tok := range tokens {
				withVal[i] = tok
				bare[i] = tok
				opt := tok
				suffix := ""
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					opt = tok[:eq]
					suffix = tok[eq:]
				}
				for _, fullOpt := range ruleOpts {
					if longOptAbbrevMatches(opt, fullOpt) && (opt != fullOpt || suffix != "") {
						withVal[i] = fullOpt + suffix
						bare[i] = fullOpt
						changed = true
						break
					}
				}
			}
			if changed {
				if MatchGlob(pattern, strings.Join(withVal, " ")) || MatchGlob(pattern, strings.Join(bare, " ")) {
					return true
				}
			}
		}
	}
	return false
}

// GlobIntersectsTemplateForAsk checks whether an ASK rule glob pattern could
// intersect a dynamic command wildcard template, additionally unbundling
// static short-option clusters and expanding any static `--xyz` (or `--xyz=...`)
// literal token in tmpl that is a GNU long-option prefix of a long-option
// literal in pattern.
func GlobIntersectsTemplateForAsk(pattern string, tmpl []TmplAtom) bool {
	if GlobIntersectsTemplate(pattern, tmpl) {
		return true
	}
	candidates := [][]TmplAtom{tmpl}
	if unbundled, changed := unbundleShortOptsTemplate(tmpl); changed {
		if GlobIntersectsTemplate(pattern, unbundled) {
			return true
		}
		candidates = append(candidates, unbundled)
	}
	ruleOpts := extractPatternLongOptions(pattern)
	if len(ruleOpts) == 0 {
		return false
	}
	for _, cand := range candidates {
		for _, fullOpt := range ruleOpts {
			expandedWithVal, expandedBare, changed := expandTemplateLongOpts(cand, []string{fullOpt})
			if changed {
				if GlobIntersectsTemplate(pattern, expandedWithVal) || GlobIntersectsTemplate(pattern, expandedBare) {
					return true
				}
			}
		}
		// Combined pass when a rule names multiple distinct long options, matching MatchGlobForAsk.
		if len(ruleOpts) > 1 {
			expandedWithVal, expandedBare, changed := expandTemplateLongOpts(cand, ruleOpts)
			if changed {
				if GlobIntersectsTemplate(pattern, expandedWithVal) || GlobIntersectsTemplate(pattern, expandedBare) {
					return true
				}
			}
		}
	}
	return false
}

func expandTemplateLongOpts(tmpl []TmplAtom, ruleOpts []string) (withVal, bare []TmplAtom, changed bool) {
	n := len(tmpl)
	i := 0
	for i < n {
		// Detect token boundary: start of template or right after space/optspace.
		atBoundary := i == 0 || isTmplBreak(tmpl[i-1])
		if atBoundary && i+2 < n &&
			tmpl[i].Kind == TmplLit && tmpl[i].Ch == '-' &&
			tmpl[i+1].Kind == TmplLit && tmpl[i+1].Ch == '-' &&
			tmpl[i+2].Kind == TmplLit && isLongOptNameRune(tmpl[i+2].Ch) && tmpl[i+2].Ch != '-' {
			// Scan contiguous literal option name up to '=', space, optspace, or star.
			j := i + 2
			for j < n && tmpl[j].Kind == TmplLit && isLongOptNameRune(tmpl[j].Ch) {
				j++
			}
			var b strings.Builder
			for k := i; k < j; k++ {
				b.WriteRune(tmpl[k].Ch)
			}
			cmdOpt := b.String()
			atEnd := j == n || isTmplBreak(tmpl[j]) || tmpl[j].Kind == TmplLit && tmpl[j].Ch == '='
			hasEq := j < n && tmpl[j].Kind == TmplLit && tmpl[j].Ch == '='
			if atEnd {
				matchedFull := ""
				for _, fullOpt := range ruleOpts {
					if longOptAbbrevMatches(cmdOpt, fullOpt) && (cmdOpt != fullOpt || hasEq) {
						matchedFull = fullOpt
						break
					}
				}
				if matchedFull != "" {
					changed = true
					for _, r := range matchedFull {
						a := TmplAtom{Kind: TmplLit, Ch: r}
						withVal = append(withVal, a)
						bare = append(bare, a)
					}
					if hasEq {
						// Consume `=value` up to next space/optspace for bare form.
						k := j
						for k < n && !isTmplBreak(tmpl[k]) {
							withVal = append(withVal, tmpl[k])
							k++
						}
						i = k
						continue
					}
					i = j
					continue
				}
			}
		}
		withVal = append(withVal, tmpl[i])
		bare = append(bare, tmpl[i])
		i++
	}
	return withVal, bare, changed
}
