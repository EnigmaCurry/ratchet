package tts

import (
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestDefaultPronunciations(t *testing.T) {
	d := DefaultPronunciations()
	if len(d) != 2 {
		t.Fatalf("defaults = %+v", d)
	}
	if d[0].Term != "doctl" || d[0].Spoken != "DOUGH-CUDDLE" {
		t.Errorf("defaults[0] = %+v", d[0])
	}
	if d[1].Term != "d.rymcg.tech" || d[1].Spoken != "DEE-DOT-RYE-MIC-GEE-DOT-TECH" {
		t.Errorf("defaults[1] = %+v", d[1])
	}
	// Fresh slice each call.
	d[0].Term = "mutated"
	if DefaultPronunciations()[0].Term != "doctl" {
		t.Errorf("DefaultPronunciations did not return a fresh slice")
	}
}

func TestApplyPronunciations(t *testing.T) {
	defaults := DefaultPronunciations()
	cases := []struct {
		name  string
		text  string
		rules []model.TTSPronunciationRule
		want  string
	}{
		{"default doctl", "Deploy with doctl", defaults, "Deploy with DOUGH-CUDDLE"},
		{"default domain", "Deploy to d.rymcg.tech", defaults, "Deploy to DEE-DOT-RYE-MIC-GEE-DOT-TECH"},
		{"both defaults", "Deploy with doctl to d.rymcg.tech.", defaults, "Deploy with DOUGH-CUDDLE to DEE-DOT-RYE-MIC-GEE-DOT-TECH."},
		{"uppercase", "DOCTL", defaults, "DOUGH-CUDDLE"},
		{"mixed case", "Doctl", defaults, "DOUGH-CUDDLE"},
		{"uppercase domain", "D.RYMCG.TECH", defaults, "DEE-DOT-RYE-MIC-GEE-DOT-TECH"},
		{"parens", "(doctl)", defaults, "(DOUGH-CUDDLE)"},
		{"trailing comma", "doctl,", defaults, "DOUGH-CUDDLE,"},
		{"trailing dot domain", "d.rymcg.tech.", defaults, "DEE-DOT-RYE-MIC-GEE-DOT-TECH."},
		{"subdomain prefix", "sub.d.rymcg.tech", defaults, "sub.DEE-DOT-RYE-MIC-GEE-DOT-TECH"},
		{"ratchet host", "https://ratchet.d.rymcg.tech/api", defaults, "https://ratchet.DEE-DOT-RYE-MIC-GEE-DOT-TECH/api"},
		{"apostrophe", "doctl's", defaults, "DOUGH-CUDDLE's"},
		{"no match inside word", "ad.rymcg.tech", defaults, "ad.rymcg.tech"},
		{"no match longer tld", "d.rymcg.technology", defaults, "d.rymcg.technology"},
		{"no match doc in undocumented", "undocumented", []model.TTSPronunciationRule{{Term: "doc", Spoken: "DOCUMENT"}}, "undocumented"},
		{"longest match first", "ratchet.d.rymcg.tech", []model.TTSPronunciationRule{
			{Term: "d.rymcg.tech", Spoken: "SHORT"},
			{Term: "ratchet.d.rymcg.tech", Spoken: "LONG"},
		}, "LONG"},
		{"non-recursive single pass", "foo", []model.TTSPronunciationRule{
			{Term: "foo", Spoken: "bar"},
			{Term: "bar", Spoken: "baz"},
		}, "bar"},
		{"empty text", "", defaults, ""},
		{"no rules", "doctl", nil, "doctl"},
		{"empty rules slice", "doctl", []model.TTSPronunciationRule{}, "doctl"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ApplyPronunciations(tc.text, tc.rules); got != tc.want {
				t.Errorf("ApplyPronunciations(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestApplyPronunciationsUnicodeBoundary(t *testing.T) {
	rules := []model.TTSPronunciationRule{{Term: "naïve", Spoken: "NA-EEV"}}
	if got := ApplyPronunciations("a naïve list", rules); got != "a NA-EEV list" {
		t.Errorf("unicode term = %q", got)
	}
	// A word-boundary guard: "bnaïve" must not match "naïve".
	if got := ApplyPronunciations("bnaïve", rules); got != "bnaïve" {
		t.Errorf("unicode boundary = %q", got)
	}
}

func TestNormalizePronunciations(t *testing.T) {
	t.Run("trims and collapses newlines/tabs", func(t *testing.T) {
		got := NormalizePronunciations([]model.TTSPronunciationRule{
			{Term: "  doctl  ", Spoken: "  DOUGH\n\tCUDDLE  "},
		})
		want := []model.TTSPronunciationRule{{Term: "doctl", Spoken: "DOUGH CUDDLE"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("drops empty entries", func(t *testing.T) {
		got := NormalizePronunciations([]model.TTSPronunciationRule{
			{Term: "", Spoken: "X"},
			{Term: "doctl", Spoken: ""},
			{Term: "kubectl", Spoken: "KUBE-CONTROL"},
		})
		want := []model.TTSPronunciationRule{{Term: "kubectl", Spoken: "KUBE-CONTROL"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("dedup case-insensitively last edit wins", func(t *testing.T) {
		got := NormalizePronunciations([]model.TTSPronunciationRule{
			{Term: "doctl", Spoken: "FIRST"},
			{Term: "kubectl", Spoken: "KUBE"},
			{Term: "DOCTL", Spoken: "SECOND"},
		})
		want := []model.TTSPronunciationRule{
			{Term: "doctl", Spoken: "SECOND"},
			{Term: "kubectl", Spoken: "KUBE"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("caps term and spoken rune length", func(t *testing.T) {
		longTerm := strings.Repeat("a", 200)
		longSpoken := strings.Repeat("b", 400)
		got := NormalizePronunciations([]model.TTSPronunciationRule{{Term: longTerm, Spoken: longSpoken}})
		if len(got) != 1 {
			t.Fatalf("len = %d", len(got))
		}
		if len([]rune(got[0].Term)) != 160 {
			t.Errorf("term runes = %d, want 160", len([]rune(got[0].Term)))
		}
		if len([]rune(got[0].Spoken)) != 320 {
			t.Errorf("spoken runes = %d, want 320", len([]rune(got[0].Spoken)))
		}
	})

	t.Run("caps total at 250", func(t *testing.T) {
		in := make([]model.TTSPronunciationRule, 300)
		for i := range in {
			in[i] = model.TTSPronunciationRule{Term: "t" + strings.Repeat("x", i%50) + itoa(i), Spoken: "S"}
		}
		got := NormalizePronunciations(in)
		if len(got) != 250 {
			t.Errorf("len = %d, want 250", len(got))
		}
	})

	t.Run("always non-nil", func(t *testing.T) {
		got := NormalizePronunciations(nil)
		if got == nil {
			t.Errorf("NormalizePronunciations(nil) returned nil")
		}
	})
}

func TestParsePronunciationsJSON(t *testing.T) {
	t.Run("empty returns defaults and not custom", func(t *testing.T) {
		rules, custom := ParsePronunciationsJSON("")
		if custom {
			t.Errorf("custom = true for empty string")
		}
		if !reflect.DeepEqual(rules, DefaultPronunciations()) {
			t.Errorf("rules = %+v", rules)
		}
	})

	t.Run("whitespace returns defaults and not custom", func(t *testing.T) {
		rules, custom := ParsePronunciationsJSON("   \n\t ")
		if custom {
			t.Errorf("custom = true for whitespace string")
		}
		if !reflect.DeepEqual(rules, DefaultPronunciations()) {
			t.Errorf("rules = %+v", rules)
		}
	})

	t.Run("empty array returns empty custom list", func(t *testing.T) {
		rules, custom := ParsePronunciationsJSON("[]")
		if !custom {
			t.Errorf("custom = false for \"[]\"")
		}
		if rules == nil || len(rules) != 0 {
			t.Errorf("rules = %#v, want non-nil empty slice", rules)
		}
	})

	t.Run("valid JSON returns normalized custom list", func(t *testing.T) {
		rules, custom := ParsePronunciationsJSON(`[{"term":" doctl ","spoken":" DOUGH "},{"term":"kubectl","spoken":"KUBE-CONTROL"}]`)
		if !custom {
			t.Errorf("custom = false for valid JSON")
		}
		want := []model.TTSPronunciationRule{
			{Term: "doctl", Spoken: "DOUGH"},
			{Term: "kubectl", Spoken: "KUBE-CONTROL"},
		}
		if !reflect.DeepEqual(rules, want) {
			t.Errorf("rules = %+v, want %+v", rules, want)
		}
	})

	t.Run("invalid JSON falls back to defaults", func(t *testing.T) {
		rules, custom := ParsePronunciationsJSON("not-json")
		if custom {
			t.Errorf("custom = true for invalid JSON")
		}
		if !reflect.DeepEqual(rules, DefaultPronunciations()) {
			t.Errorf("rules = %+v", rules)
		}
	})
}

// itoa formats a small int without importing strconv at the top level.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
