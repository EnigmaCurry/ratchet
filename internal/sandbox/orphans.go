package sandbox

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	// Nothing in it proves whose it is: another Ratchet may have a Pod of that slug.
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
	// HashLike: an OrphanOldName whose slug itself ends like a hashed name, so this
	// can also be the present name of some other Pod, of the slug before that.
	HashLike bool
	Running  bool // a container that is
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
var podResourceNameRe = regexp.MustCompile(`(?s)^ratchet-(pod|ws|net|fw|crypt|du)-(.+)$`)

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
//   - it is labelled for this very instance (OrphanNoPod, or one of the others when a
//     Pod matches as below), or
//   - its name ends in the hash of the id of one of the Pods (OrphanOldSlug), or
//   - its name is exactly the slug-only one of one of the Pods, which has a hashed one
//     now, and it looks as it was made then (madeWithOldName) (OrphanOldName).
//
// The last two are not for one without a label that others prove to be someone else's:
// when anything with the same key is labelled for another instance, or when a container
// that is neither labelled for this instance nor itself such an orphan has the volume.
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

	foreignKeys := map[string]bool{} // used by another instance
	for _, r := range all {
		if owner := r.labels[InstanceLabel]; owner != "" && owner != instanceID {
			foreignKeys[r.labels[podContainerLabel]] = true
			if m := podResourceNameRe.FindStringSubmatch(r.name); m != nil {
				foreignKeys[m[2]] = true
			}
		}
	}

	var out []Orphan
	unread, unknown := failures{what: "containers could not be inspected"}, failures{what: "volumes could not be checked for the containers that have them"}
	ours := map[string]bool{} // containers, by id
	// Containers come first in all, so ours is complete when a volume needs it.
	for _, r := range all {
		owner := r.labels[InstanceLabel]
		if r.kind == "container" && owner != "" && owner == instanceID {
			ours[r.id] = true
		}
		m := podResourceNameRe.FindStringSubmatch(r.name)
		if m == nil {
			continue
		}
		part, key := m[1], m[2]
		if (owner != "" && owner != instanceID) || current[key] || current[r.labels[podContainerLabel]] ||
			!slices.Contains(kindParts[r.kind], part) {
			continue
		}
		o := Orphan{Kind: r.kind, Name: r.name, Running: r.running}
		var matches []model.Pod
		h := hashedKeyRe.FindStringSubmatch(key)
		if h != nil {
			matches = byHash[h[1]]
		}
		if len(matches) > 0 {
			o.Reason = OrphanOldSlug
		} else if len(bySlug[key]) > 0 {
			if r.kind == "container" {
				unread.total++
			}
			old, err := dc.madeWithOldName(ctx, r, part, key)
			if err != nil {
				unread.add(r.name, err)
				continue
			}
			if old {
				matches, o.Reason, o.HashLike = bySlug[key], OrphanOldName, h != nil
			}
		}
		if owner == "" {
			if o.Reason == "" || foreignKeys[key] {
				continue
			}
			if r.kind == "volume" {
				unknown.total++
				users, err := dc.containersWith(ctx, "volume", r.name)
				if err != nil {
					unknown.add(r.name, err)
					continue
				}
				if slices.ContainsFunc(users, func(c ContainerSummary) bool { return !ours[c.ID] }) {
					continue
				}
			}
		} else if o.Reason == "" {
			o.Reason = OrphanNoPod
		}
		if r.kind == "container" {
			ours[r.id] = true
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
	return out, errors.Join(listErr, unread.err(), unknown.err())
}

// failures sums up the requests that failed for one resource each: there can be
// thousands.
type failures struct {
	what     string
	n, total int
	first    error
}

func (f *failures) add(name string, err error) {
	if f.n++; f.first == nil {
		f.first = fmt.Errorf("%q: %w", name, err)
	}
}

func (f *failures) err() error {
	if f.n == 0 {
		return nil
	}
	return fmt.Errorf("%d of %d %s, first %w", f.n, f.total, f.what, f.first)
}

// containersWith lists the containers, stopped ones too, that the engine's filter of that
// name, as "volume" or "label", has for the value.
func (c *DockerClient) containersWith(ctx context.Context, filter, value string) (out []ContainerSummary, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err // no request for each of the rest
	}
	filters, err := json.Marshal(map[string][]string{filter: {value}})
	if err != nil {
		return nil, err
	}
	var body json.RawMessage
	if _, err = c.doJSON(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &body); err != nil {
		return nil, err
	}
	// "None" is [], or null, as which Go encodes a nil slice. No body at all is not, nor is
	// a list of what is no container.
	if len(body) == 0 {
		return nil, errors.New("docker: the engine's answer to a list of containers is empty")
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("docker: the engine's answer is no list of containers: %w", err)
	}
	if slices.ContainsFunc(out, func(c ContainerSummary) bool { return c.ID == "" }) {
		return nil, errors.New("docker: the engine's answer is no list of containers")
	}
	return out, nil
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
		if err := ctx.Err(); err != nil {
			return false, err // no request for each of the rest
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
// volumes, in that order, whoever made them. What it could not list is in the error.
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
