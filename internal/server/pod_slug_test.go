package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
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

func TestPodSlugRenameRefusedButLegacyKept(t *testing.T) {
	f := newSandboxImageFixture(t)
	ctx := context.Background()

	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "renameme"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", rec.Code, rec.Body.String())
	}
	pod := decodePod(t, rec)
	path := "/api/pods/" + pod.ID

	for _, slug := range []string{"Bad", "-bad", "bad.dot", "bad\nline", strings.Repeat("c", 64)} {
		rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": slug})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pod slug") {
			t.Fatalf("rename to %q: status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
		if got := f.pod(pod.ID).Slug; got != "renameme" {
			t.Fatalf("refused rename changed slug to %q", got)
		}
	}
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": " renamed_ok "})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid rename: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := f.pod(pod.ID).Slug; got != "renamed_ok" {
		t.Fatalf("renamed slug = %q", got)
	}

	// A Pod stored before the rule (a slug the store accepts but the new
	// charset refuses) keeps working: updates that leave the slug alone or
	// repeat it succeed, and it can be renamed to a valid slug.
	for _, legacySlug := range []string{"-legacy_", strings.Repeat("d", 70)} {
		legacy := f.pod(pod.ID)
		legacy.Slug = legacySlug
		if _, err := f.st.UpdatePod(ctx, legacy); err != nil {
			t.Fatalf("seed legacy slug %q: %v", legacySlug, err)
		}
		rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"display_name": "Kept"})
		if rec.Code != http.StatusOK || f.pod(pod.ID).Slug != legacySlug {
			t.Fatalf("update without slug on legacy %q: status=%d slug=%q body=%s", legacySlug, rec.Code, f.pod(pod.ID).Slug, rec.Body.String())
		}
		rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": legacySlug, "display_name": "Kept again"})
		if rec.Code != http.StatusOK || f.pod(pod.ID).Slug != legacySlug {
			t.Fatalf("update repeating legacy slug %q: status=%d body=%s", legacySlug, rec.Code, rec.Body.String())
		}
		rec = f.do(f.alice.ID, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK || decodePod(t, rec).Slug != legacySlug {
			t.Fatalf("get legacy %q: status=%d body=%s", legacySlug, rec.Code, rec.Body.String())
		}
	}
	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "fixed"})
	if rec.Code != http.StatusOK || f.pod(pod.ID).Slug != "fixed" {
		t.Fatalf("rename legacy to valid: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
