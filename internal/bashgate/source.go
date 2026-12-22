package bashgate

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

// The gate reads a script with a Go parser, and bash reads it again. Where the
// two are known to disagree the script asks. Nothing here models what bash does
// with such text; it only finds text that is not plainly laid out.
// TestDifferentialAgainstBash and FuzzDifferentialAgainstBash compare the two.

// checkSourceBytes refuses characters that end up as something else in bash, or
// that a person cannot see: control characters (carriage return included) other
// than tab and newline, and text that is not UTF-8. It also refuses a lone
// backslash at the very end.
func checkSourceBytes(s string) string {
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			return "contains bytes that are not valid UTF-8 text"
		case r == 0:
			return "contains a NUL byte"
		case r == '\r':
			return "contains a carriage return, which bash does not treat as the end of a line; use plain line breaks"
		case r != '\t' && r != '\n' && unicode.IsControl(r):
			return fmt.Sprintf("contains a non-printable control character (0x%02x)", r)
		}
		i += n
	}
	if (len(s)-len(strings.TrimRight(s, `\`)))%2 == 1 {
		return "ends with a single backslash, which bash sometimes drops and sometimes keeps"
	}
	return ""
}

// isInvisibleRune reports non-ASCII spaces and characters without a shape of
// their own (direction marks, zero-width characters, ...).
func isInvisibleRune(r rune) bool {
	return r > 0x7e && (unicode.IsSpace(r) || unicode.In(r, unicode.Z, unicode.Cf, unicode.Co, unicode.Cs) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r) || r == 0x2800)
}

var (
	plainHeredocWord   = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*|'[A-Za-z_][A-Za-z0-9_]*'|"[A-Za-z_][A-Za-z0-9_]*")$`)
	continuationInGap  = regexp.MustCompile(`^[ \t](?:[ \t]|\\\n)*$`)
	heredocOpSpellings = map[syntax.RedirOperator]string{syntax.Hdoc: "<<", syntax.DashHdoc: "<<-"}
)

type byteRange struct{ from, to int }

func inRanges(rs []byteRange, at int) bool {
	for _, r := range rs {
		if at >= r.from && at < r.to {
			return true
		}
	}
	return false
}

// checkSourceLayout compares the parsed file with its text. It accepts a
// backslash-newline only in the blank space between two words of a top-level
// simple command, in the blank space around a top-level `&&`, `||` or `|` or after `;`, or as fixed text inside a here-document with a quoted
// delimiter; and a here-document only with a plain delimiter.
func checkSourceLayout(raw string, file *syntax.File) string {
	var gaps, quoted, fixedBodies, heredocLines []byteRange
	reason := ""
	fail := func(s string) {
		if reason == "" {
			reason = s
		}
	}
	span := func(n syntax.Node) byteRange {
		from, to := int(n.Pos().Offset()), int(n.End().Offset())
		if from < 0 || to > len(raw) || from > to {
			fail("has a layout that cannot be read safely")
			return byteRange{}
		}
		return byteRange{from, to}
	}
	text := func(r byteRange) string { return raw[r.from:r.to] }
	// afterOperator accepts the space between an operator and the next command.
	afterOperator := func(from int, next syntax.Node) {
		gap := byteRange{from, int(next.Pos().Offset())}
		if gap.from < gap.to && gap.to <= len(raw) && continuationInGap.MatchString(text(gap)) {
			gaps = append(gaps, gap)
		}
	}
	// beforeOperator accepts the space between a command and the operator behind it.
	beforeOperator := func(prev syntax.Node, to int) {
		gap := byteRange{int(prev.End().Offset()), to}
		if gap.from < gap.to && gap.to <= len(raw) && continuationInGap.MatchString(text(gap)) {
			gaps = append(gaps, gap)
		}
	}
	afterSemicolons := func(stmts []*syntax.Stmt) {
		for i := 0; i+1 < len(stmts); i++ {
			if at := int(stmts[i].Semicolon.Offset()); stmts[i].Semicolon.IsValid() && raw[at] == ';' {
				afterOperator(at+1, stmts[i+1])
			}
		}
	}

	var walk func(root syntax.Node, nested bool)
	walk = func(root syntax.Node, nested bool) {
		syntax.Walk(root, func(n syntax.Node) bool {
			if reason != "" {
				return false
			}
			switch x := n.(type) {
			case *syntax.CmdSubst:
				if x.Backquotes {
					fail(backquoteReason)
					return false
				}
				if r := checkSubstWithHeredoc(raw, x); r != "" {
					fail(r)
					return false
				}
				if !nested || n != root {
					for _, st := range x.Stmts {
						walk(st, true)
					}
					return false
				}
			case *syntax.File:
				afterSemicolons(x.Stmts)
			case *syntax.BinaryCmd:
				if !nested && (x.Op == syntax.AndStmt || x.Op == syntax.OrStmt || x.Op == syntax.Pipe) {
					beforeOperator(x.X, int(x.OpPos.Offset()))
					afterOperator(int(x.OpPos.Offset())+len(x.Op.String()), x.Y)
				}
			case *syntax.CallExpr:
				if nested {
					return true
				}
				for i := 1; i < len(x.Args); i++ {
					gap := byteRange{span(x.Args[i-1]).to, span(x.Args[i]).from}
					if gap.from < gap.to && continuationInGap.MatchString(text(gap)) {
						gaps = append(gaps, gap)
					}
				}
			case *syntax.SglQuoted, *syntax.DblQuoted:
				quoted = append(quoted, span(n))
			case *syntax.Redirect:
				op, isHdoc := heredocOpSpellings[x.Op]
				if !isHdoc || x.Word == nil {
					return true
				}
				word := text(span(x.Word))
				at := int(x.OpPos.Offset())
				if !plainHeredocWord.MatchString(word) || !strings.HasPrefix(raw[at:], op) ||
					strings.Trim(raw[at+len(op):span(x.Word).from], " \t") != "" {
					fail("uses a here-document whose end marker is not a plain word like EOF or 'EOF'")
					return false
				}
				marker := strings.Trim(word, `'"`)
				if !endsAlone(raw, x, marker) {
					fail("uses a here-document whose end marker does not stand alone on a line")
					return false
				}
				if x.Hdoc == nil {
					heredocLines = append(heredocLines, byteRange{at, len(raw)})
					return true
				}
				body := span(x.Hdoc)
				heredocLines = append(heredocLines, byteRange{at, body.from})
				quoted = append(quoted, body)
				for _, part := range x.Hdoc.Parts {
					if strings.Contains(text(span(part)), "\n") && !isLit(part) {
						fail("uses a here-document with a substitution that runs over several lines")
						return false
					}
				}
				lines := strings.Split(text(body), "\n")
				for i, line := range lines {
					if x.Op == syntax.DashHdoc {
						line = strings.TrimLeft(line, "\t")
					}
					if line == marker && i+1 < len(lines) {
						fail("uses a here-document that can end at more than one line")
						return false
					}
					// Inside `$(...)` bash ends the text at such a line and
					// runs the rest of it.
					if rest, ok := strings.CutPrefix(line, marker); ok && strings.Contains(rest, ")") {
						fail("uses a here-document with a line that starts like its end marker and has a closing parenthesis; bash can end the text there and run the rest, so choose another end marker")
						return false
					}
				}
				if word[0] != '\'' && word[0] != '"' {
					return true
				}
				for i := 0; i+1 < len(lines); i++ {
					if strings.HasSuffix(lines[i], `\`) && strings.HasPrefix(strings.TrimLeft(lines[i+1], " \t"), marker) {
						return true // stays refused below
					}
				}
				if !nested {
					fixedBodies = append(fixedBodies, body)
				}
			}
			return true
		})
	}
	walk(file, false)
	if reason != "" {
		return reason
	}
	for at := strings.Index(raw, "\\\n"); at >= 0; {
		if !inRanges(fixedBodies, at) && (inRanges(heredocLines, at) || !inRanges(gaps, at)) {
			return "uses a backslash at the end of a line inside a word, a quote, a here-document or next to a redirection; bash joins such lines before reading them, so write it on one line"
		}
		next := strings.Index(raw[at+2:], "\\\n")
		if next < 0 {
			break
		}
		at += 2 + next
	}
	for at, r := range raw {
		if isInvisibleRune(r) && !inRanges(quoted, at) {
			return fmt.Sprintf("contains an invisible or non-standard space character (U+%04X) outside quotes", r)
		}
	}
	return ""
}

// endsAlone reports whether the here-document rd ends at a line that has only the
// marker. The parser also takes `$(x)EOF` for the end; bash does not and reads
// the next lines as text, where quotes do not stop a substitution.
func endsAlone(raw string, rd *syntax.Redirect, marker string) bool {
	at := int(rd.ClosePos.Offset())
	if !rd.ClosePos.IsValid() || at > len(raw) {
		return false
	}
	before := raw[strings.LastIndexByte(raw[:at], '\n')+1 : at]
	if rd.Op == syntax.DashHdoc {
		before = strings.TrimLeft(before, "\t")
	}
	line, _, _ := strings.Cut(raw[at:], "\n")
	if rd.Op == syntax.DashHdoc {
		line = strings.TrimLeft(line, "\t")
	}
	return before == "" && line == marker
}

// bash ends a backquote substitution at the first backquote without a
// backslash, whatever quotes stand around it, and reads the text inside a second
// time. The parser does not, so commands can hide behind the difference.
const backquoteReason = "uses backquotes to run a command, which bash and this reader can read differently; write $(...) instead of backquotes"

func isLit(n syntax.Node) bool {
	_, ok := n.(*syntax.Lit)
	return ok
}

// checkSubstWithHeredoc accepts a here-document inside `$(...)` only in the form
//
//	$(cat <<'EOF'
//	text
//	EOF
//	)
//
// that is one simple command, with the end marker as the last thing before `)`.
// bash 5.3 reads `$(cat <<E ... E NEWLINE a ; b)` as `a b`, dropping the `;`.
func checkSubstWithHeredoc(raw string, cs *syntax.CmdSubst) string {
	docs := 0
	var last *syntax.Redirect
	nestedDocs := false
	for _, st := range cs.Stmts {
		syntax.Walk(st, func(n syntax.Node) bool {
			if rd, ok := n.(*syntax.Redirect); ok && (rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc) {
				docs++
				last = rd
			}
			if _, ok := n.(*syntax.CmdSubst); ok {
				syntax.Walk(n, func(m syntax.Node) bool {
					if rd, ok := m.(*syntax.Redirect); ok && (rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc) {
						nestedDocs = true
					}
					return !nestedDocs
				})
			}
			return true
		})
	}
	if docs == 0 {
		return ""
	}
	const reason = "uses a here-document inside $(...) in a form that bash can read in more than one way; the readable form is one command with the end marker on the last line before the closing parenthesis"
	from, to := int(cs.Pos().Offset()), int(cs.End().Offset())
	if len(cs.Stmts) != 1 || from < 0 || to > len(raw) || from+2 > to || raw[from:from+2] != "$(" || cs.Stmts[0].Background || cs.Stmts[0].Negated {
		return reason
	}
	if _, simple := cs.Stmts[0].Cmd.(*syntax.CallExpr); !simple {
		return reason
	}
	if nestedDocs {
		return "" // the inner substitution is checked by itself
	}
	if docs != 1 || last.Hdoc == nil || last.Word == nil || strings.ContainsRune(raw[from:last.OpPos.Offset()], ';') {
		return reason
	}
	bodyEnd := int(last.Hdoc.End().Offset())
	if bodyEnd > to-1 || int(last.Hdoc.Pos().Offset()) > to {
		return reason
	}
	// The body span ends with the end marker.
	if strings.Trim(raw[bodyEnd:to-1], " \t\n") != "" {
		return reason
	}
	return ""
}
