package cardtext

import (
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSay(t *testing.T) {
	known := map[string]bool{"git": true}
	for want, got := range map[string]Text{
		`git has "%s", "a\"b"`:             Say("%s has %s, %s", Name("git", known), Word("%s"), Word(`a"b`)),
		`"git x"`:                          Name("git x", known),
		`"a\n\u202Eb\u001B"`:               Word("a\n\u202eb\x1b"),
		`"\u3164\u00A0é"`:                  Word("\u3164\u00a0é"),
		`"\xff"`:                           Word("\xff"),
		`"\t\u000D\u007F\u{E0041}\\u202E"`: Word("\t\r\x7f\U000e0041\\u202E"),
		`"` + strings.Repeat("é", maxWord) + `…"`: Word(strings.Repeat("é", maxWord+1)),
		`"x'\'\'y don't"`:                  Word("x'''y don't"), // two apostrophes look like a double quote
		`"x\u201D\u2032"`:                  Word("x\u201d\u2032"),
		`"\u0301\u0301ae` + "\u0301" + `"`: Word("\u0301\u0301ae\u0301"),
		"It asks.":                         Say(" it asks").Sentence(),
		"":                                 Text{}.Sentence(),
		"rule #12.":                        Say("rule #%s.", Number(12)),
		"100% of a":                        Say("100% of %s", Say("a")),
	} {
		if got.String() != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func TestParts(t *testing.T) {
	type part = model.BashApprovalReasonPart
	inner := Say("%s with %s", Name("tar", map[string]bool{"tar": true}), Word("a\x01b\x02\""))
	got := Say("runs %s%s; it asks", inner, Word("")).Sentence()
	want := []part{{Text: "Runs tar with "}, {Text: `a\u0001b\u0002"`, Command: true}, {Command: true}, {Text: "; it asks."}}
	if !reflect.DeepEqual(got.Parts(), want) {
		t.Errorf("%+v", got.Parts())
	}
	if s := got.String(); s != `Runs tar with "a\u0001b\u0002\""""; it asks.` {
		t.Error(s)
	}
	for in, want := range map[string]string{`a "b" 'c' ''d''`: `a "b" 'c' ''d''`, `\"`: `\\"`, `a\nb`: `a\\nb`, "a\nb": `a\nb`, "\u202e\"\u201d": `\u202E"\u201D`} {
		if got := Word(in).Parts()[0].Text; got != want {
			t.Errorf("%q: %s, not %s", in, got, want)
		}
	}
	if (Text{}).Parts() != nil {
		t.Error("the empty Text has parts")
	}
}
