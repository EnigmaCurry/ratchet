package model

import (
	"strings"
	"testing"
)

func TestValidatePodSlug(t *testing.T) {
	ok := []string{"a", "0", "pod-1", "infra", "web_app", "my-pod-2", "a-", "x_y-z9", strings.Repeat("a", MaxPodSlugLen)}
	for _, s := range ok {
		if err := ValidatePodSlug(s); err != nil {
			t.Errorf("ValidatePodSlug(%q) = %v, want ok", s, err)
		}
	}
	bad := []string{
		"", "-pod", "_pod", "Pod", "POD", "pod.one", "pod one", " pod", "pod\n", "pod\nrm -rf",
		"pod\t1", "pod\x00", "pod\x1b[31m", "pod/1", "pod:1", "pód", "pod;ls", "pod$x",
		strings.Repeat("a", MaxPodSlugLen+1),
	}
	for _, s := range bad {
		err := ValidatePodSlug(s)
		if err == nil {
			t.Errorf("ValidatePodSlug(%q) = nil, want error", s)
			continue
		}
		if !strings.Contains(err.Error(), "pod slug") {
			t.Errorf("ValidatePodSlug(%q) error %q lacks a clear subject", s, err)
		}
	}
}
