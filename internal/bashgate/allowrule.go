package bashgate

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Allow rules
//
// An ask rule is generous: it is matched against the words joined by spaces and
// against several rewritten forms. An allow rule is exact: it has to cover the
// WHOLE simple command as bash runs it, word by word. A rule is written like a
// command line:
//
//	make test                  the program `make` with the one argument `test`
//	git log*                   * also covers further arguments
//	rm -rf '/srv/build old'    quotes keep a word together; * ? [ ] are fixed text inside them
//	CI=1 make test             only with exactly this variable in front
//	make test > /tmp/log       only with exactly this redirection
//
// A command with an assignment or a redirection the rule does not name, another
// path to the program, or any part that is only known when it runs, does not match.
// ---------------------------------------------------------------------------

const (
	sepRune   rune = -1 // between two words; only a space outside quotes, or *, matches it
	tildeRune rune = -2 // a ~ that bash replaces with HOME, unlike a quoted one
)

// redirForm is one redirection of a simple command.
type redirForm struct {
	op     string // with the file descriptor when it is not the usual one, e.g. "2>>"
	target string // target word in rule notation
}

// commandShape holds what surrounds the words of a simple command.
type commandShape struct {
	assigns []string // NAME=value in rule notation
	redirs  []redirForm
	open    bool // something around the command is not fixed text: no allow rule can cover it
}

// legacyAlwaysAllowComment marked rules stored by "Approve & always allow"
// before they kept quotes, variables and redirections. `rm -rf a b` could stand
// for one folder "a b", so these rules no longer allow anything.
const legacyAlwaysAllowComment = "Added via Approve and always allow"

// AlwaysAllowComment marks the exact rules stored now.
const AlwaysAllowComment = "Exact command approved on its card"

// IsLegacyAlwaysAllowRule reports whether r was stored by an older version and is ignored.
func IsLegacyAlwaysAllowRule(r model.BashApprovalRule) bool {
	return r.Action == model.BashApprovalActionAllow && strings.TrimSpace(r.Comment) == legacyAlwaysAllowComment
}

type allowRule struct {
	assigns []string
	redirs  []redirForm
	atoms   []globAtom
}

func isPlainRuleRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
		strings.ContainsRune("_@%+=:,./-", r) || r > 0x7e && !isInvisibleRune(r) && !unicode.IsControl(r)
}

// quoteRuleWord writes one word so that parseAllowRule reads back exactly it.
func quoteRuleWord(s string, tilde bool) string {
	if tilde {
		if len(s) == 1 {
			return "~"
		}
		return "~/" + strings.TrimPrefix(quoteRuleWordTail(s[2:]), "''")
	}
	if s == "" {
		return "''"
	}
	return quoteRuleWordTail(s)
}

// quoteCommandName is quoteRuleWord for the first word.
func quoteCommandName(s string, tilde bool) string {
	w := quoteRuleWord(s, tilde)
	if name, _, eq := strings.Cut(s, "="); eq && isPlainIdent(name) && w == s {
		return "'" + s + "'" // a program called A=1, not an assignment
	}
	return w
}

func quoteRuleWordTail(s string) string {
	if s == "" {
		return "''"
	}
	plain, ansi := true, false
	for _, r := range s {
		plain = plain && isPlainRuleRune(r)
		ansi = ansi || r == '\'' || unicode.IsControl(r) || isInvisibleRune(r)
	}
	switch {
	case plain:
		return s
	case !ansi:
		return "'" + s + "'"
	}
	var b strings.Builder
	b.WriteString("$'")
	for _, r := range s {
		switch {
		case r == '\'' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case (unicode.IsControl(r) || isInvisibleRune(r)) && r > 0xffff:
			fmt.Fprintf(&b, `\U%08X`, r)
		case unicode.IsControl(r) || isInvisibleRune(r):
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// ruleToken is one word of a rule.
type ruleToken struct {
	atoms    []globAtom
	assign   bool // NAME= at the start, outside quotes
	unquoted bool // no part is quoted or escaped
}

func (t ruleToken) literal() (string, bool, bool) {
	var b strings.Builder
	tilde := false
	for i, a := range t.atoms {
		switch {
		case a.kind != atomLiteral:
			return "", false, false
		case a.ch == tildeRune && i == 0:
			tilde = true
			b.WriteByte('~')
		default:
			b.WriteRune(a.ch)
		}
	}
	return b.String(), tilde, true
}

// quoted returns the token's text in rule notation; ok is false when it holds a wildcard.
func (t ruleToken) quoted() (string, bool) {
	s, tilde, ok := t.literal()
	if !ok {
		return "", false
	}
	if t.assign {
		name, value, _ := strings.Cut(s, "=")
		return name + "=" + quoteRuleWord(value, false), true
	}
	return quoteRuleWord(s, tilde), true
}

var ruleRedirOps = []string{"&>>", "&>", "<<<", ">>", ">&", "<&", ">", "<"}

// parseAllowRule reads a rule pattern. ok is false for a pattern that can never
// match, such as a redirection without a target.
func parseAllowRule(pattern string) (rule allowRule, ok bool) {
	p := []rune(pattern)
	var words []ruleToken
	var cur *ruleToken
	pendingOp := ""
	valid := true
	finish := func() {
		if cur == nil {
			return
		}
		t := *cur
		cur = nil
		switch {
		case pendingOp != "":
			target, fixed := t.quoted()
			valid = valid && fixed
			rule.redirs = append(rule.redirs, redirForm{pendingOp, target})
			pendingOp = ""
		case t.assign && len(words) == 0:
			text, fixed := t.quoted()
			valid = valid && fixed
			rule.assigns = append(rule.assigns, text)
		default:
			words = append(words, t)
		}
	}
	token := func() *ruleToken {
		if cur == nil {
			cur = &ruleToken{unquoted: true}
		}
		return cur
	}
	lit := func(r rune) { t := token(); t.atoms = append(t.atoms, globAtom{kind: atomLiteral, ch: r}) }

	for i := 0; i < len(p); i++ {
		r := p[i]
		if unicode.IsSpace(r) {
			finish()
			continue
		}
		if r == '<' || r == '>' || r == '&' {
			op := ""
			for _, o := range ruleRedirOps {
				if strings.HasPrefix(string(p[i:min(len(p), i+3)]), o) {
					op = o
					break
				}
			}
			if op != "" {
				fd := ""
				if cur != nil && cur.unquoted && r != '&' {
					if s, _, fixed := cur.literal(); fixed && isPlainUnsignedDecimal(s) {
						fd, cur = s, nil
					}
				}
				finish()
				if pendingOp != "" {
					return allowRule{}, false
				}
				pendingOp = redirOpText(fd, op)
				i += len(op) - 1
				continue
			}
		}
		switch r {
		case '\\':
			t := token()
			t.unquoted = false
			if i+1 < len(p) {
				i++
				lit(p[i])
			} else {
				lit('\\')
			}
			continue
		case '\'', '"', '$':
			if text, end, quoted := parseRuleQuote(p, i); quoted {
				token().unquoted = false
				for _, c := range text {
					lit(c)
				}
				i = end
				continue
			}
		case '~':
			if cur == nil && (i+1 == len(p) || p[i+1] == '/' || unicode.IsSpace(p[i+1])) {
				lit(tildeRune)
				continue
			}
		case '=':
			if cur != nil && cur.unquoted && !cur.assign && len(words) == 0 && pendingOp == "" {
				if s, _, fixed := cur.literal(); fixed && isPlainIdent(s) {
					cur.assign = true
				}
			}
		case '*':
			t := token()
			if n := len(t.atoms); n == 0 || t.atoms[n-1].kind != atomStar {
				t.atoms = append(t.atoms, globAtom{kind: atomStar})
			}
			continue
		case '?':
			t := token()
			t.atoms = append(t.atoms, globAtom{kind: atomAny})
			continue
		case '[':
			if a, end, closed := parseGlobClass(p, i); closed {
				t := token()
				t.atoms = append(t.atoms, a)
				i = end
				continue
			}
		}
		lit(r)
	}
	finish()
	if !valid || pendingOp != "" || len(words) == 0 {
		return allowRule{}, false
	}
	for i, w := range words {
		if i > 0 {
			rule.atoms = append(rule.atoms, globAtom{kind: atomLiteral, ch: sepRune})
		}
		rule.atoms = append(rule.atoms, w.atoms...)
	}
	return rule, true
}

// parseRuleQuote reads '...', "..." or $'...' at p[i]. An unclosed quote is
// ordinary text.
func parseRuleQuote(p []rune, i int) (text []rune, end int, ok bool) {
	switch p[i] {
	case '\'':
		for j := i + 1; j < len(p); j++ {
			if p[j] == '\'' {
				return p[i+1 : j], j, true
			}
		}
	case '"':
		for j := i + 1; j < len(p); j++ {
			if p[j] == '\\' && j+1 < len(p) && strings.ContainsRune("\\\"$`", p[j+1]) {
				j++
			} else if p[j] == '"' {
				return text, j, true
			}
			text = append(text, p[j])
		}
	case '$':
		if i+1 >= len(p) || p[i+1] != '\'' {
			return nil, 0, false
		}
		for j := i + 2; j < len(p); j++ {
			if p[j] == '\'' {
				return text, j, true
			}
			if p[j] != '\\' || j+1 >= len(p) {
				text = append(text, p[j])
				continue
			}
			j++
			switch p[j] {
			case 'n':
				text = append(text, '\n')
			case 't':
				text = append(text, '\t')
			case 'u', 'U':
				n := 4
				if p[j] == 'U' {
					n = 8
				}
				if j+n >= len(p) {
					return nil, 0, false
				}
				v, err := strconv.ParseUint(string(p[j+1:j+1+n]), 16, 32)
				if err != nil || !utf8.ValidRune(rune(v)) {
					return nil, 0, false
				}
				text = append(text, rune(v))
				j += n
			default:
				text = append(text, p[j])
			}
		}
	}
	return nil, 0, false
}

func redirOpText(fd, op string) string {
	if fd == "0" && strings.HasPrefix(op, "<") || fd == "1" && strings.HasPrefix(op, ">") {
		fd = ""
	}
	return fd + op
}

// hasRuleWildcard reports whether an allow rule covers more than one command.
func hasRuleWildcard(pattern string) bool {
	rule, _ := parseAllowRule(pattern)
	for _, a := range rule.atoms {
		if a.kind != atomLiteral {
			return true
		}
	}
	return false
}

// allowRuleMatches reports whether the rule covers the whole command.
func allowRuleMatches(cmd SimpleCommand, pattern string) bool {
	if cmd.HasDynamicArgs || cmd.shape.open || len(cmd.Argv) == 0 {
		return false
	}
	rule, ok := parseAllowRule(pattern)
	if !ok || len(rule.assigns) != len(cmd.shape.assigns) || len(rule.redirs) != len(cmd.shape.redirs) {
		return false
	}
	for i := range rule.assigns {
		if rule.assigns[i] != cmd.shape.assigns[i] {
			return false
		}
	}
	for i := range rule.redirs {
		if rule.redirs[i] != cmd.shape.redirs[i] {
			return false
		}
	}
	var text []rune
	for i, a := range cmd.Argv {
		if !utf8.ValidString(a) {
			return false // different bytes would look the same as runes
		}
		if i > 0 {
			text = append(text, sepRune)
		}
		if i < len(cmd.Tilde) && cmd.Tilde[i] {
			text = append(text, tildeRune)
			a = a[1:]
		}
		text = append(text, []rune(a)...)
	}
	return matchGlobAtoms(rule.atoms, text)
}

// ProposeAllowPattern returns the rule that covers exactly cmd and nothing
// else, or "" when no rule can.
func ProposeAllowPattern(cmd SimpleCommand) string {
	if cmd.HasDynamicArgs || cmd.shape.open || len(cmd.Argv) == 0 {
		return ""
	}
	parts := append([]string(nil), cmd.shape.assigns...)
	for i, a := range cmd.Argv {
		tilde := i < len(cmd.Tilde) && cmd.Tilde[i]
		if i == 0 {
			parts = append(parts, quoteCommandName(a, tilde))
			continue
		}
		parts = append(parts, quoteRuleWord(a, tilde))
	}
	for _, r := range cmd.shape.redirs {
		parts = append(parts, r.op+" "+r.target)
	}
	pattern := strings.Join(parts, " ")
	if utf8.RuneCountInString(pattern) > model.MaxBashApprovalPatternRunes || !utf8.ValidString(pattern) || !allowRuleMatches(cmd, pattern) {
		return ""
	}
	return pattern
}
