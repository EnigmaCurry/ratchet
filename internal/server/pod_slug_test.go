package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodSlugCharsetEnforcedOnCreate(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()

	bad := []string{"-lead", "_lead", "Upper", "dot.ted", "two words", "line\nbreak", "tab\tbed", "nul\x00", "esc\x1b[0m", "slash/y", "pód", strings.Repeat("a", 64)}
	for _, slug := range bad {
		rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": slug})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pod slug") {
			t.Fatalf("create with slug %q: status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
	}
	if pods, _ := f.st.ListPods(ctx); len(pods) != 0 {
		t.Fatalf("refused create stored a Pod: %+v", pods)
	}

	// Accepted forms, including surrounding whitespace (trimmed) and the
	// generated slugs from a display name or from nothing at all.
	cases := []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"slug": "infra"}, "infra"},
		{map[string]any{"slug": "  web_app-2  "}, "web_app-2"},
		{map[string]any{"slug": "0x"}, "0x"},
		{map[string]any{"slug": strings.Repeat("b", 63)}, strings.Repeat("b", 63)},
		{map[string]any{"display_name": "Hello, World!"}, "hello-world"},
		{map[string]any{"display_name": "Hello  World"}, "hello-world-2"},
		{map[string]any{"display_name": strings.Repeat("Long Name ", 10)}, ""},
		{map[string]any{"display_name": "!!!"}, "pod-1"},
		{map[string]any{}, "pod-2"},
	}
	for _, c := range cases {
		rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", c.body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %v: status=%d body=%s", c.body, rec.Code, rec.Body.String())
		}
		got := decodePod(t, rec).Slug
		if c.want != "" && got != c.want {
			t.Fatalf("create %v: slug=%q, want %q", c.body, got, c.want)
		}
		if len(got) > 63 || strings.HasPrefix(got, "-") {
			t.Fatalf("create %v: generated slug %q breaks the charset", c.body, got)
		}
	}
}

// TestPodSlugCannotBeChanged: another slug would cost the Pod its workspace. Nothing of a
// request that asks for one is saved, and the sandbox hears nothing of it.
func TestPodSlugCannotBeChanged(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()
	// The store takes slugs from before the rule for new ones. They stay too.
	for i, slug := range []string{"infra", "-legacy_", strings.Repeat("d", 70)} {
		pod, err := f.st.CreatePod(ctx, model.Pod{ID: fmt.Sprint("p", i), OwnerUserID: f.alice.ID, CreatedBy: f.alice.ID, Slug: slug, DisplayName: "Before"})
		if err != nil {
			t.Fatal(err)
		}
		path := "/api/pods/" + pod.ID
		for _, other := range []string{"renamed", " renamed ", "INFRA", "bad.dot", slug + "x"} {
			for _, body := range []map[string]any{
				{"slug": other, "display_name": "After"},
				{"slug": other, "display_name": "After", "cpu_limit": 2, "bash_approval_policy": map[string]any{"mode": "all"}},
			} {
				rec := f.do(f.alice.ID, http.MethodPut, path, body)
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "slug of a Pod cannot be changed") {
					t.Errorf("%q to %q: %d %s", slug, other, rec.Code, rec.Body)
				}
			}
			moved := f.pod(pod.ID)
			moved.Slug = other
			if _, err := f.st.UpdatePod(ctx, moved); !errors.Is(err, model.ErrPodSlugFixed) {
				t.Errorf("store, %q to %q: %v", slug, other, err)
			}
		}
		if got := f.pod(pod.ID); got.Slug != slug || got.DisplayName != "Before" || got.CPULimit != 0 || got.BashApprovalPolicy != nil {
			t.Errorf("%q: stored %+v", slug, got)
		}
		if n := len(f.sb.appliedPods) + len(f.sb.changedPods) + len(f.sb.resetPods); n != 0 {
			t.Errorf("%q: the sandbox was asked %d times", slug, n)
		}
		for _, body := range []map[string]any{{"display_name": "Kept"}, {"slug": slug, "display_name": "Same"}, {"slug": " " + slug + " ", "display_name": "Spaces"}, {"slug": " ", "display_name": "Blank"}} {
			rec := f.do(f.alice.ID, http.MethodPut, path, body)
			if got := f.pod(pod.ID); rec.Code != http.StatusOK || got.Slug != slug || got.DisplayName != body["display_name"] {
				t.Errorf("%q, %v: %d, stored %q %q", slug, body, rec.Code, got.Slug, got.DisplayName)
			}
		}
		f.sb.appliedPods = nil
	}
}
