package cardtext

import (
	"strings"
	"testing"
)

func TestSay(t *testing.T) {
	known := map[string]bool{"git": true}
	for want, got := range map[string]Text{
		`git has "%s", "a\"b"`: Say("%s has %s, %s", Name("git", known), Word("%s"), Word(`a"b`)),
		`"git x"`:              Name("git x", known),
		`"a\n\u{202E}b\x1b"`:   Word("a\n\u202eb\x1b"),
		`"\u{3164}\u{A0}é"`:    Word("\u3164\u00a0é"),
		`"\xff"`:               Word("\xff"),
		`"` + strings.Repeat("é", maxWord) + `…"`: Word(strings.Repeat("é", maxWord+1)),
		"It asks.":  Say(" it asks").Sentence(),
		"":          Text{}.Sentence(),
		"rule #12.": Say("rule #%s.", Number(12)),
		"100% of a": Say("100% of %s", Say("a")),
	} {
		if got.String() != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}
