// Package cardtext makes the sentences an approval card shows. The gate says why
// it asks, and part of what it says comes from the command itself. Whoever wrote
// the command must not be able to put a sentence of their own there, so a Text
// can be made in only two ways: from a sentence written in the source code, or
// from foreign text, which always ends up in quotes, on one line, with hidden
// characters written out, and not longer than a limit.
//
// The compiler holds this: the sentence of New and Say has a type that is not
// exported, so nothing but a constant can be passed for it.
package cardtext

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sentence is a constant in the source code.
type sentence string

// Text is a part of what the card says, or all of it. The zero Text is empty.
type Text struct{ s string }

func (t Text) String() string { return t.s }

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

func quote(s string, limit int) string {
	cut := false
	if utf8.RuneCountInString(s) > limit {
		s, cut = string([]rune(s)[:limit]), true
	}
	var b strings.Builder
	b.WriteByte('"')
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if Invisible(r) {
			hex := strings.ToUpper(strconv.FormatInt(int64(r), 16))
			b.WriteString(`\u{` + hex + `}`)
		} else {
			q := strconv.Quote(s[:n])
			b.WriteString(q[1 : len(q)-1])
		}
		s = s[n:]
	}
	if cut {
		b.WriteString("…")
	}
	b.WriteByte('"')
	return b.String()
}
