package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// listEngine is an engine that only lists and inspects: any request but a GET fails
// the test.
type listEngine struct {
	*httptest.Server
	mu         sync.Mutex
	paths      []string
	containers []map[string]any
	networks   []map[string]any
	volumes    []map[string]any
	inspect    map[string]any      // by container id
	users      map[string][]string // of a volume: names of containers
	fail       map[string]string   // path to error
}

func newListEngine(t *testing.T) *listEngine {
	e := &listEngine{inspect: map[string]any{}, users: map[string][]string{}, fail: map[string]string{}}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if r.Method != http.MethodGet {
			t.Errorf("the report made a %s %s", r.Method, r.URL.Path)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.paths = append(e.paths, path)
		if msg := e.fail[path]; msg != "" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, `{"message":%q}`, msg)
			return
		}
		var out any
		switch id := strings.TrimSuffix(strings.TrimPrefix(path, "containers/"), "/json"); {
		case path == "containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("stopped containers are not asked for")
			}
			out = e.containers
			if f := r.URL.Query().Get("filters"); f != "" {
				var filter struct{ Volume []string }
				if err := json.Unmarshal([]byte(f), &filter); err != nil || len(filter.Volume) != 1 {
					t.Errorf("filters %q", f)
					break
				}
				path += " volume " + filter.Volume[0]
				e.paths[len(e.paths)-1] = path
				if msg := e.fail[path]; msg != "" {
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprintf(w, `{"message":%q}`, msg)
					return
				}
				with := []map[string]any{}
				for _, c := range e.containers {
					if slices.Contains(e.users[filter.Volume[0]], strings.TrimPrefix(c["Names"].([]string)[0], "/")) {
						with = append(with, c)
					}
				}
				out = with
			}
		case path == "networks":
			out = e.networks
		case path == "volumes":
			out = map[string]any{"Volumes": e.volumes}
		case e.inspect[id] != nil:
			out = e.inspect[id]
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *listEngine) container(name, state, network string, labels map[string]string) {
	id := "id-" + name
	e.containers = append(e.containers, map[string]any{"Id": id, "Names": []string{"/" + name}, "State": state, "Labels": labels})
	e.inspect[id] = map[string]any{"Id": id, "Name": "/" + name,
		"HostConfig":      map[string]any{"NetworkMode": network},
		"NetworkSettings": map[string]any{"Networks": map[string]any{network: map[string]any{}}}}
}

func (e *listEngine) network(name string, labels map[string]string) {
	e.networks = append(e.networks, map[string]any{"Id": "id-" + name, "Name": name, "Labels": labels})
}

func (e *listEngine) volume(name string, labels map[string]string) {
	e.volumes = append(e.volumes, map[string]any{"Name": name, "Labels": labels})
}

func (e *listEngine) find(t *testing.T, instance string, pods ...model.Pod) ([]Orphan, error) {
	t.Helper()
	dc, err := NewDockerClient(e.URL)
	if err != nil {
		t.Fatal(err)
	}
	return FindOrphans(context.Background(), dc, instance, func(context.Context) ([]model.Pod, error) { return pods, nil })
}

func ownedPod(id, slug string) model.Pod {
	return model.Pod{ID: id, Slug: slug, OwnerUserID: "alice"}
}

func TestFindOrphans(t *testing.T) {
	infra, nobody := ownedPod("p1", "infra"), model.Pod{ID: "p2", Slug: "nobody"}
	const key = "infra-f64551fc" // sha256("p1")
	if got := podResourceKey(infra); got != key {
		t.Fatalf("key %q", got)
	}
	mine, theirs := map[string]string{InstanceLabel: "me"}, map[string]string{InstanceLabel: "other"}
	sib := func(part string, exists bool) []OrphanSibling {
		return []OrphanSibling{{"ratchet-" + part + "-" + key, exists}}
	}
	// A Pod whose slug itself ends like a hash.
	odd := ownedPod("p3", "job-deadbeef")
	oddKey := podResourceKey(odd)

	for _, tc := range []struct {
		name  string
		setup func(e *listEngine)
		pods  []model.Pod
		want  []Orphan
	}{
		{"nothing there", func(*listEngine) {}, []model.Pod{infra, nobody}, nil},
		{"present names", func(e *listEngine) {
			e.volume("ratchet-ws-"+key, nil) // made before volumes were labelled
			e.volume("ratchet-ws-nobody", nil)
			e.network("ratchet-net-"+key, mine)
			e.container("ratchet-pod-"+key, "running", "ratchet-net-"+key, mine)
			e.container("ratchet-fw-"+key, "running", "ratchet-net-"+key, mine)
			e.containers[len(e.containers)-1]["Names"] = []string{"/ratchet-fw-" + key, "/ratchet-fw-" + key + "/db"} // a link's name
			e.container("ratchet-pod-nobody", "running", "ratchet-net-nobody", nil)
		}, []model.Pod{infra, nobody}, nil},
		{"old volume beside the hashed one", func(e *listEngine) {
			e.volume("ratchet-ws-infra", nil)
			e.volume("ratchet-ws-"+key, mine)
		}, []model.Pod{infra}, []Orphan{{Kind: "volume", Name: "ratchet-ws-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("ws", true)}}},
		{"old volume alone", func(e *listEngine) { e.volume("ratchet-ws-infra", nil) },
			[]model.Pod{infra}, []Orphan{{Kind: "volume", Name: "ratchet-ws-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("ws", false)}}},
		{"old container running, and its network", func(e *listEngine) {
			// An image can pass on a label of Ratchet's that is not one of a Pod container.
			e.container("ratchet-pod-infra", "running", "ratchet-net-infra", map[string]string{labelDerivedBaseImage: "x"})
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra"})
			e.container("ratchet-pod-"+key, "exited", "ratchet-net-"+key, mine)
		}, []model.Pod{infra}, []Orphan{
			{Kind: "container", Name: "ratchet-pod-infra", Reason: OrphanOldName, PodSlug: "infra", Running: true, Siblings: sib("pod", true)},
			{Kind: "network", Name: "ratchet-net-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("net", false)},
		}},
		{"old container stopped", func(e *listEngine) {
			e.container("ratchet-pod-infra", "exited", "ratchet-net-infra", nil)
		}, []model.Pod{infra}, []Orphan{{Kind: "container", Name: "ratchet-pod-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("pod", false)}}},
		{"the old name, but not made by an old Ratchet", func(e *listEngine) {
			e.container("ratchet-pod-infra", "running", "bridge", nil)
			e.network("ratchet-net-infra", nil)
			e.volume("ratchet-ws-infra", map[string]string{"ratchet.pod": "infra"})
			e.container("ratchet-fw-infra", "running", "ratchet-net-infra", nil)
		}, []model.Pod{infra}, nil},
		{"an ownerless Pod uses the name", func(e *listEngine) { e.volume("ratchet-ws-infra", nil) },
			[]model.Pod{infra, {ID: "p9", Slug: "infra"}}, nil},
		{"two owners have the slug", func(e *listEngine) { e.volume("ratchet-ws-infra", nil) },
			[]model.Pod{infra, ownedPod("p4", "infra")}, []Orphan{{Kind: "volume", Name: "ratchet-ws-infra", Reason: OrphanOldName, PodSlug: "infra",
				Siblings: []OrphanSibling{{"ratchet-ws-" + key, false}, {"ratchet-ws-" + podResourceKey(ownedPod("p4", "infra")), false}}}}},
		{"a slug that ends in 8 hex", func(e *listEngine) {
			e.volume("ratchet-ws-job-deadbeef", nil) // of this Pod before, or of another Ratchet's Pod "job"
			e.volume("ratchet-ws-"+oddKey, mine)
			e.volume("ratchet-ws-job-cafebabe", nil) // no Pod here has that hash or slug
		}, []model.Pod{odd}, []Orphan{{Kind: "volume", Name: "ratchet-ws-job-deadbeef", Reason: OrphanOldName, PodSlug: "job-deadbeef", HashLike: true,
			Siblings: []OrphanSibling{{"ratchet-ws-" + oddKey, true}}}}},
		{"a slug that is another Pod's present key", func(e *listEngine) {
			e.volume("ratchet-ws-"+key, nil)
			e.container("ratchet-pod-"+key, "running", "ratchet-net-"+key, nil)
		}, []model.Pod{infra, ownedPod("p5", key)}, nil},
		{"an earlier slug", func(e *listEngine) { e.volume("ratchet-ws-before-f64551fc", nil) },
			[]model.Pod{infra}, []Orphan{{Kind: "volume", Name: "ratchet-ws-before-f64551fc", Reason: OrphanOldSlug, PodSlug: "infra", Siblings: sib("ws", false)}}},
		{"no Pod", func(e *listEngine) {
			e.volume("ratchet-ws-gone-00000000", mine)
			e.volume("ratchet-ws-gone-11111111", theirs)
			e.volume("ratchet-ws-gone-22222222", nil)
			e.container("ratchet-pod-gone-00000000", "paused", "x", mine)
			// Its label names the Pod it is of.
			e.container("ratchet-pod-aside", "running", "x", map[string]string{InstanceLabel: "me", podContainerLabel: key})
		}, []model.Pod{infra}, []Orphan{
			{Kind: "container", Name: "ratchet-pod-gone-00000000", Reason: OrphanNoPod, Running: true},
			{Kind: "volume", Name: "ratchet-ws-gone-00000000", Reason: OrphanNoPod},
		}},
		{"the live Pod of another instance, its volume and network older than labels", func(e *listEngine) {
			e.container("ratchet-pod-infra", "running", "ratchet-net-infra", map[string]string{InstanceLabel: "other", podContainerLabel: "infra"})
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra"})
			e.volume("ratchet-ws-infra", nil)
		}, []model.Pod{infra}, nil},
		{"the same, its container renamed", func(e *listEngine) {
			e.container("aside", "exited", "ratchet-net-infra", map[string]string{InstanceLabel: "other", podContainerLabel: "infra"})
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra"})
			e.volume("ratchet-ws-infra", nil)
		}, []model.Pod{infra}, nil},
		{"only a network is labelled for another instance", func(e *listEngine) {
			e.container("ratchet-pod-infra", "running", "ratchet-net-infra", nil)
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra", InstanceLabel: "other"})
			e.volume("ratchet-ws-infra", nil)
			e.volume("ratchet-ws-before-f64551fc", nil)
			e.network("ratchet-net-before-f64551fc", theirs)
		}, []model.Pod{infra}, nil},
		{"another instance has a hashed Pod of the slug", func(e *listEngine) {
			e.container("ratchet-pod-infra-12345678", "running", "x", theirs) // says nothing of the old name
			e.volume("ratchet-ws-infra", nil)
		}, []model.Pod{infra}, []Orphan{{Kind: "volume", Name: "ratchet-ws-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("ws", false)}}},
		{"a volume that someone else's container has", func(e *listEngine) {
			e.container("some-db", "exited", "x", nil)
			e.users["ratchet-ws-infra"] = []string{"some-db"}
			e.users["ratchet-ws-before-f64551fc"] = []string{"some-db"}
			e.volume("ratchet-ws-infra", nil)
			e.volume("ratchet-ws-before-f64551fc", nil)
		}, []model.Pod{infra}, nil},
		{"a volume that containers of ours have", func(e *listEngine) {
			e.container("ratchet-pod-infra", "exited", "ratchet-net-infra", nil)
			e.container("tool", "exited", "x", mine)
			e.users["ratchet-ws-infra"] = []string{"ratchet-pod-infra", "tool"}
			e.volume("ratchet-ws-infra", nil)
		}, []model.Pod{infra}, []Orphan{
			{Kind: "container", Name: "ratchet-pod-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("pod", false)},
			{Kind: "volume", Name: "ratchet-ws-infra", Reason: OrphanOldName, PodSlug: "infra", Siblings: sib("ws", false)},
		}},
		{"labelled for this instance, whoever has it", func(e *listEngine) {
			e.container("some-db", "running", "x", nil)
			e.users["ratchet-ws-gone"] = []string{"some-db"}
			e.volume("ratchet-ws-gone", mine)
			e.network("ratchet-net-gone", theirs)
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra", InstanceLabel: "me"}) // not as it was then
		}, []model.Pod{infra}, []Orphan{
			{Kind: "network", Name: "ratchet-net-infra", Reason: OrphanNoPod},
			{Kind: "volume", Name: "ratchet-ws-gone", Reason: OrphanNoPod},
		}},
		{"another instance's", func(e *listEngine) {
			e.volume("ratchet-ws-infra", theirs)
			e.volume("ratchet-ws-before-f64551fc", theirs)
			e.network("ratchet-net-infra", map[string]string{"ratchet.pod": "infra", InstanceLabel: "other"})
			e.container("ratchet-pod-infra", "running", "ratchet-net-infra", theirs)
		}, []model.Pod{infra}, nil},
		{"unrelated", func(e *listEngine) {
			e.volume("ratchet-data", nil)
			e.volume("ratchet-ws-", mine)
			e.volume("ratchet-ws-infrared", nil)
			e.volume("my-ratchet-ws-infra", nil)
			e.volume("ratchet-pod-infra", mine)         // a container's name
			e.volume("ratchet-ws-nobody-3946ca64", nil) // the hash of a Pod that never had it in a name
			e.network("ratchet-net", nil)
			e.container("ratchet", "running", "ratchet-net", mine)
			e.container("ratchet-pod-tool", "running", "ratchet-net-tool", nil)
			e.container("ratchet-socket-proxy", "running", "ratchet-control", nil)
		}, []model.Pod{infra, nobody}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListEngine(t)
			tc.setup(e)
			got, err := e.find(t, "me", tc.pods...)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// Any label that Ratchet gave its containers later means that this is no old one.
func TestFindOrphansLaterLabels(t *testing.T) {
	for _, label := range []string{InstanceLabel, podContainerLabel, podHardeningLabel, "ratchet.pod", "ratchet.role"} {
		e := newListEngine(t)
		e.container("ratchet-pod-infra", "running", "ratchet-net-infra", map[string]string{label: ""})
		if got, err := e.find(t, "me", ownedPod("p1", "infra")); err != nil || got != nil {
			t.Errorf("%s: got %+v, %v", label, got, err)
		}
	}
}

// Podman's inspect may give the network in one place, Docker's in another; a name with a
// slash is a link's, and a resource of another kind is no sibling.
func TestFindOrphansDetails(t *testing.T) {
	e := newListEngine(t)
	e.container("ratchet-pod-infra", "running", "ratchet-net-infra", nil)
	e.inspect["id-ratchet-pod-infra"].(map[string]any)["NetworkSettings"] = map[string]any{}
	e.containers[0]["Names"] = []string{"/ratchet-pod-infra", "/other/ratchet-pod-infra", "/ratchet-pod-x/y"}
	e.volume("ratchet-pod-infra-f64551fc", nil)
	e.volume("ratchet-ws-infra-f64551fc-old", nil)
	got, err := e.find(t, "me", ownedPod("p1", "infra"))
	if err != nil || len(got) != 1 || got[0].Name != "ratchet-pod-infra" || got[0].Siblings[0].Exists {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Once its time is up it makes no more requests, and says so once.
func TestFindOrphansManyOnASlowEngine(t *testing.T) {
	const n = 3000
	e := newListEngine(t)
	var pods []model.Pod
	for i := range n {
		slug := fmt.Sprint("s", i)
		pods = append(pods, ownedPod("id-"+slug, slug))
		e.volume("ratchet-ws-"+slug, nil)
		e.container("ratchet-pod-"+slug, "running", "ratchet-net-"+slug, nil)
	}
	dc, err := NewDockerClient(e.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	got, err := FindOrphans(ctx, dc, "me", func(context.Context) ([]model.Pod, error) {
		cancel()
		return pods, nil
	})
	if len(got) != 0 || err == nil || len(err.Error()) > 400 ||
		!strings.Contains(err.Error(), "3000 of 3000 containers could not be inspected, first \"ratchet-pod-s0\": ") ||
		!strings.Contains(err.Error(), "3000 of 3000 volumes could not be checked for the containers that have them, first \"ratchet-ws-s0\": ") {
		t.Errorf("got %d, %v", len(got), err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.paths) != 3 {
		t.Errorf("%d requests, want the 3 lists", len(e.paths))
	}
}

// A Pod made while the report runs is known: the database is read after the engine.
func TestFindOrphansPodMadeMeanwhile(t *testing.T) {
	e := newListEngine(t)
	pod := ownedPod("p1", "infra")
	e.volume("ratchet-ws-"+podResourceKey(pod), map[string]string{InstanceLabel: "me"})
	dc, err := NewDockerClient(e.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FindOrphans(context.Background(), dc, "me", func(context.Context) ([]model.Pod, error) {
		if want := []string{"containers/json", "networks", "volumes"}; !reflect.DeepEqual(e.paths, want) {
			t.Errorf("the Pods are read after %q, want after %q", e.paths, want)
		}
		return []model.Pod{pod}, nil
	})
	if err != nil || got != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Without an instance id nothing is known to be this instance's by its label.
func TestFindOrphansNoInstanceID(t *testing.T) {
	e := newListEngine(t)
	e.volume("ratchet-ws-gone-00000000", map[string]string{InstanceLabel: "other"})
	e.volume("ratchet-ws-gone", map[string]string{InstanceLabel: ""})
	if got, err := e.find(t, "", ownedPod("p1", "infra")); err != nil || got != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

// It lists each kind once and inspects only a container that can be an old one.
func TestFindOrphansRequests(t *testing.T) {
	e := newListEngine(t)
	e.container("ratchet-pod-infra", "running", "ratchet-net-infra", nil)
	e.container("ratchet-pod-infra-f64551fc", "running", "ratchet-net-infra-f64551fc", nil)
	e.container("postgres", "running", "bridge", nil)
	e.volume("ratchet-ws-infra", nil)
	if got, err := e.find(t, "me", ownedPod("p1", "infra")); err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	want := []string{"containers/json", "networks", "volumes", "containers/id-ratchet-pod-infra/json", "containers/json volume ratchet-ws-infra"}
	if !reflect.DeepEqual(e.paths, want) {
		t.Errorf("requests %q, want %q", e.paths, want)
	}
}

func TestFindOrphansErrors(t *testing.T) {
	infra := ownedPod("p1", "infra")
	setup := func() *listEngine {
		e := newListEngine(t)
		e.container("ratchet-pod-infra", "running", "ratchet-net-infra", nil)
		e.volume("ratchet-ws-infra", nil)
		return e
	}
	for path, want := range map[string]struct {
		n   int
		err string
	}{
		"networks":                             {2, "list the networks: "},
		"volumes":                              {1, "list the volumes: "},
		"containers/json":                      {0, "list the containers: "},
		"containers/id-ratchet-pod-infra/json": {1, `1 of 1 containers could not be inspected, first "ratchet-pod-infra": `},
		"containers/json volume ratchet-ws-infra": {1, `1 of 1 volumes could not be checked for the containers that have them, first "ratchet-ws-infra": `},
	} {
		e := setup()
		e.fail[path] = "proxy says no"
		got, err := e.find(t, "me", infra)
		if len(got) != want.n || err == nil || !strings.Contains(err.Error(), want.err) || !strings.Contains(err.Error(), "proxy says no") {
			t.Errorf("%s: got %+v, %v", path, got, err)
		}
	}

	e := setup()
	delete(e.inspect, "id-ratchet-pod-infra") // it went between the list and the inspect
	if got, err := e.find(t, "me", infra); err != nil || len(got) != 1 || got[0].Kind != "volume" {
		t.Errorf("gone: got %+v, %v", got, err)
	}

	dc, err := NewDockerClient(setup().URL)
	if err != nil {
		t.Fatal(err)
	}
	broken := errors.New("broken")
	if got, err := FindOrphans(context.Background(), dc, "me", func(context.Context) ([]model.Pod, error) { return nil, broken }); got != nil || !errors.Is(err, broken) {
		t.Errorf("no Pods: got %+v, %v", got, err)
	}
}
