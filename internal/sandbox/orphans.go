package sandbox

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Orphans (backlog #206): containers, networks and volumes of Pods that no Pod uses
// under its present name, so that nothing in Ratchet finds, counts or removes them.
//
// Up to commit 6b76ed1 (2026-12-14) a Pod's resources were named after its slug
// alone; since then those of a Pod with an owner have a hash of its id too
// (podResourceKey). A Pod from before that got a new, empty volume, and the old one
// stayed. This only reports them: the new volume can have newer files, so which one
// counts is for a person to say.

// OrphanReason is why a resource counts as an orphan.
type OrphanReason string

const (
	// OrphanOldName: it has the slug-only name of a Pod that has a hashed one now.
	OrphanOldName OrphanReason = "old-name"
	// OrphanOldSlug: its name has the hash of a Pod's id, but not the Pod's slug,
	// which could be changed once.
	OrphanOldSlug OrphanReason = "old-slug"
	// OrphanNoPod: it is labelled for this instance, and no Pod has its name.
	OrphanNoPod OrphanReason = "no-pod"
)

// Orphan is a resource that FindOrphans found.
type Orphan struct {
	Kind    string // container, network or volume
	Name    string
	Reason  OrphanReason
	PodSlug string // of the Pod it matches; "" for OrphanNoPod
	// Unsure: the slug ends like a hashed name, so this can also be the resource
	// of a Pod of another Ratchet, or of one that was deleted.
	Unsure  bool
	Running bool // a container that is
	// Siblings are the names that the matching Pods use now, and whether there is
	// such a resource. More than one: Pods of several owners have the slug.
	Siblings []OrphanSibling
}

// OrphanSibling is the present name of a resource.
type OrphanSibling struct {
	Name   string
	Exists bool
}

// podResourceNameRe takes a resource name of Ratchet's apart: the kind and the key
// (podResourceKey). It is only the first of the tests in FindOrphans.
var podResourceNameRe = regexp.MustCompile(`^ratchet-(pod|ws|net|fw|crypt|du)-(.+)$`)

// hashedKeyRe matches a key that ends like a hashed one.
var hashedKeyRe = regexp.MustCompile(`-([0-9a-f]{8})$`)

type engineResource struct {
	kind, name, id string
	labels         map[string]string
	running        bool
}

// FindOrphans lists the orphans of an instance on the engine. It only reads: every
// request it makes is a GET. A kind that the engine does not list is left out, and
// the error says so. pods lists the Pods of the instance's database; it is called
// after the engine has answered, so a Pod made meanwhile is known. instanceID is the
// instance's, "" when it has none.
//
// A name that merely begins with "ratchet-" is never enough. A resource is left alone
// when it is labelled for another instance, or when a Pod has its name now. Else it
// is an orphan when
//   - its name ends in the hash of the id of one of the Pods (OrphanOldSlug), or
//   - its name is exactly the slug-only one of one of the Pods, which has a hashed one
//     now, and it looks as it was made then (madeWithOldName) (OrphanOldName), or
//   - it is labelled for this very instance (OrphanNoPod).
func FindOrphans(ctx context.Context, dc *DockerClient, instanceID string, pods func(context.Context) ([]model.Pod, error)) ([]Orphan, error) {
	all, listErr := dc.listEngineResources(ctx)
	list, err := pods(ctx)
	if err != nil {
		return nil, errors.Join(listErr, fmt.Errorf("list the Pods: %w", err))
	}
	exists := map[string]bool{}
	for _, r := range all {
		exists[r.kind+" "+r.name] = true
	}
	current := map[string]bool{}
	byHash, bySlug := map[string][]model.Pod{}, map[string][]model.Pod{}
	for _, p := range list {
		key, slug := podResourceKey(p), strings.TrimSpace(p.Slug)
		current[key] = true
		if key != slug {
			sum := sha256.Sum256([]byte(p.ID))
			hash := hex.EncodeToString(sum[:4])
			byHash[hash] = append(byHash[hash], p)
			bySlug[slug] = append(bySlug[slug], p)
		}
	}

	var out []Orphan
	for _, r := range all {
		m := podResourceNameRe.FindStringSubmatch(r.name)
		if m == nil {
			continue
		}
		part, key, owner := m[1], m[2], r.labels[InstanceLabel]
		if (owner != "" && owner != instanceID) || current[key] || current[r.labels[podContainerLabel]] ||
			!slices.Contains(kindParts[r.kind], part) {
			continue
		}
		o := Orphan{Kind: r.kind, Name: r.name, Running: r.running}
		var matches []model.Pod
		if h := hashedKeyRe.FindStringSubmatch(key); h != nil {
			matches = byHash[h[1]]
			o.Unsure = true
		}
		if len(matches) > 0 {
			o.Reason, o.Unsure = OrphanOldSlug, false
		} else if len(bySlug[key]) > 0 {
			old, err := dc.madeWithOldName(ctx, r, part, key)
			if err != nil {
				listErr = errors.Join(listErr, fmt.Errorf("inspect %s %s: %w", r.kind, r.name, err))
				continue
			}
			if old {
				matches, o.Reason = bySlug[key], OrphanOldName
			}
		}
		if o.Reason == "" {
			if owner == "" {
				continue
			}
			o.Reason, o.Unsure = OrphanNoPod, false
		}
		for i, p := range matches {
			if i == 0 {
				o.PodSlug = strings.TrimSpace(p.Slug)
			}
			name := "ratchet-" + part + "-" + podResourceKey(p)
			o.Siblings = append(o.Siblings, OrphanSibling{Name: name, Exists: exists[r.kind+" "+name]})
		}
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b Orphan) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
	})
	return out, listErr
}

// kindParts has the words in the names of each kind.
var kindParts = map[string][]string{
	"container": {"pod", "fw", "crypt", "du"},
	"network":   {"net"},
	"volume":    {"ws"},
}

// madeWithOldName reports whether r, which has the slug-only name of a Pod, looks like
// what Ratchet made while it used such names: a network was labelled with the slug; a
// volume or container had no label of Ratchet's, and a container was in the Pod's
// network. All of them were made before the instance label.
func (c *DockerClient) madeWithOldName(ctx context.Context, r engineResource, part, slug string) (bool, error) {
	labelled := false
	for k := range r.labels {
		// An image may carry others of Ratchet's (labelDerivedBaseImage).
		labelled = labelled || slices.Contains([]string{InstanceLabel, podContainerLabel, podHardeningLabel, "ratchet.pod", "ratchet.role"}, k)
	}
	switch part {
	case "net":
		return r.labels["ratchet.pod"] == slug && r.labels[InstanceLabel] == "", nil
	case "ws":
		return !labelled, nil
	case "pod":
		if labelled {
			return false, nil
		}
		insp, err := c.InspectContainer(ctx, r.id)
		if errors.Is(err, ErrNotFound) {
			return false, nil // it has gone since
		}
		if err != nil {
			return false, err
		}
		_, in := insp.NetworkSettings.Networks["ratchet-net-"+slug]
		return in || insp.HostConfig.NetworkMode == "ratchet-net-"+slug, nil
	}
	return false, nil // the sidecars are younger than the hashed names
}

// listEngineResources lists the engine's containers (stopped ones too), networks and
// volumes, whoever made them. What it could not list is in the error.
func (c *DockerClient) listEngineResources(ctx context.Context) (all []engineResource, err error) {
	var containers []struct {
		ContainerSummary
		State string `json:"State"`
	}
	if _, e := c.doJSON(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}}, nil, &containers); e != nil {
		err = errors.Join(err, fmt.Errorf("list the containers: %w", e))
	}
	for _, ct := range containers {
		for _, name := range ct.Names {
			name = strings.TrimPrefix(name, "/")
			if strings.Contains(name, "/") {
				continue // a link's
			}
			all = append(all, engineResource{kind: "container", name: name, id: ct.ID, labels: ct.Labels,
				running: slices.Contains([]string{"running", "paused", "restarting"}, ct.State)})
		}
	}
	var networks []NetworkInspect
	if _, e := c.doJSON(ctx, http.MethodGet, "/networks", nil, nil, &networks); e != nil {
		err = errors.Join(err, fmt.Errorf("list the networks: %w", e))
	}
	for _, n := range networks {
		all = append(all, engineResource{kind: "network", name: n.Name, id: n.ID, labels: n.Labels})
	}
	var volumes struct{ Volumes []VolumeInspect }
	if _, e := c.doJSON(ctx, http.MethodGet, "/volumes", nil, nil, &volumes); e != nil {
		err = errors.Join(err, fmt.Errorf("list the volumes: %w", e))
	}
	for _, v := range volumes.Volumes {
		all = append(all, engineResource{kind: "volume", name: v.Name, labels: v.Labels})
	}
	return all, err
}
