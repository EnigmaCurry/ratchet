package model

import (
	"fmt"
	"regexp"
)

// MaxPodSlugLen bounds a new Pod slug: one DNS label, so "<slug>.ratchet"
// (the SSH host) and the sandbox hostname derived from it stay valid.
const MaxPodSlugLen = 63

// PodSlugPattern is the documented charset for a new or renamed Pod slug:
// a lowercase letter or digit, then up to 62 lowercase letters, digits,
// hyphens or underscores. It is the store's long-standing charset
// ([a-z0-9_-]) with a leading alphanumeric and a length bound added, and it
// matches every slug the server generates ("pod-N", slugified display names).
// Uppercase and "." are excluded: the store never accepted them, Docker and
// Podman resource names (ratchet-pod-<slug>-<hash>, ratchet-ws-..., ratchet-net-...)
// are case-sensitive, and a "." would make "<slug>.ratchet" ambiguous.
// The web UI mirrors it in web/podslug.js.
const PodSlugPattern = `^[a-z0-9][a-z0-9_-]{0,62}$`

var podSlugRe = regexp.MustCompile(PodSlugPattern)

// ValidatePodSlug reports whether slug may be set as a new Pod slug. Pods
// stored before this rule keep their slug (the store still accepts any
// [a-z0-9_-]+ slug on update); only new values are checked.
func ValidatePodSlug(slug string) error {
	if !podSlugRe.MatchString(slug) {
		return fmt.Errorf("pod slug %q is invalid: use 1-%d lowercase letters, digits, hyphens or underscores, starting with a letter or digit", slug, MaxPodSlugLen)
	}
	return nil
}
