// Package cardtext makes the sentences an approval card shows. The gate says why
// it asks, and part of what it says comes from the command itself. Whoever wrote
// the command must not be able to put a sentence of their own there, so a Text
// can be made in only two ways: from a sentence written in the source code, or
// from foreign text, which always ends up in quotes, on one line, with hidden
// characters written out, and not longer than a limit.
//
// The foreign parts stay known as such: Parts gives the pieces, for the web to
// show them in boxes. String is the same as one line, with the quotes, for logs
// and for clients that show plain text.
//
// The compiler holds this: the sentence of New and Say has a type that is not
// exported, so nothing but a constant can be passed for it.
package cardtext

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// sentence is a constant in the source code.
type sentence string

// Text is a part of what the card says, or all of it. The zero Text is empty.
type Text struct{ s string } // foreign parts stand between open and shut

// No sentence has these characters, and quote writes control characters out.
const open, shut = "\x01", "\x02"

var asQuotes = strings.NewReplacer(open, `"`, shut, `"`)

func (t Text) String() string { return asQuotes.Replace(t.s) }

// unquoted takes back what only the quotes of String need. A backslash stays
// doubled, so that a typed \n is not taken for a line break.
var unquoted = strings.NewReplacer(`\\`, `\\`, `\"`, `"`, `\'`, `'`)

// Parts returns the pieces of t in order, without the quotes.
func (t Text) Parts() []model.BashApprovalReasonPart {
	var parts []model.BashApprovalReasonPart
	for i, piece := range strings.Split(t.s, open) {
		if i > 0 {
			foreign, rest, _ := strings.Cut(piece, shut)
			parts = append(parts, model.BashApprovalReasonPart{Text: unquoted.Replace(foreign), Command: true})
			piece = rest
		}
		if piece != "" {
			parts = append(parts, model.BashApprovalReasonPart{Text: piece})
		}
	}
	return parts
}

// Format is a sentence with %s for each Text that goes into it. No other verb,
// and no other use of %, means anything.
type Format struct{ f string }

func New(f sentence) Format { return Format{string(f)} }

// With fills in the parts. A part is never read as a format itself.
func (f Format) With(parts ...Text) Text {
	pieces := strings.Split(f.f, "%s")
	var b strings.Builder
	for i, p := range pieces {
		b.WriteString(p)
		if i < len(parts) && i+1 < len(pieces) {
			b.WriteString(parts[i].s)
		}
	}
	return Text{b.String()}
}

// Say is New(f).With(parts...).
func Say(f sentence, parts ...Text) Text { return New(f).With(parts...) }

func Number(n int) Text { return Text{strconv.Itoa(n)} }

const (
	maxWord = 80
	maxLong = 300
)

// Word quotes a word of the command.
func Word(s string) Text { return Text{quote(s, maxWord)} }

// Long quotes a rule or a message with parts of the command in it.
func Long(s string) Text { return Text{quote(s, maxLong)} }

// Name writes a name without quotes when it is in known, a list from the source
// code, and quotes it otherwise.
func Name(s string, known map[string]bool) Text {
	if known[s] {
		return Text{s}
	}
	return Word(s)
}

// Sentence ends t with a full stop and begins it with a capital letter.
func (t Text) Sentence() Text {
	s := strings.TrimSpace(t.s)
	if s == "" {
		return t
	}
	if s[0] >= 'a' && s[0] <= 'z' {
		s = string(s[0]-'a'+'A') + s[1:]
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return Text{s}
}

// Invisible reports non-ASCII spaces and characters without a shape of their own
// (direction marks, zero-width characters, ...).
func Invisible(r rune) bool {
	return r > 0x7e && (unicode.IsSpace(r) || unicode.In(r, unicode.Z, unicode.Cf, unicode.Co, unicode.Cs) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r) || r == 0x2800)
}

// lookalikes are characters that could be taken for a double quote, alone or two
// of them together.
const lookalikes = "\u02ba\u02dd\u02ee\u02f6\u05f4\u1cd3\u201c\u201d\u201e\u201f\u2033\u2034\u2036\u2037\u2057\u275d\u275e\u3003\u301d\u301e\u301f\uff02" +
	"\u00b4\u02b9\u02bb\u02bc\u02bd\u02c8\u02ca\u02cb\u05f3\u2018\u2019\u201a\u201b\u2032\u2035\u275b\u275c\uff07\uff40"

// code writes a character as the card does (hiddenCharName in web/bash-approval.js).
func code(r rune) string {
	if r > 0xffff {
		return fmt.Sprintf(`\u{%X}`, r)
	}
	return fmt.Sprintf(`\u%04X`, r)
}

func quote(s string, limit int) string {
	cut := false
	if utf8.RuneCountInString(s) > limit {
		s, cut = string([]rune(s)[:limit]), true
	}
	var b strings.Builder
	b.WriteString(open)
	marks, last := 2, rune(0) // a mark at the start would be drawn on the quote
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if unicode.In(r, unicode.M) {
			marks++
		} else {
			marks = 0
		}
		if r == '\'' && last == '\'' {
			b.WriteString(`\'`) // two of them look like a double quote
		} else if Invisible(r) || marks > 2 || strings.ContainsRune(lookalikes, r) && n > 1 ||
			r != '\n' && r != '\t' && (n > 1 || r < utf8.RuneSelf) && !unicode.IsPrint(r) {
			b.WriteString(code(r))
		} else {
			q := strconv.Quote(s[:n])
			b.WriteString(q[1 : len(q)-1])
		}
		s, last = s[n:], r
	}
	if cut {
		b.WriteString("…")
	}
	b.WriteString(shut)
	return b.String()
}
