package bashgate

import (
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// maxBraceWords bounds what one word may expand to.
const maxBraceWords = 256

// maxBraceDepth bounds the groups in one word, nested or in a row.
const maxBraceDepth = 16

// braceRune is one character of a word, with quotes already removed.
type braceRune struct {
	r      rune
	quoted bool
}

// expandBraces returns the words that bash makes of w, as long as w is fixed
// text apart from its braces. nil means that this cannot be told.
func (p *astExtractor) expandBraces(w *syntax.Word) []parsedWord {
	var in []braceRune
	add := func(s string, quoted bool) {
		for _, r := range s {
			in = append(in, braceRune{r, quoted})
		}
	}
	for _, part := range w.Parts {
		switch pt := part.(type) {
		case *syntax.Lit:
			rs := []rune(pt.Value)
			for i := 0; i < len(rs); i++ {
				if rs[i] == '\\' {
					if i++; i == len(rs) || rs[i] == '\n' {
						return nil
					}
					in = append(in, braceRune{rs[i], true})
					continue
				}
				in = append(in, braceRune{rs[i], false})
			}
		case *syntax.SglQuoted:
			if pt.Dollar || pt.Value == "" {
				return nil // an empty pair of quotes changes which words are dropped, and ~
			}
			add(pt.Value, true)
		case *syntax.DblQuoted:
			if len(pt.Parts) == 0 {
				return nil
			}
			for _, sub := range pt.Parts {
				lit, ok := sub.(*syntax.Lit)
				if !ok || pt.Dollar {
					return nil
				}
				add(unescapeDblQuotedLit(lit.Value), true)
			}
		default:
			return nil
		}
	}
	words, ok := braceWords(in, 0)
	if !ok {
		return nil
	}
	if p.nodes += len(words); p.nodes > MaxASTNodes {
		return nil
	}
	out := make([]parsedWord, 0, len(words))
	for _, rs := range words {
		if len(rs) == 0 {
			continue // bash drops an empty word
		}
		pw := parsedWord{}
		var text strings.Builder
		for _, c := range rs {
			text.WriteRune(c.r)
			kind := TmplLit
			if !c.quoted && strings.ContainsRune("*?[", c.r) {
				kind = TmplStar
				pw.hasUnquotedGlob, pw.dynamic, pw.unquoted = true, true, true
			}
			if kind == TmplStar {
				pw.parts = append(pw.parts, TmplAtom{Kind: TmplStar})
			} else {
				pw.parts = append(pw.parts, TmplAtom{Kind: TmplLit, Ch: c.r})
			}
		}
		pw.text = text.String()
		if rs[0].r == '~' && !rs[0].quoted {
			if pw.text != "~" && (!strings.HasPrefix(pw.text, "~/") || rs[1].quoted) {
				return nil
			}
			pw.tilde = true
		}
		if assignLikeStart.MatchString(pw.text) && strings.Contains(pw.text, "~") {
			return nil
		}
		out = append(out, pw)
	}
	return out
}

// braceWords expands the braces of one word. It gives up on unbalanced braces
// and on sequences other than numbers and single letters.
func braceWords(in []braceRune, depthNow int) ([][]braceRune, bool) {
	if depthNow > maxBraceDepth {
		return nil, false
	}
	open := -1
	for i, c := range in {
		if !c.quoted && c.r == '{' {
			open = i
			break
		}
		if !c.quoted && c.r == '}' {
			return nil, false
		}
	}
	if open < 0 {
		return [][]braceRune{in}, true
	}
	depth, closed, from := 0, -1, open+1
	var items [][]braceRune
	for i := open; i < len(in) && closed < 0; i++ {
		switch c := in[i]; {
		case c.quoted:
		case c.r == '{':
			depth++
		case c.r == '}':
			if depth--; depth == 0 {
				items = append(items, in[from:i])
				closed = i
			}
		case c.r == ',' && depth == 1:
			items = append(items, in[from:i])
			from = i + 1
		}
	}
	if closed < 0 {
		return nil, false
	}
	var middle [][]braceRune
	if len(items) == 1 {
		seq, isSeq, ok := braceSequence(items[0])
		if !ok {
			return nil, false
		}
		if isSeq {
			middle = seq
		} else {
			inner, ok := braceWords(items[0], depthNow+1)
			if !ok {
				return nil, false
			}
			for _, w := range inner {
				middle = append(middle, append(append([]braceRune{{'{', true}}, w...), braceRune{'}', true}))
			}
		}
	} else {
		for _, item := range items {
			inner, ok := braceWords(item, depthNow+1)
			if !ok {
				return nil, false
			}
			if middle = append(middle, inner...); len(middle) > maxBraceWords {
				return nil, false
			}
		}
	}
	rest, ok := braceWords(in[closed+1:], depthNow+1)
	if !ok || len(rest)*len(middle) > maxBraceWords {
		return nil, false
	}
	out := make([][]braceRune, 0, len(rest)*len(middle))
	for _, m := range middle {
		for _, r := range rest {
			out = append(out, append(append(append([]braceRune(nil), in[:open]...), m...), r...))
		}
	}
	return out, true
}

// braceSequence reads {1..5} and {a..e}. ok is false for a form with dots that
// is neither.
func braceSequence(item []braceRune) (out [][]braceRune, isSeq, ok bool) {
	var b strings.Builder
	for _, c := range item {
		b.WriteRune(c.r)
	}
	text := b.String()
	if !strings.Contains(text, "..") {
		return nil, false, true
	}
	for _, c := range item {
		if c.quoted {
			return nil, false, false
		}
	}
	from, to, _ := strings.Cut(text, "..")
	add := func(s string) {
		var w []braceRune
		for _, r := range s {
			w = append(w, braceRune{r, true})
		}
		out = append(out, w)
	}
	isLetter := func(s string) bool { return len(s) == 1 && (s[0]|0x20) >= 'a' && (s[0]|0x20) <= 'z' }
	if isLetter(from) && isLetter(to) && (from[0] < 'a') == (to[0] < 'a') {
		step := 1
		if from[0] > to[0] {
			step = -1
		}
		for c := int(from[0]); ; c += step {
			add(string(rune(c)))
			if c == int(to[0]) {
				return out, true, true
			}
		}
	}
	a, err1 := strconv.Atoi(from)
	z, err2 := strconv.Atoi(to)
	if err1 != nil || err2 != nil || strconv.Itoa(a) != from || strconv.Itoa(z) != to || a-z > maxBraceWords || z-a > maxBraceWords {
		return nil, false, false
	}
	step := 1
	if a > z {
		step = -1
	}
	for n := a; ; n += step {
		add(strconv.Itoa(n))
		if n == z {
			return out, true, true
		}
	}
}

// expandBraceWords puts the words of fixed brace expansions into the list.
func expandBraceWords(words []parsedWord) []parsedWord {
	var out []parsedWord
	for _, w := range words {
		if w.hasBrace && w.braces != nil {
			out = append(out, w.braces...)
		} else {
			out = append(out, w)
		}
	}
	return out
}
