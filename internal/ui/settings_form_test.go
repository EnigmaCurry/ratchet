package ui

import (
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSettingsFormNodeTests runs web/settings-form.test.mjs: dialogs that stay open while
// others save the same bot or Pod.
func TestSettingsFormNodeTests(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/settings-form.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/settings-form.test.mjs failed: %v\n%s", err, out)
	}
}

// TestPageKnowsWhichFieldsCanBeLeftOut: the page takes every field of a bot or a Pod that it
// is sent. One with omitempty or omitzero is not sent when it is empty: web/settings-form.js must say
// what that means, or the page would keep the old value (#246).
func TestPageKnowsWhichFieldsCanBeLeftOut(t *testing.T) {
	src, err := os.ReadFile("../../web/settings-form.js")
	if err != nil {
		t.Fatal(err)
	}
	for list, record := range map[string]any{"BOT_FIELDS": model.Bot{}, "POD_FIELDS": model.PodWithDetails{}} {
		m := regexp.MustCompile(`(?s)export const ` + list + ` = \{(.*?)\n\};`).FindSubmatch(src)
		if m == nil {
			t.Fatalf("no %s", list)
		}
		named := map[string]bool{}
		for _, q := range regexp.MustCompile(`"(\w+)"`).FindAllStringSubmatch(string(m[1]), -1) {
			named[q[1]] = true
		}
		known := map[string]bool{"boot_files_asked": list == "POD_FIELDS"} // of an event with a part of a Pod
		for _, field := range reflect.VisibleFields(reflect.TypeOf(record)) {
			name, opts, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			known[name] = true
			// Of a task only: its event is merged field by field.
			if strings.HasPrefix(name, "task_") || name == "parent_bot_id" || name == "holds_parent_context" {
				continue
			}
			if regexp.MustCompile(`\bomit(empty|zero)\b`).MatchString(opts) && !named[name] {
				t.Errorf("%s of %T can be left out: name it in %s as live, kept or emptied", name, record, list)
			}
		}
		for name := range named {
			if !known[name] {
				t.Errorf("%s names %s, which %T does not have", list, name, record)
			}
		}
	}
}
