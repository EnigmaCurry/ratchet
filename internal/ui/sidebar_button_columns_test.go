package ui

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The sidebar's row buttons (Pod `>_`, `+`, `⚙`; bot speaker and `⋯`) share
// one fixed box, --sidebar-row-btn, so bot-row buttons fall into the Pod
// row's button columns (backlog #69).
//
// What this proves: it reads the embedded styles.css as text and checks the
// declarations the alignment rests on:
//   - one rule gives all five buttons the same width, height and flex basis
//     from --sidebar-row-btn, with no padding;
//   - no rule that would win the cascade over it gives any of the five a
//     size, padding or margin, except the three gap-cancelling rules;
//   - each gap-cancelling margin is the negated flex gap of its row
//     (.pod-pills, .bot-row), so a column is one button wide on both rows;
//   - Pod rows and bot rows end at the same right edge: .pod-row's right
//     padding equals .bot-list's plus .bot-row's, and nothing else adds
//     right padding or margin to that chain;
//   - app.js renders the classes the rules name.
//
// What it does not prove: it does not lay anything out or measure pixels.
// Its cascade reasoning is approximate (specificity counted from selector
// text, every @media rule treated as possibly active), and it trusts that
// the rows contain nothing else to the right of these buttons. The columns
// were measured in a browser when this was written (backlog #69 report).
func TestSidebarRowButtonsShareOneBox(t *testing.T) {
	h := Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(get("/styles.css"), "")
	appJS := get("/app.js")

	buttons := []string{"pod-tmux-icon", "pod-add-bot", "pod-settings-btn", "bot-tts-btn", "bot-row-ellipsis"}

	if !regexp.MustCompile(`(?s):root\s*\{[^}]*--sidebar-row-btn:\s*\d+px;`).MatchString(css) {
		t.Fatal("styles.css: :root must define --sidebar-row-btn in px")
	}

	// Innermost rules (an @media block's rules are matched individually), in
	// source order.
	type decl struct{ prop, val string }
	type rule struct {
		pos   int
		sels  []string
		decls []decl
	}
	var rules []rule
	for _, m := range regexp.MustCompile(`([^{};]+)\{([^{}]*)\}`).FindAllStringSubmatchIndex(css, -1) {
		r := rule{pos: m[0]}
		for _, s := range strings.Split(css[m[2]:m[3]], ",") {
			r.sels = append(r.sels, strings.Join(strings.Fields(s), " "))
		}
		for _, d := range strings.Split(css[m[4]:m[5]], ";") {
			if k, v, ok := strings.Cut(d, ":"); ok {
				r.decls = append(r.decls, decl{strings.TrimSpace(k), strings.TrimSpace(v)})
			}
		}
		rules = append(rules, r)
	}
	// The subject (last compound) of a selector names the element styled.
	subject := func(sel string) string {
		parts := regexp.MustCompile(`\s*[\s>+~]\s*`).Split(sel, -1)
		return parts[len(parts)-1]
	}
	hasClass := func(compound, class string) bool {
		return regexp.MustCompile(`\.` + regexp.QuoteMeta(class) + `(?:[.:\[#]|$)`).MatchString(compound)
	}
	// Specificity as one number (ids, classes/attributes/pseudo-classes,
	// types); `:not(...)` counts its own colon too, which only overcounts.
	specificity := func(sel string) int {
		ids := strings.Count(sel, "#")
		cls := strings.Count(sel, ".") + strings.Count(sel, "[") + strings.Count(sel, ":") - 2*strings.Count(sel, "::")
		types := len(regexp.MustCompile(`(?:^|[\s>+~(])[a-zA-Z][\w-]*`).FindAllString(sel, -1))
		return ids*10000 + cls*100 + types
	}
	px := func(v string) (float64, bool) {
		m := regexp.MustCompile(`^(-?\d+(?:\.\d+)?)px$|^(0)$`).FindStringSubmatch(v)
		if m == nil {
			return 0, false
		}
		n, _ := strconv.ParseFloat(m[1]+m[2], 64)
		return n, true
	}
	// rightOf returns the right component of a padding/margin shorthand.
	rightOf := func(v string) string {
		f := strings.Fields(v)
		if len(f) == 1 {
			return f[0]
		}
		return f[1]
	}
	// only returns the one declaration of any of props among all rules whose
	// subject has class (states and @media variants included); it fails when
	// there is none or more than one, so a second value cannot hide.
	only := func(class string, props ...string) (string, string) {
		t.Helper()
		var found []string
		var prop, val string
		for _, r := range rules {
			for _, s := range r.sels {
				if !hasClass(subject(s), class) {
					continue
				}
				for _, d := range r.decls {
					for _, p := range props {
						if d.prop == p {
							found = append(found, s+" { "+d.prop+": "+d.val+" }")
							prop, val = d.prop, d.val
						}
					}
				}
			}
		}
		if len(found) != 1 {
			t.Fatalf("styles.css: want exactly one %v for .%s, got %d: %v", props, class, len(found), found)
		}
		return prop, val
	}

	// 1. The shared box.
	shared := -1
	for i, r := range rules {
		n := 0
		for _, c := range buttons {
			for _, s := range r.sels {
				if s == ".icon-btn."+c {
					n++
				}
			}
		}
		if n == len(buttons) {
			if shared >= 0 {
				t.Fatal("styles.css: more than one shared sidebar row-button rule")
			}
			shared = i
		}
	}
	if shared < 0 {
		t.Fatalf("styles.css: no rule sizes all of %v together", buttons)
	}
	want := map[string]string{
		"box-sizing": "border-box",
		"width":      "var(--sidebar-row-btn)",
		"height":     "var(--sidebar-row-btn)",
		"flex":       "0 0 var(--sidebar-row-btn)",
		"padding":    "0",
	}
	got := map[string]string{}
	for _, d := range rules[shared].decls {
		got[d.prop] = d.val
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("shared row-button rule: %s = %q, want %q", k, got[k], v)
		}
	}
	sharedSpec := specificity(rules[shared].sels[0])

	// 2. The gap-cancelling margins: each the negated flex gap of its row.
	_, podGap := only("pod-pills", "gap", "column-gap")
	_, botGap := only("bot-row", "gap", "column-gap")
	cancel := map[string]string{
		".pod-pills > .pod-tmux-icon + .pod-add-bot":    podGap,
		".pod-pills > .pod-add-bot + .pod-settings-btn": podGap,
		".bot-row > .bot-tts-btn + .bot-row-ellipsis":   botGap,
	}
	seen := map[string]bool{}
	for _, r := range rules {
		for _, s := range r.sels {
			gap, ok := cancel[s]
			if !ok {
				continue
			}
			seen[s] = true
			if len(r.decls) != 1 || r.decls[0].prop != "margin-left" {
				t.Errorf("styles.css: %q must declare only margin-left, got %v", s, r.decls)
				continue
			}
			g, ok1 := px(gap)
			m, ok2 := px(r.decls[0].val)
			if !ok1 || !ok2 || m != -g {
				t.Errorf("styles.css: %q margin-left %q must be minus its row's gap %q", s, r.decls[0].val, gap)
			}
		}
	}
	for s := range cancel {
		if !seen[s] {
			t.Errorf("styles.css: missing gap-cancelling rule %q", s)
		}
	}

	// 3. Nothing else sizes, pads or shifts the buttons where it could win
	// over the shared rule (more specific, or as specific and later).
	boxProp := regexp.MustCompile(`^(?:(?:min-|max-)?(?:width|height)|flex|flex-basis|flex-grow|flex-shrink|padding(?:-\w+)?|margin(?:-\w+)?|box-sizing|position|left|right|transform|translate|order)$`)
	for i, r := range rules {
		if i == shared {
			continue
		}
		for _, s := range r.sels {
			if _, ok := cancel[s]; ok {
				continue
			}
			for _, c := range buttons {
				if !hasClass(subject(s), c) {
					continue
				}
				sp := specificity(s)
				wins := sp > sharedSpec || (sp == sharedSpec && r.pos > rules[shared].pos)
				for _, d := range r.decls {
					if boxProp.MatchString(d.prop) && (wins || strings.Contains(d.val, "!important")) {
						t.Errorf("styles.css: %q sets %s: %s on .%s, which can override the shared row-button box", s, d.prop, d.val, c)
					}
				}
			}
		}
	}

	// 4. Pod rows and bot rows share a right edge.
	_, podPad := only("pod-row", "padding", "padding-right")
	_, listPad := only("bot-list", "padding", "padding-right")
	_, rowPad := only("bot-row", "padding", "padding-right")
	pr, ok1 := px(rightOf(podPad))
	lr, ok2 := px(rightOf(listPad))
	br, ok3 := px(rightOf(rowPad))
	if !ok1 || !ok2 || !ok3 || pr != lr+br {
		t.Errorf("styles.css: .pod-row right padding (%s) must equal .bot-list's (%s) + .bot-row's (%s)", podPad, listPad, rowPad)
	}
	for _, c := range []string{"pod-row", "pod-pills", "bot-list", "bot-row"} {
		for _, r := range rules {
			for _, s := range r.sels {
				if !hasClass(subject(s), c) {
					continue
				}
				for _, d := range r.decls {
					shifts := d.prop == "margin-right" || d.prop == "border-right" || d.prop == "border-right-width" ||
						(d.prop == "margin" && rightOf(d.val) != "0") ||
						(d.prop == "border" && c != "pod-pills" && !strings.HasPrefix(d.val, "0")) ||
						(c == "pod-pills" && strings.HasPrefix(d.prop, "padding"))
					if shifts {
						t.Errorf("styles.css: %q sets %s: %s, moving .%s's right edge", s, d.prop, d.val, c)
					}
				}
			}
		}
	}

	// 5. The markup carries the classes.
	for _, c := range buttons {
		if !regexp.MustCompile(`class="icon-btn ` + regexp.QuoteMeta(c) + `[ "$]`).MatchString(appJS) {
			t.Errorf("app.js: no sidebar button rendered with class %q", c)
		}
	}
	if !strings.Contains(appJS, `class="icon-btn pod-settings-btn" data-action="pod-settings"`) {
		t.Error(`app.js: the Pod row's ⚙ button must carry "pod-settings-btn"`)
	}
}
