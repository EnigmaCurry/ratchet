package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Fake Docker Engine API server
// ---------------------------------------------------------------------------

type fakeContainer struct {
	id               string
	name             string
	image            string
	imageID          string
	hostname         string
	user             string
	running          bool
	env              []string
	workingDir       string
	cmd              []string
	networkMode      string
	pidMode          string
	binds            []string
	capAdd           []string
	capDrop          []string
	readonlyRootfs   bool
	devices          []DeviceMapping
	securityOpt      []string
	init             bool
	memory           int64
	memorySwap       int64
	nanoCPUs         int64
	gocryptfsMounted bool
	gocryptfsStdin   string
	tmuxActive       bool
	autoRemove       bool
	entrypoint       []string
	tmpfs            map[string]string
	shmSize          int64
	pidsLimit        int64
	nftScripts       []string        // in this run
	nftChains        map[string]bool // of the table ratchet_loads
	starts           int
	procs            []*fakeProc
	labels           map[string]string
}

type fakeProc struct {
	pid      int
	cmd      string
	running  bool
	exitCode int
}

type fakeExec struct {
	id        string
	container *fakeContainer
	// cfg is the exec as created, except that a cleanUserExec command
	// (/usr/bin/env -i NAME=VALUE... prog args, prog a bare name) is
	// unwrapped: Cmd is prog args and the assignments follow Env, so the
	// fake's handlers and the tests' matchers see the program it runs. raw
	// is the exec as created.
	cfg      ExecConfig
	raw      ExecConfig
	running  bool
	exitCode int
	pid      int // the engine's, of a running one
}

type fakeDocker struct {
	mu sync.Mutex

	volumes         map[string]bool
	volumeLabels    map[string]map[string]string // labels of each existing volume, as created
	createdLabels   map[string]map[string]string // labels of every create request, keyed "container:NAME", "volume:NAME" or "network:NAME" (kept after removal)
	networks        map[string]map[string]string
	networkInternal map[string]bool
	images          map[string]bool
	containers      map[string]*fakeContainer
	byID            map[string]*fakeContainer
	execs           map[string]*fakeExec
	createExecHook  func(cmd []string) // called before an exec is created, without f.mu

	fs         map[string]string
	dirs       map[string]bool
	modes      map[string]string // path -> octal mode recorded by secret write
	executable map[string]bool

	bootstrapRan map[string]bool
	// bootstrapRuns counts bootstrap.sh runs; bootstrapExit, when set, is
	// the exit code of the user's bootstrap.sh (stage C).
	bootstrapRuns int
	bootstrapExit int
	// bootstrapHook, when set, runs (with f.mu) as bootstrap.sh starts unasked.
	bootstrapHook func()
	// approvedRuns lists the contents of the approved bootstrap.sh copies that
	// ran; bootReadHook, when set, runs (with f.mu) right after bootstrap.sh
	// was read for the approval check.
	approvedRuns []string
	bootReadHook func()
	// bootShortRead makes bootstrap.sh look longer than what is read of it;
	// approvedHook, when set, runs (without f.mu) while an approved copy runs.
	bootShortRead bool
	approvedHook  func()

	sevenzOutput  []byte
	sevenzMissing bool
	exportArgs    []string // of exportWorkspace7zScript
	exportStdin   string
	// staged is the archive of importStageScript, which prints importManifest
	// ("": "none"). The extraction writes importBoot
	// as bootstrap.sh.
	staged         []byte
	importManifest string
	importBoot     string

	podBinariesOutput string

	nextCID int
	nextEID int
	nextPID int

	commandHandler func(slug, command string) (output string, exitCode int, duration time.Duration)
	pythonHandler  func(cfg ExecConfig, stdin []byte) (stdout, stderr string, exitCode int)
	// shHandler, when set, may answer an attached "sh -c" exec (ok=true)
	// with its own output and exit code (the script's own arguments, if any,
	// follow it in cfg.Cmd).
	shHandler func(cfg ExecConfig) (stdout, stderr string, exitCode int, ok bool)

	// streamHandler, when set, serves an attached exec interactively instead of
	// the read-all-stdin-then-run path. It gets stdin exactly as the client sent
	// it (a real daemon passes those bytes to the process unchanged) and a writer
	// that frames stdout, and returns false to decline the exec.
	streamHandler func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool
	// topHook and statsHook, when set, run (without f.mu) at the start of a
	// container top or stats request, with the container's name.
	topHook, statsHook func(name string)
	// removeHook, when set, runs (without f.mu) at the start of a container
	// remove request, with the container's name (or the name asked for, when
	// no such container exists).
	removeHook func(name string)
	// rawExecs lists every exec as created (before unwrapCleanExec).
	rawExecs []ExecConfig
	// badExecs lists the execs badServerExec refused; newTestManager fails
	// the test if any.
	badExecs []string

	statsCPUTotal  uint64
	statsCPUSys    uint64
	statsOnlineCPU int
	statsMemUsage  uint64
	statsMemLimit  uint64
	statsInactive  uint64
	statsCalls     int

	pulledImages   []string
	removedImages  []string
	imageIDs       map[string]string            // tag -> image ID (default: derived from the tag); see fakeImageIDLocked
	imageLabels    map[string]map[string]string // tag -> labels (inherited from FROM, then a build's LABEL lines)
	imageLayers    map[string][]string          // tag -> layer diff IDs (default: one derived from the image ID); see fakeImageLayersLocked
	untagged       map[string]map[string]string // image ID -> labels of images a build took the last tag from
	buildNoLabels  bool                         // a build records no labels (an engine that drops them)
	buildNoLayer   bool                         // a build adds no layer (its RUN changed no file)
	buildCount     int
	lastBuildTag   string
	lastDockerfile string
	buildHTTPCode  int
	buildHTTPBody  string
	buildStreamErr string

	nftMissing bool
	// rootExecSkip makes every rootShellExec exec exit 0 without running its
	// script (as LD_TRACE_LOADED_OBJECTS in an image's ENV does).
	rootExecSkip bool
	// gocryptfsNoMount makes the gocryptfs mount script exit 0 without
	// mounting anything.
	gocryptfsNoMount bool
	nftLost          bool // the rules are loaded, but the answer is that they are not
	nftFailErr       string
	nftHold          func(load func()) // gets the load instead, which is not answered

	// podmanInspect makes container inspect answer the way Podman's
	// Docker-compatible API does: Config.Image as the resolved reference
	// ("localhost/<short name>") and a user-defined network reported as
	// NetworkMode "bridge", named only under NetworkSettings.Networks.
	podmanInspect bool

	// cryptExecs records every cryptmount exec (in a crypt helper);
	// cryptMountFail, when set, fails "cryptmount mount" with that message.
	cryptExecs     []fakeCryptExec
	cryptMountFail string
	// cryptMountHook, when set, runs (without f.mu) as "cryptmount mount"
	// starts; cryptUmountBlock, when set, holds "cryptmount umount" until
	// it is closed.
	cryptMountHook   func()
	cryptUmountBlock chan struct{}
	// startHook, when set, may fail a container start with a status and
	// message (e.g. an entrypoint missing from the image).
	startHook func(c *fakeContainer) (status int, msg string)

	// execInspectHook, when set, may answer an exec inspect with its own
	// status and body (a non-zero status); zero falls through to the fake's
	// own answer (e.g. a Podman 500 from an exec operation racing a
	// container removal).
	execInspectHook func(ex *fakeExec) (status int, body string)

	// removedOrder lists removed containers by name, in order;
	// removeRefused the removals refused for a dependent container.
	removedOrder  []string
	removeRefused []string

	// inspectCaps, when set, replaces the CapDrop and CapAdd container
	// inspect reports (an engine whose default capability set differs).
	inspectCaps func(c *fakeContainer) (capDrop, capAdd []string)

	// du (volume usage helper) behaviour and observations.
	duHandler    func(c *fakeContainer, cmd []string) (stdout, stderr string, exitCode int)
	duRuns       []*fakeContainer // helper container seen by each du exec
	volumeGetErr int              // when non-zero, GET /volumes/{name} answers this status
	// inspectDelay delays GET /volumes/{name}; inspectCur/inspectMax track
	// concurrent inspects per volume (one flight per Pod means at most 1).
	inspectDelay time.Duration
	inspectCur   map[string]int
	inspectMax   int
	inspectCalls int
	// createHook, when set, runs at the start of every container create
	// (outside f.mu); a non-zero return fails the create with that status.
	createHook func(name string) int
	// requestHook, when set, sees every request first (method and path,
	// without f.mu); a non-zero status answers it with that status.
	requestHook func(method, path string) int
	// versionKind is how GET /version answers: "" or "docker" as Docker
	// Engine, "podman" as Podman's compatible API, "podman-headers" with
	// only Podman's headers (a Docker-like body), "podman-components" with
	// only its "Podman Engine" component (headers stripped by a proxy),
	// "empty" with a body naming no version, "none" with a 403 (a proxy
	// blocking it).
	versionKind string
	// infoKind is how GET /info answers: "" with a 404 (as before), "docker"
	// as Docker Engine, "podman" as Podman with its headers, and
	// "podman-stripped" as Podman's real body (no marker of its own) with
	// its headers stripped by a proxy.
	infoKind string
	// cpus is the NCPU that GET /info answers, if not 0. Unless infoKind is one of
	// Podman's, a container with more is refused, with cpuRefusal if it is set.
	cpus       int
	cpuRefusal string
	// memTotal is the MemTotal that GET /info answers, in bytes, if not 0.
	memTotal int64
	// selinux makes GET /info list "name=selinux" and GET /libpod/info
	// say selinuxEnabled. libpodInfo: "always" (the default) answers it
	// whatever infoKind says, "" only when infoKind or versionKind is a
	// Podman kind, "blocked" never (403). selinuxProbes counts GET /info.
	selinux       bool
	libpodInfo    string
	selinuxProbes int
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		volumes:         map[string]bool{},
		volumeLabels:    map[string]map[string]string{},
		createdLabels:   map[string]map[string]string{},
		networks:        map[string]map[string]string{},
		networkInternal: map[string]bool{},
		images:          map[string]bool{"ratchet-sandbox:latest": true},
		containers:      map[string]*fakeContainer{},
		byID:            map[string]*fakeContainer{},
		execs:           map[string]*fakeExec{},
		fs:              map[string]string{},
		dirs:            map[string]bool{},
		modes:           map[string]string{},
		executable:      map[string]bool{},
		bootstrapRan:    map[string]bool{},
		nextPID:         10,
		// Most tests run with no GET /info; the SELinux probe still gets an
		// answer (SELinux off) so encrypted Pods boot. Tests of a failed
		// probe set "blocked".
		libpodInfo: "always",

		sevenzOutput: []byte("fake-7z-archive"),

		statsCPUTotal:  1_000_000_000,
		statsCPUSys:    10_000_000_000,
		statsOnlineCPU: 4,
		statsMemUsage:  1_048_576,
		statsMemLimit:  8_388_608,
		statsInactive:  262_144,
	}
}

func (f *fakeDocker) setFS(path, content string) {
	f.mu.Lock()
	f.fs[path] = content
	f.mu.Unlock()
}

func (f *fakeDocker) getFS(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fs[path]
}

func (f *fakeDocker) getMode(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modes[path]
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.requestHook
	f.mu.Unlock()
	if hook != nil {
		if status := hook(r.Method, r.URL.Path); status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"injected engine error"}`)
			return
		}
	}
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segs) == 0 {
		http.NotFound(w, r)
		return
	}
	switch segs[0] {
	case "volumes":
		f.handleVolumes(w, r, segs)
	case "networks":
		f.handleNetworks(w, r, segs)
	case "images":
		f.handleImages(w, r, segs)
	case "build":
		f.handleBuild(w, r)
	case "containers":
		f.handleContainers(w, r, segs)
	case "exec":
		f.handleExec(w, r, segs)
	case "version":
		f.handleVersion(w, r)
	case "info":
		f.handleInfo(w, r)
	case "v4.0.0":
		if len(segs) == 3 && segs[1] == "libpod" && segs[2] == "info" {
			f.handleLibpodInfo(w, r)
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDocker) handleInfo(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	kind, selinux, cpus, memTotal := f.infoKind, f.selinux, f.cpus, f.memTotal
	f.selinuxProbes++
	f.mu.Unlock()
	sel := ""
	if selinux {
		sel = `,"name=selinux"`
	}
	switch kind {
	case "docker":
		w.Header().Set("Server", "Docker/28.1.1 (linux)")
		_, _ = io.WriteString(w, `{"ServerVersion":"28.1.1","CgroupVersion":"2","SwapLimit":true,"NCPU":`+strconv.Itoa(cpus)+`,"MemTotal":`+strconv.FormatInt(memTotal, 10)+`,"SecurityOptions":["name=apparmor","name=seccomp,profile=builtin","name=cgroupns"`+sel+`]}`)
	case "podman", "podman-stripped":
		if kind == "podman" {
			w.Header().Set("Libpod-API-Version", "6.2.1")
			w.Header().Set("Server", "Libpod/6.2.1 (linux)")
		}
		// Podman's compatible /info does not list name=selinux here: only
		// /libpod/info says, as host.security.selinuxEnabled.
		_, _ = io.WriteString(w, `{"ServerVersion":"6.2.1","NCPU":`+strconv.Itoa(cpus)+`,"CgroupVersion":"2","SwapLimit":false,"SecurityOptions":["name=seccomp,profile=default","name=rootless"],"OSType":"linux","OperatingSystem":"arch","Driver":"overlay"}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDocker) handleLibpodInfo(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	kind, selinux, mode := f.infoKind, f.selinux, f.libpodInfo
	f.mu.Unlock()
	podman := strings.HasPrefix(kind, "podman") || strings.HasPrefix(f.versionKind, "podman")
	if mode == "blocked" || (mode != "always" && !podman) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Libpod-API-Version", "6.2.1")
	_, _ = fmt.Fprintf(w, `{"host":{"security":{"rootless":true,"seccompEnabled":true,"selinuxEnabled":%v}}}`, selinux)
}

func (f *fakeDocker) handleVersion(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	kind := f.versionKind
	f.mu.Unlock()
	switch kind {
	case "none":
		w.WriteHeader(http.StatusForbidden)
	case "podman":
		w.Header().Set("Libpod-API-Version", "5.2.0")
		w.Header().Set("Server", "Libpod/5.2.0 (linux)")
		_, _ = io.WriteString(w, `{"Platform":{"Name":"linux/amd64/arch-unknown"},"Components":[{"Name":"Podman Engine","Version":"5.2.0"}],"Version":"5.2.0","ApiVersion":"1.41"}`)
	case "podman-headers":
		w.Header().Set("Libpod-API-Version", "5.2.0")
		_, _ = io.WriteString(w, `{"Platform":{"Name":""},"Components":[{"Name":"Engine","Version":"5.2.0"}],"Version":"5.2.0","ApiVersion":"1.41"}`)
	case "podman-components":
		_, _ = io.WriteString(w, `{"Platform":{"Name":"linux/amd64/arch-unknown"},"Components":[{"Name":"Podman Engine","Version":"6.2.1"}],"Version":"6.2.1","ApiVersion":"1.41"}`)
	case "empty":
		_, _ = io.WriteString(w, `{}`)
	default:
		w.Header().Set("Server", "Docker/28.1.1 (linux)")
		_, _ = io.WriteString(w, `{"Platform":{"Name":"Docker Engine - Community"},"Components":[{"Name":"Engine","Version":"28.1.1"}],"Version":"28.1.1","ApiVersion":"1.49"}`)
	}
}

func (f *fakeDocker) handleVolumes(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) == 2 && segs[1] == "create" && r.Method == http.MethodPost {
		var body struct {
			Name   string            `json:"Name"`
			Labels map[string]string `json:"Labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.createdLabels["volume:"+body.Name] = body.Labels
		if f.volumes[body.Name] {
			f.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"volume already exists"}`)
			return
		}
		f.volumes[body.Name] = true
		f.volumeLabels[body.Name] = body.Labels
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Name":%q,"Driver":"local"}`, body.Name)
		return
	}
	if len(segs) == 2 && r.Method == http.MethodGet {
		f.mu.Lock()
		if f.inspectCur == nil {
			f.inspectCur = map[string]int{}
		}
		f.inspectCur[segs[1]]++
		f.inspectCalls++
		if f.inspectCur[segs[1]] > f.inspectMax {
			f.inspectMax = f.inspectCur[segs[1]]
		}
		delay := f.inspectDelay
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		f.mu.Lock()
		f.inspectCur[segs[1]]--
		exists, status := f.volumes[segs[1]], f.volumeGetErr
		vlabels, _ := json.Marshal(f.volumeLabels[segs[1]])
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"volume inspect failed"}`)
			return
		}
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"no such volume"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Name":%q,"Driver":"local","Mountpoint":"/var/lib/docker/volumes/%s/_data","Labels":%s}`, segs[1], segs[1], vlabels)
		return
	}
	if len(segs) == 2 && r.Method == http.MethodDelete {
		f.mu.Lock()
		delete(f.volumes, segs[1])
		delete(f.volumeLabels, segs[1])
		// A removed Pod volume loses its contents: the fake's file model
		// keys workspace paths absolutely, and every pod volume mounts at
		// /workspace, so wiping it empties /workspace.
		for p := range f.fs {
			if p == "/workspace" || strings.HasPrefix(p, "/workspace/") {
				delete(f.fs, p)
			}
		}
		for p := range f.dirs {
			if p == "/workspace" || strings.HasPrefix(p, "/workspace/") {
				delete(f.dirs, p)
			}
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeDocker) handleNetworks(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) == 2 && segs[1] == "create" && r.Method == http.MethodPost {
		var body struct {
			Name     string            `json:"Name"`
			Driver   string            `json:"Driver"`
			Internal bool              `json:"Internal"`
			Labels   map[string]string `json:"Labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		if _, ok := f.networks[body.Name]; ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"network exists"}`)
			return
		}
		f.networks[body.Name] = body.Labels
		f.createdLabels["network:"+body.Name] = body.Labels
		f.networkInternal[body.Name] = body.Internal
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Id":"net-%s"}`, body.Name)
		return
	}
	if len(segs) == 2 && r.Method == http.MethodGet {
		f.mu.Lock()
		labels, ok := f.networks[segs[1]]
		internal := f.networkInternal[segs[1]]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"network not found"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":       "net-" + segs[1],
			"Name":     segs[1],
			"Driver":   "bridge",
			"Internal": internal,
			"Labels":   labels,
		})
		return
	}
	if len(segs) == 2 && r.Method == http.MethodDelete {
		f.mu.Lock()
		for _, c := range f.containers {
			if c.networkMode == segs[1] {
				f.mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprintf(w, `{"message":"network %s has active endpoints (%s)"}`, segs[1], c.name)
				return
			}
		}
		delete(f.networks, segs[1])
		delete(f.networkInternal, segs[1])
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeDocker) handleImages(w http.ResponseWriter, r *http.Request, segs []string) {
	if r.Method == http.MethodGet && len(segs) == 2 && segs[1] == "json" {
		f.mu.Lock()
		list := []map[string]any{}
		for tag, ok := range f.images {
			if ok {
				list = append(list, map[string]any{"Id": f.fakeImageIDLocked(tag), "RepoTags": []string{tag}})
			}
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	if r.Method == http.MethodGet && len(segs) >= 3 && segs[len(segs)-1] == "json" {
		img := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json")
		f.mu.Lock()
		var id string
		var labels map[string]string
		var layers []string
		tags := []string{}
		if f.images[img] {
			tags = append(tags, img)
		} else {
			for tag, ok := range f.images {
				if ok && f.fakeImageIDLocked(tag) == img {
					tags = append(tags, tag)
				}
			}
			if len(tags) > 0 {
				img = tags[0]
			}
		}
		exists := f.images[img]
		if l, ok := f.untagged[img]; ok && !exists {
			exists, id, labels = true, img, l
		} else if exists {
			id = f.fakeImageIDLocked(img)
			labels = f.imageLabels[img]
			layers = f.fakeImageLayersLocked(img)
		}
		f.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such image: %s"}`, img)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "RepoTags": tags, "Config": map[string]any{"Labels": labels}, "RootFS": map[string]any{"Layers": layers}})
		return
	}
	if len(segs) == 2 && segs[1] == "create" && r.Method == http.MethodPost {
		img := r.URL.Query().Get("fromImage")
		f.mu.Lock()
		f.images[img] = true
		f.pulledImages = append(f.pulledImages, img)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"status":"Pulling %s"}`, img)
		return
	}
	if len(segs) >= 2 && r.Method == http.MethodDelete {
		img := strings.TrimPrefix(r.URL.Path, "/images/")
		f.mu.Lock()
		tags := []string{img}
		if strings.HasPrefix(img, "sha256:") {
			tags = nil
			for tag, ok := range f.images {
				if ok && f.fakeImageIDLocked(tag) == img {
					tags = append(tags, tag)
				}
			}
		}
		existed := len(tags) > 0 && f.images[tags[0]]
		if _, ok := f.untagged[img]; ok {
			existed = true
			delete(f.untagged, img)
		}
		for _, tag := range tags {
			delete(f.images, tag)
			delete(f.imageIDs, tag)
			delete(f.imageLabels, tag)
			delete(f.imageLayers, tag)
		}
		f.removedImages = append(f.removedImages, img)
		f.mu.Unlock()
		if !existed {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such image: %s"}`, img)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `[{"Untagged":%q}]`, img)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeDocker) handleBuild(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	httpCode := f.buildHTTPCode
	httpBody := f.buildHTTPBody
	streamErr := f.buildStreamErr
	f.buildCount++
	f.mu.Unlock()

	if httpCode >= 400 {
		w.WriteHeader(httpCode)
		if httpBody != "" {
			_, _ = io.WriteString(w, httpBody)
		}
		return
	}

	tag := r.URL.Query().Get("t")
	tr := tar.NewReader(r.Body)
	var dockerfile string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"message":"bad tar: %v"}`, err)
			return
		}
		if hdr.Name == "Dockerfile" {
			b, _ := io.ReadAll(tr)
			dockerfile = string(b)
		}
	}
	if dockerfile == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"Cannot locate specified Dockerfile: Dockerfile"}`)
		return
	}

	var baseImage string
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FROM ") {
			baseImage = strings.TrimSpace(strings.TrimPrefix(line, "FROM "))
			break
		}
	}

	f.mu.Lock()
	f.lastBuildTag = tag
	f.lastDockerfile = dockerfile
	baseExists := baseImage != "" && f.images[baseImage]
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if !baseExists {
		_, _ = fmt.Fprintf(w, "{\"errorDetail\":{\"message\":\"No such image: %s\"},\"error\":\"No such image: %s\"}\n", baseImage, baseImage)
		return
	}
	if streamErr != "" {
		_, _ = fmt.Fprintf(w, "{\"stream\":\"Step 1/5 : FROM %s\\n\"}\n", baseImage)
		_, _ = fmt.Fprintf(w, "{\"errorDetail\":{\"code\":100,\"message\":%q},\"error\":%q}\n", streamErr, streamErr)
		return
	}

	f.mu.Lock()
	if tag != "" {
		// Like a real engine: labels are inherited from the FROM image and
		// overridden by LABEL lines; the build adds one layer (the RUN),
		// or none when that changed nothing.
		labels := map[string]string{}
		for k, v := range f.imageLabels[baseImage] {
			labels[k] = v
		}
		for k, v := range parseFakeDockerfileLabels(dockerfile) {
			labels[k] = v
		}
		if f.buildNoLabels {
			labels = nil
		}
		baseLayers := f.fakeImageLayersLocked(baseImage)
		// The tag moves; the image it named stays, untagged if that was
		// its only tag.
		if f.images[tag] {
			if f.untagged == nil {
				f.untagged = map[string]map[string]string{}
			}
			old := f.fakeImageIDLocked(tag)
			f.untagged[old] = f.imageLabels[tag]
			for other, ok := range f.images {
				if ok && other != tag && f.fakeImageIDLocked(other) == old {
					delete(f.untagged, old)
				}
			}
		}
		f.images[tag] = true
		f.setFakeImageLocked(tag, fmt.Sprintf("%s#build%d", tag, f.buildCount), labels)
		f.imageLayers[tag] = append([]string(nil), baseLayers...)
		if !f.buildNoLayer {
			f.imageLayers[tag] = append(f.imageLayers[tag], "layer-"+f.fakeImageIDLocked(tag))
		}
	}
	f.mu.Unlock()

	_, _ = fmt.Fprintf(w, "{\"stream\":\"Step 1/5 : FROM %s\\n\"}\n", baseImage)
	_, _ = io.WriteString(w, "{\"stream\":\"\\n\"}\n")
	_, _ = io.WriteString(w, "{\"stream\":\"Step 4/5 : RUN apt-get update && apt-get install...\\r\\nSetting up packages...\\n\"}\n")
	_, _ = io.WriteString(w, "{\"stream\":\"Step 5/5 : USER 1000:1000\\n\"}\n")
	_, _ = fmt.Fprintf(w, "{\"stream\":\"Successfully tagged %s\\n\"}\n", tag)
}

func (f *fakeDocker) handleContainers(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) == 2 && segs[1] == "create" && r.Method == http.MethodPost {
		f.handleContainerCreate(w, r)
		return
	}
	if len(segs) == 2 && segs[1] == "json" && r.Method == http.MethodGet {
		all := r.URL.Query().Get("filters") != `{"status":["running"]}`
		var filters struct{ Label, Volume []string }
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		passes := func(c *fakeContainer) bool {
			for _, l := range filters.Label {
				if k, v, _ := strings.Cut(l, "="); c.labels[k] != v {
					return false
				}
			}
			for _, v := range filters.Volume {
				if !slices.ContainsFunc(c.binds, func(b string) bool { return strings.HasPrefix(b, v+":") }) {
					return false
				}
			}
			return true
		}
		list := []map[string]any{}
		f.mu.Lock()
		for _, c := range f.containers {
			if (all || c.running) && passes(c) {
				list = append(list, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Labels": c.labels})
			}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	if len(segs) == 2 && r.Method == http.MethodDelete {
		name := segs[1]
		f.runNameHook(name, func() func(string) { return f.removeHook })
		f.mu.Lock()
		if c := f.lookup(name); c != nil {
			// Like Podman, refuse to remove a container another one has
			// joined the PID namespace of (an encrypted Pod's crypt helper),
			// even with force=true.
			for _, o := range f.containers {
				if o != c && (o.pidMode == "container:"+c.id || o.pidMode == "container:"+c.name) {
					f.removeRefused = append(f.removeRefused, c.name)
					f.mu.Unlock()
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = fmt.Fprintf(w, `{"message":"container %s has dependent containers which must be removed before it: %s: container already exists"}`, c.id, o.id)
					return
				}
			}
			delete(f.containers, c.name)
			delete(f.byID, c.id)
			f.removedOrder = append(f.removedOrder, c.name)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(segs) == 3 {
		name, action := segs[1], segs[2]
		switch action {
		case "json":
			f.handleContainerInspect(w, r, name)
		case "start":
			f.handleContainerStart(w, r, name)
		case "top":
			f.handleContainerTop(w, r, name)
		case "stats":
			f.handleContainerStats(w, r, name)
		case "update":
			f.handleContainerUpdate(w, r, name)
		case "exec":
			f.handleExecCreate(w, r, name)
		default:
			http.NotFound(w, r)
		}
		return
	}
	http.NotFound(w, r)
}

func (f *fakeDocker) lookup(name string) *fakeContainer {
	if c, ok := f.byID[name]; ok {
		return c
	}
	return f.containers[name]
}

// refusesCPUs answers a container with more CPUs than the host has, as Docker does.
func (f *fakeDocker) refusesCPUs(w http.ResponseWriter, nano int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(f.infoKind, "podman") || f.cpus == 0 || nano <= int64(f.cpus)*1e9 {
		return false
	}
	w.WriteHeader(http.StatusBadRequest)
	if f.cpuRefusal != "" {
		_, _ = io.WriteString(w, f.cpuRefusal)
		return true
	}
	_, _ = fmt.Fprintf(w, `{"message":"range of CPUs is from 0.01 to %[1]d.00, as there are only %[1]d CPUs available"}`, f.cpus)
	return true
}

func (f *fakeDocker) handleContainerCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Image      string            `json:"Image"`
		Hostname   string            `json:"Hostname"`
		Env        []string          `json:"Env"`
		WorkingDir string            `json:"WorkingDir"`
		Cmd        []string          `json:"Cmd"`
		Entrypoint []string          `json:"Entrypoint"`
		User       string            `json:"User"`
		Labels     map[string]string `json:"Labels"`
		HostConfig struct {
			Tmpfs          map[string]string `json:"Tmpfs"`
			ShmSize        int64             `json:"ShmSize"`
			PidsLimit      int64             `json:"PidsLimit"`
			Init           bool              `json:"Init"`
			NetworkMode    string            `json:"NetworkMode"`
			PidMode        string            `json:"PidMode"`
			Binds          []string          `json:"Binds"`
			CapAdd         []string          `json:"CapAdd"`
			CapDrop        []string          `json:"CapDrop"`
			ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
			Devices        []DeviceMapping   `json:"Devices"`
			SecurityOpt    []string          `json:"SecurityOpt"`
			Memory         int64             `json:"Memory"`
			MemorySwap     int64             `json:"MemorySwap"`
			NanoCPUs       int64             `json:"NanoCpus"`
			AutoRemove     bool              `json:"AutoRemove"`
		} `json:"HostConfig"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	name := r.URL.Query().Get("name")

	if f.refusesCPUs(w, body.HostConfig.NanoCPUs) {
		return
	}
	f.mu.Lock()
	hook := f.createHook
	f.mu.Unlock()
	if hook != nil {
		if status := hook(name); status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"create refused by test hook"}`)
			return
		}
	}

	if strings.HasPrefix(body.HostConfig.NetworkMode, "container:") && body.Hostname != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"conflicting options: hostname and the network mode"}`)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; ok {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"name conflict"}`)
		return
	}
	if !f.images[body.Image] {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"message":"No such image: %s"}`, body.Image)
		return
	}
	id := fmt.Sprintf("cid-%d", f.nextCID)
	f.nextCID++
	c := &fakeContainer{
		id:             id,
		name:           name,
		image:          body.Image,
		imageID:        f.fakeImageIDLocked(body.Image),
		hostname:       body.Hostname,
		user:           body.User,
		env:            body.Env,
		workingDir:     body.WorkingDir,
		cmd:            body.Cmd,
		networkMode:    body.HostConfig.NetworkMode,
		pidMode:        body.HostConfig.PidMode,
		binds:          body.HostConfig.Binds,
		capAdd:         body.HostConfig.CapAdd,
		capDrop:        body.HostConfig.CapDrop,
		readonlyRootfs: body.HostConfig.ReadonlyRootfs,
		devices:        body.HostConfig.Devices,
		securityOpt:    body.HostConfig.SecurityOpt,
		init:           body.HostConfig.Init,
		memory:         body.HostConfig.Memory,
		memorySwap:     body.HostConfig.MemorySwap,
		nanoCPUs:       body.HostConfig.NanoCPUs,
		autoRemove:     body.HostConfig.AutoRemove,
		entrypoint:     body.Entrypoint,
		tmpfs:          body.HostConfig.Tmpfs,
		shmSize:        body.HostConfig.ShmSize,
		pidsLimit:      body.HostConfig.PidsLimit,
		labels:         body.Labels,
	}
	// Like Docker and Podman, binding a missing named volume creates it.
	for _, b := range body.HostConfig.Binds {
		if src, _, ok := strings.Cut(b, ":"); ok && src != "" && !strings.HasPrefix(src, "/") {
			f.volumes[src] = true
		}
	}
	f.containers[name] = c
	f.byID[id] = c
	f.createdLabels["container:"+name] = body.Labels
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
}

func (f *fakeDocker) handleContainerInspect(w http.ResponseWriter, _ *http.Request, name string) {
	f.mu.Lock()
	c := f.lookup(name)
	if c == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	image, netMode := c.image, c.networkMode
	capDrop, capAdd := append([]string(nil), c.capDrop...), append([]string(nil), c.capAdd...)
	if f.inspectCaps != nil {
		capDrop, capAdd = f.inspectCaps(c)
	}
	networks := map[string]any{}
	if netMode != "" && !strings.HasPrefix(netMode, "container:") {
		networks[netMode] = map[string]any{"NetworkID": "net-" + netMode}
	}
	if f.podmanInspect {
		if !strings.Contains(strings.SplitN(image, "/", 2)[0], ".") && !strings.HasPrefix(image, "localhost/") {
			image = "localhost/" + image
		}
		if len(networks) > 0 {
			netMode = "bridge"
		}
	}
	resp := map[string]any{
		"Id":    c.id,
		"Name":  "/" + c.name,
		"Image": c.imageID,
		"State": map[string]any{
			"Running":   c.running,
			"Status":    "running",
			"StartedAt": fmt.Sprintf("2026-01-01T00:00:%02dZ", c.starts),
		},
		"Config": map[string]any{
			"Image":    image,
			"Hostname": c.hostname,
			"User":     c.user,
			"Labels":   c.labels,
			"Env":      c.env,
		},
		"NetworkSettings": map[string]any{"Networks": networks},
		"HostConfig": map[string]any{
			"NetworkMode":    netMode,
			"PidMode":        c.pidMode,
			"CapAdd":         capAdd,
			"CapDrop":        capDrop,
			"SecurityOpt":    append([]string(nil), c.securityOpt...),
			"ReadonlyRootfs": c.readonlyRootfs,
			"Memory":         c.memory,
			"MemorySwap":     c.memorySwap,
			"NanoCpus":       c.nanoCPUs,
		},
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeDocker) handleContainerUpdate(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Memory     int64 `json:"Memory"`
		MemorySwap int64 `json:"MemorySwap"`
		NanoCPUs   int64 `json:"NanoCpus"`
		CpuPeriod  int64 `json:"CpuPeriod"`
		CpuQuota   int64 `json:"CpuQuota"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if f.refusesCPUs(w, body.NanoCPUs) {
		return
	}
	f.mu.Lock()
	c := f.lookup(name)
	if c == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	if body.Memory > 0 {
		c.memory = body.Memory
	}
	if body.MemorySwap != 0 {
		c.memorySwap = body.MemorySwap
	}
	if body.NanoCPUs > 0 {
		c.nanoCPUs = body.NanoCPUs
	}
	if body.CpuQuota > 0 && body.CpuPeriod > 0 {
		c.nanoCPUs = (body.CpuQuota * 1_000_000_000) / body.CpuPeriod
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"Warnings":[]}`)
}

func (f *fakeDocker) handleContainerStart(w http.ResponseWriter, _ *http.Request, name string) {
	f.mu.Lock()
	c := f.lookup(name)
	if c == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	if f.startHook != nil {
		if status, msg := f.startHook(c); status != 0 {
			f.mu.Unlock()
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"message":%q}`, msg)
			return
		}
	}
	c.running, c.starts = true, c.starts+1
	c.nftScripts, c.nftChains = nil, nil
	c.procs = []*fakeProc{
		{pid: 1, cmd: "/usr/bin/tini -- sleep infinity", running: true},
		{pid: 2, cmd: "sleep infinity", running: true},
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// loadNft carries out the commands for the table ratchet_loads as nft does, and keeps the rest
// of the script. If a chain is there that it creates, it does nothing. Caller must hold f.mu.
func (c *fakeContainer) loadNft(script string) (failure string) {
	header, rules, _ := strings.Cut(script, "\n\n")
	chains := maps.Clone(c.nftChains)
	if chains == nil {
		chains = map[string]bool{}
	}
	for line := range strings.Lines(header) {
		verb, chain, ok := strings.Cut(strings.TrimSpace(line), " chain inet ratchet_loads ")
		switch {
		case !ok:
		case verb == "add":
			chains[chain] = true
		case verb == "create" && chains[chain]:
			return "Error: Could not process rule: File exists"
		case verb == "create":
			chains[chain] = true
		case verb == "delete":
			delete(chains, chain)
		}
	}
	c.nftChains, c.nftScripts = chains, append(c.nftScripts, rules)
	return ""
}

func (f *fakeDocker) handleContainerTop(w http.ResponseWriter, _ *http.Request, name string) {
	f.runNameHook(name, func() func(string) { return f.topHook })
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.lookup(name)
	if c == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	if !c.running {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"container is not running"}`)
		return
	}
	resp := struct {
		Titles    []string   `json:"Titles"`
		Processes [][]string `json:"Processes"`
	}{Titles: []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"}}
	for _, p := range c.procs {
		resp.Processes = append(resp.Processes, []string{"root", strconv.Itoa(p.pid), "0", "0", "00:00:00", "?", "00:00:00", p.cmd})
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// runNameHook runs the hook get returns (read under f.mu) with the name of
// the container name or id refers to, without f.mu.
func (f *fakeDocker) runNameHook(name string, get func() func(string)) {
	f.mu.Lock()
	hook := get()
	if c := f.lookup(name); c != nil {
		name = c.name
	}
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
}

func (f *fakeDocker) handleContainerStats(w http.ResponseWriter, _ *http.Request, name string) {
	f.runNameHook(name, func() func(string) { return f.statsHook })
	f.mu.Lock()
	c := f.lookup(name)
	total, sys, cores := f.statsCPUTotal, f.statsCPUSys, f.statsOnlineCPU
	memUsage, memLimit, inactive := f.statsMemUsage, f.statsMemLimit, f.statsInactive
	f.statsCalls++
	if c == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w,
		`{"cpu_stats":{"cpu_usage":{"total_usage":%d,"percpu_usage":[%d]},"system_cpu_usage":%d,"online_cpus":%d},"memory_stats":{"usage":%d,"limit":%d,"stats":{"inactive_file":%d}}}`,
		total, total, sys, cores, memUsage, memLimit, inactive)
}

func (f *fakeDocker) handleExecCreate(w http.ResponseWriter, r *http.Request, containerName string) {
	var body struct {
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		AttachStdin  bool     `json:"AttachStdin"`
		Tty          bool     `json:"Tty"`
		Env          []string `json:"Env"`
		WorkingDir   string   `json:"WorkingDir"`
		Cmd          []string `json:"Cmd"`
		User         string   `json:"User"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil { // cut short by a cancelled client
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	hook := f.createExecHook
	f.mu.Unlock()
	if hook != nil {
		hook(body.Cmd)
	}
	if why := badServerExec(body.Cmd, body.Tty); why != "" {
		f.mu.Lock()
		f.badExecs = append(f.badExecs, why+": "+strings.Join(body.Cmd, " "))
		f.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"message":%q}`, "fake: "+why)
		return
	}
	f.mu.Lock()
	c := f.lookup(containerName)
	if c == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
		return
	}
	id := fmt.Sprintf("eid-%d", f.nextEID)
	f.nextEID++
	raw := ExecConfig{
		AttachStdout: body.AttachStdout,
		AttachStderr: body.AttachStderr,
		AttachStdin:  body.AttachStdin,
		Tty:          body.Tty,
		Env:          body.Env,
		WorkingDir:   body.WorkingDir,
		Cmd:          body.Cmd,
		User:         body.User,
	}
	ex := &fakeExec{
		id:        id,
		container: c,
		cfg:       unwrapCleanExec(raw),
		raw:       raw,
		running:   true,
	}
	f.execs[id] = ex
	f.rawExecs = append(f.rawExecs, raw)
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
}

// userEnvExec reports whether cmd is one of the execs that end in a command of
// the bot's and so get its env and PATH: RunBash and monitors (botShellCmd),
// ServePodTerminal's tty shell, and the launch of a service. Each still names
// its own first program by an absolute path.
func userEnvExec(cmd []string, tty bool) bool {
	switch {
	case len(cmd) == 5 && slices.Equal(cmd[:4], []string{"/bin/sh", "-c", botShellLauncher, "sh"}):
		return strings.Contains(cmd[4], `eval "$RATCHET_CMD"`)
	case len(cmd) == 3 && cmd[0] == "/bin/sh" && cmd[1] == "-c":
		return tty && strings.HasPrefix(cmd[2], sshAgentScript)
	case len(cmd) > 2 && cmd[0] == "/usr/bin/env" && cmd[1] == "timeout":
		return slices.Equal(cmd[5:], []string{"bash", "--noprofile", "--norc", "-p", "-c", svcLaunchScript})
	}
	return false
}

// badServerExec returns why the fake refuses an exec (backlog #118), or "".
// An exec must be one of userEnvExec's (the bot's own commands), bootstrap's stage C (the absolute /bin/sh starting the user's
// bootstrap.sh), a test's own /fake/ command, or start with
// /usr/bin/env -i and a fixed PATH (rootExecPath, or probePath for
// probeShellExec): cleanUserExec, cleanShellExec and friends. Anything else
// (a bare name, env without -i, a plain /bin/sh -c whose script finds its
// tools through the container's PATH) is refused, as is a cleanUserExec
// python3 without -I.
func badServerExec(cmd []string, tty bool) string {
	if len(cmd) == 0 {
		return "empty command"
	}
	if userEnvExec(cmd, tty) {
		return ""
	}
	if len(cmd) == 4 && cmd[0] == "/bin/sh" && cmd[1] == "-c" && cmd[2] == bootstrapScriptLauncher {
		return ""
	}
	if len(cmd) == 5 && cmd[0] == "/bin/sh" && cmd[1] == "-c" && cmd[2] == approvedBootstrapLauncher && strings.HasPrefix(cmd[4], bootInstallDir+"/") {
		return ""
	}
	if strings.HasPrefix(cmd[0], "/fake/") {
		return ""
	}
	if !strings.HasPrefix(cmd[0], "/") {
		return "server exec with a PATH-resolved command"
	}
	if len(cmd) < 4 || cmd[0] != "/usr/bin/env" || cmd[1] != "-i" || (cmd[2] != rootExecPath && cmd[2] != probePath) {
		return "server exec without /usr/bin/env -i and a fixed PATH"
	}
	i := 2
	for i < len(cmd) && strings.Contains(cmd[i], "=") {
		i++
	}
	if i < len(cmd) && cmd[i] == "python3" && (i+1 >= len(cmd) || cmd[i+1] != "-I") {
		return "python3 without -I"
	}
	return ""
}

// unwrapCleanExec returns cfg with a cleanUserExec command unwrapped (see
// fakeExec.cfg; a python3 call's -I is dropped too); other execs
// (cleanShellExec's /bin/sh, rootShellExec) are returned as they are.
// A botShellCmd is unwrapped to `bash -c script`.
func unwrapCleanExec(cfg ExecConfig) ExecConfig {
	if len(cfg.Cmd) == 5 && cfg.Cmd[2] == botShellLauncher {
		cfg.Cmd = []string{"bash", "-c", cfg.Cmd[4]}
		return cfg
	}
	if len(cfg.Cmd) < 3 || cfg.Cmd[0] != "/usr/bin/env" || cfg.Cmd[1] != "-i" {
		return cfg
	}
	i := 2
	for i < len(cfg.Cmd) && strings.Contains(cfg.Cmd[i], "=") {
		i++
	}
	if i >= len(cfg.Cmd) || strings.Contains(cfg.Cmd[i], "/") {
		return cfg
	}
	out := cfg
	out.Env = append(append([]string(nil), cfg.Env...), cfg.Cmd[2:i]...)
	out.Cmd = append([]string(nil), cfg.Cmd[i:]...)
	if len(out.Cmd) > 1 && out.Cmd[0] == "python3" && out.Cmd[1] == "-I" {
		out.Cmd = append(out.Cmd[:1:1], out.Cmd[2:]...)
	}
	return out
}

func (f *fakeDocker) handleExec(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) == 3 && segs[2] == "start" && r.Method == http.MethodPost {
		f.handleExecStart(w, r, segs[1])
		return
	}
	if len(segs) == 3 && segs[2] == "json" && r.Method == http.MethodGet {
		f.handleExecInspect(w, r, segs[1])
		return
	}
	http.NotFound(w, r)
}

func (f *fakeDocker) handleExecStart(w http.ResponseWriter, r *http.Request, id string) {
	var cfg struct {
		Detach bool `json:"Detach"`
		Tty    bool `json:"Tty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&cfg)

	f.mu.Lock()
	ex, ok := f.execs[id]
	if !ok {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"exec not found"}`)
		return
	}
	c := ex.container
	f.mu.Unlock()

	if cfg.Detach {
		f.startDetached(ex, c)
		w.WriteHeader(http.StatusOK)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	_, _ = bufrw.WriteString("HTTP/1.1 101 UPGRADED\r\n")
	_, _ = bufrw.WriteString("Content-Type: application/vnd.docker.raw-stream\r\n")
	_, _ = bufrw.WriteString("Connection: Upgrade\r\n")
	_, _ = bufrw.WriteString("Upgrade: tcp\r\n\r\n")
	_ = bufrw.Flush()

	f.mu.Lock()
	streamHandler := f.streamHandler
	f.mu.Unlock()
	if streamHandler != nil && streamHandler(ex.cfg, bufrw, &fakeStdoutFramer{w: bufrw}) {
		f.mu.Lock()
		ex.running = false
		f.mu.Unlock()
		return
	}

	var stdin []byte
	if ex.cfg.AttachStdin {
		stdin, _ = io.ReadAll(bufrw)
	}

	stdout, stderr, code := f.run(ex.cfg.Cmd, ex.cfg.Env, stdin, c)
	if len(ex.cfg.Cmd) > 0 && ex.cfg.Cmd[0] == "python3" && f.pythonHandler != nil {
		stdout, stderr, code = f.pythonHandler(ex.cfg, stdin)
	}
	if len(ex.cfg.Cmd) >= 3 && (ex.cfg.Cmd[0] == "sh" || ex.cfg.Tty || isProcFileExec(ex.cfg, "") || isUserFileExec(ex.cfg, "") || ownershipFixupExec(ex.cfg)) && f.shHandler != nil {
		if so, se, c, ok := f.shHandler(ex.cfg); ok {
			stdout, stderr, code = so, se, c
		}
	}

	f.mu.Lock()
	ex.running = false
	ex.exitCode = code
	f.mu.Unlock()

	writeStreamFrame(bufrw, 1, []byte(stdout))
	writeStreamFrame(bufrw, 2, []byte(stderr))
	_ = bufrw.Flush()
}

func (f *fakeDocker) handleExecInspect(w http.ResponseWriter, _ *http.Request, id string) {
	f.mu.Lock()
	ex, ok := f.execs[id]
	hook := f.execInspectHook
	if !ok {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"exec not found"}`)
		return
	}
	running, code, pid := ex.running, ex.exitCode, 0
	if running {
		pid = ex.pid
	}
	f.mu.Unlock()
	if hook != nil {
		if status, body := hook(ex); status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"ID":%q,"Running":%v,"ExitCode":%d,"Pid":%d}`, id, running, code, pid)
}

func (f *fakeDocker) startDetached(ex *fakeExec, c *fakeContainer) {
	cmd := envGet(ex.cfg.Env, "RATCHET_CMD")
	logPath := envGet(ex.cfg.Env, "RATCHET_LOG")
	pidPath := envGet(ex.cfg.Env, "RATCHET_PID")
	exitPath := envGet(ex.cfg.Env, "RATCHET_EXIT")

	f.mu.Lock()
	pid := f.nextPID
	f.nextPID++
	p := &fakeProc{pid: pid, cmd: cmd, running: true}
	c.procs = append(c.procs, p)
	if pidPath != "" {
		f.fs[pidPath] = strconv.Itoa(pid)
	}
	f.mu.Unlock()

	if cmd == "" || logPath == "" {
		return
	}

	go func() {
		output, code, dur := f.commandFor(c.name, cmd)
		if dur > 0 {
			time.Sleep(dur)
		}
		f.mu.Lock()
		f.fs[logPath] = output
		if exitPath != "" {
			f.fs[exitPath] = strconv.Itoa(code)
		}
		p.running = false
		p.exitCode = code
		f.mu.Unlock()
	}()
}

func (f *fakeDocker) commandFor(containerName, cmd string) (string, int, time.Duration) {
	if f.commandHandler != nil {
		slug := strings.TrimPrefix(containerName, "ratchet-pod-")
		return f.commandHandler(slug, cmd)
	}
	return defaultCommand(cmd)
}

func defaultCommand(cmd string) (string, int, time.Duration) {
	t := strings.TrimSpace(cmd)
	switch {
	case t == "":
		return "", 0, 0
	case strings.HasPrefix(t, "exit "):
		n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(t, "exit ")))
		return "", n, 0
	case strings.HasPrefix(t, "sleep "):
		n, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(t, "sleep ")), 64)
		return "", 0, time.Duration(n * float64(time.Second))
	case strings.HasPrefix(t, "echo "):
		return strings.TrimPrefix(t, "echo "), 0, 0
	default:
		return t, 0, 0
	}
}

func (f *fakeDocker) run(cmd []string, env []string, stdin []byte, c *fakeContainer) (stdout, stderr string, exitCode int) {
	if len(cmd) == 0 {
		return "", "", 0
	}
	switch cmd[0] {
	case "/usr/bin/env":
		// rootShellExec: /usr/bin/env -i NAME=VALUE... PROGRAM ARGS...
		rest := cmd[1:]
		if len(rest) > 0 && rest[0] == "-i" {
			rest = rest[1:]
		}
		for len(rest) > 0 && strings.Contains(rest[0], "=") {
			rest = rest[1:]
		}
		f.mu.Lock()
		skip := f.rootExecSkip
		f.mu.Unlock()
		if skip {
			return "\tlinux-vdso.so.1 (0x0000)\n", "", 0
		}
		so, se, code := f.run(rest, nil, stdin, c)
		// The EXIT trap rootShellExec puts before the script.
		if code == 0 && len(rest) >= 3 {
			if sent := fakeRootSentinelRe.FindString(rest[2]); sent != "" {
				so += sent + "\n"
			}
		}
		return so, se, code
	case "cat":
		return f.runCat(cmd)
	case "tail":
		return f.runTail(cmd)
	case "mkdir":
		f.mu.Lock()
		for _, a := range cmd[1:] {
			if a == "-p" {
				continue
			}
			f.dirs[a] = true
		}
		f.mu.Unlock()
		return "", "", 0
	case "mv":
		if len(cmd) >= 4 && cmd[1] == "-f" {
			f.mu.Lock()
			f.fs[cmd[3]] = f.fs[cmd[2]]
			delete(f.fs, cmd[2])
			f.mu.Unlock()
		} else if len(cmd) >= 3 {
			f.mu.Lock()
			f.fs[cmd[2]] = f.fs[cmd[1]]
			delete(f.fs, cmd[1])
			f.mu.Unlock()
		}
		return "", "", 0
	case "find":
		return f.runFind(cmd)
	case "du":
		f.mu.Lock()
		f.duRuns = append(f.duRuns, c)
		h := f.duHandler
		f.mu.Unlock()
		if h != nil {
			return h(c, cmd)
		}
		return "4\t" + cmd[len(cmd)-1] + "\n", "", 0
	case cryptmountPath:
		return f.runCryptmount(cmd, env, stdin, c)
	case "python3":
		// ListWorkspaceDir's listing script; the fake reports an empty directory.
		return "[]", "", 0
	case "bash":
		if len(cmd) >= 3 && cmd[1] == "-c" {
			return f.runBash(cmd[2])
		}
		return "", "bash: bad invocation", 127
	case "sh", "/bin/sh":
		if len(cmd) >= 3 && cmd[1] == "-c" {
			return f.runSh(cmd, stdin, c)
		}
		return "", "sh: bad invocation", 127
	default:
		return "", fmt.Sprintf("%s: command not found", cmd[0]), 127
	}
}

func (f *fakeDocker) runCat(cmd []string) (string, string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, errb strings.Builder
	code := 0
	for _, p := range cmd[1:] {
		if content, ok := f.fs[p]; ok {
			out.WriteString(content)
		} else {
			code = 1
			fmt.Fprintf(&errb, "cat: %s: No such file or directory\n", p)
		}
	}
	return out.String(), errb.String(), code
}

func (f *fakeDocker) runTail(cmd []string) (string, string, int) {
	if len(cmd) < 4 || cmd[1] != "-n" {
		return "", "tail: bad args", 1
	}
	n, _ := strconv.Atoi(cmd[2])
	path := cmd[3]
	f.mu.Lock()
	content, ok := f.fs[path]
	f.mu.Unlock()
	if !ok {
		return "", "tail: " + path + ": No such file or directory", 1
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if n <= 0 {
		n = 100
	}
	if n > len(lines) {
		n = len(lines)
	}
	return strings.Join(lines[len(lines)-n:], "\n"), "", 0
}

func (f *fakeDocker) runFind(cmd []string) (string, string, int) {
	var roots []string
	for _, a := range cmd[1:] {
		if a == "-name" {
			break
		}
		roots = append(roots, a)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var matches []string
	for p := range f.fs {
		if !strings.HasSuffix(p, "/SKILL.md") {
			continue
		}
		for _, root := range roots {
			if p == root || strings.HasPrefix(p, root+"/") {
				matches = append(matches, p)
				break
			}
		}
	}
	sort.Strings(matches)
	return strings.Join(matches, "\n"), "", 0
}

func (f *fakeDocker) runBash(script string) (string, string, int) {
	if strings.Contains(script, "bootstrap.sh") {
		return f.runBootstrap()
	}
	return "", "", 0
}

// bootstrapSetupExec returns the script of bootstrap's stage B exec
// (a userShellExec), if ex is one.
func bootstrapSetupExec(ex ExecConfig) (string, bool) {
	if len(ex.Cmd) < 3 || ex.Cmd[0] != "/usr/bin/env" || ex.Cmd[1] != "-i" {
		return "", false
	}
	script := ex.Cmd[len(ex.Cmd)-1]
	return script, strings.Contains(script, "# ratchet-bootstrap-setup")
}

// runBootstrap runs both of bootstrap's stages (the old single bash exec).
func (f *fakeDocker) runBootstrap() (string, string, int) {
	f.runBootstrapSetup()
	return f.runBootstrapScript()
}

// runBootstrapSetup is bootstrap's stage B: the workspace skeleton.
func (f *fakeDocker) runBootstrapSetup() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range []string{
		"/workspace/home/.ssh",
		"/workspace/home/.docker/contexts",
		"/workspace/home/.config",
		"/workspace/home/.local/bin",
		"/workspace/home/.local/share/d.rymcg.tech/env",
		"/workspace/projects",
		"/workspace/skills",
		"/workspace/bots",
		"/workspace/etc",
		"/workspace/.ratchet",
		"/workspace/.ratchet/procs",
	} {
		f.dirs[d] = true
	}
}

// runBootstrapScript is bootstrap's stage C: the user's bootstrap.sh.
func (f *fakeDocker) runBootstrapScript() (string, string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.executable["/workspace/etc/bootstrap.sh"] {
		for name := range f.containers {
			if strings.HasPrefix(name, "ratchet-pod-") {
				f.bootstrapRan[strings.TrimPrefix(name, "ratchet-pod-")] = true
			}
		}
		f.bootstrapRuns++
		if f.bootstrapHook != nil {
			f.bootstrapHook()
		}
		if f.bootstrapExit != 0 {
			return "", "bootstrap.sh: failing on purpose", f.bootstrapExit
		}
		return f.fs["/workspace/etc/bootstrap.sh"], "", 0
	}
	return "", "", 0
}

// runBootstrapFingerprint answers bootstrapFingerprintScript from the fake
// fs: bootstrap.sh's length and a hash of its content, or "none".
func (f *fakeDocker) runBootstrapFingerprint() (string, string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.fs["/workspace/etc/bootstrap.sh"]
	if !ok {
		return "none\n", "", 0
	}
	h := fnv.New64a()
	_, _ = io.WriteString(h, body)
	return fmt.Sprintf("%d %x %v\n", len(body), h.Sum64(), f.executable["/workspace/etc/bootstrap.sh"]), "", 0
}

var killNegPIDRe = regexp.MustCompile(`-[0-9]+`)

var fakeRootSentinelRe = regexp.MustCompile(rootSentinelPrefix + `[0-9a-f]+`)

func (f *fakeDocker) runSh(cmd []string, stdin []byte, c *fakeContainer) (string, string, int) {
	script := cmd[2]
	if strings.Contains(script, "# ratchet-bootstrap-setup") {
		f.runBootstrapSetup()
		if strings.Contains(script, ownershipMarkerScript) {
			f.mu.Lock()
			f.fs[ownershipMarker] = "1000:1000\n"
			f.mu.Unlock()
		}
		return "", "", 0
	}
	if strings.Contains(script, "# ratchet-bootstrap-script") {
		return f.runBootstrapScript()
	}
	if strings.Contains(script, "# ratchet-bootstrap-fingerprint") {
		return f.runBootstrapFingerprint()
	}
	if strings.Contains(script, "# ratchet-bootstrap-read") && len(cmd) >= 5 {
		return f.runBootstrapRead(cmd[4])
	}
	if strings.Contains(script, "# ratchet-bootstrap-install") && len(cmd) >= 5 {
		return f.runBootstrapInstall(cmd[4], stdin)
	}
	if strings.Contains(script, "# ratchet-bootstrap-approved") && len(cmd) >= 5 {
		return f.runBootstrapApproved(cmd[4])
	}
	if strings.Contains(script, "# ratchet-procfile") && len(cmd) >= 7 {
		return f.runProcFile(cmd[4], cmd[5], cmd[6])
	}
	if strings.Contains(script, "# ratchet-userfile") && len(cmd) >= 8 {
		return f.runUserFile(cmd[4], cmd[5], cmd[6], cmd[7])
	}
	if strings.Contains(script, "# ratchet-skill-find") && len(cmd) >= 7 {
		out, se, code := f.runFind([]string{"find", cmd[4], cmd[5], "-name", "SKILL.md"})
		if n, _ := strconv.Atoi(cmd[6]); n > 0 {
			if lines := strings.Split(out, "\n"); len(lines) > n {
				out = strings.Join(lines[:n], "\n")
			}
		}
		if out != "" {
			out += "\n"
		}
		return out, se, code
	}
	if strings.Contains(script, cryptmountScript) {
		// cryptmountInHelper: sh -c '...cryptmount "$@"' sh ARGS...
		args := []string{cryptmountPath}
		if len(cmd) > 4 {
			args = append(args, cmd[4:]...)
		}
		return f.runCryptmount(args, nil, stdin, c)
	}
	if strings.Contains(script, "nft -f -") {
		f.mu.Lock()
		missing := f.nftMissing
		failErr, lost, hold := f.nftFailErr, f.nftLost, f.nftHold
		if !missing && failErr == "" && c != nil && hold == nil {
			failErr = c.loadNft(string(stdin))
		}
		f.mu.Unlock()
		if hold != nil {
			hold(func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				_ = c.loadNft(string(stdin))
			})
			return "", "no answer\n", 1
		}
		if missing {
			return nftRefused + "\n", "nftables (nft) not found in sandbox image; rebuild ratchet-sandbox:latest with just sandbox-image\n", 127
		}
		if failErr != "" {
			return nftRefused + "\n", failErr + "\n", 1
		}
		if lost {
			return "", "no answer\n", 1
		}
		if len(bytes.TrimSpace(stdin)) == 0 {
			return nftRefused + "\n", "nft: empty ruleset\n", 1
		}
		return "", "", 0
	}
	if strings.Contains(script, "# ratchet-cdp-ensure") {
		return "", "", 127
	}
	if strings.Contains(script, "# ratchet-cdp-stop") {
		return "", "", 0
	}
	if strings.Contains(script, "chown -hR --from=0:0") {
		// Stage A hardened root ownership fixup (unencrypted Pods).
		f.mu.Lock()
		f.dirs["/workspace"] = true
		f.mu.Unlock()
		return "", "", 0
	}
	if strings.Contains(script, "ratchet-pod-binaries-scan") {
		f.mu.Lock()
		out := f.podBinariesOutput
		f.mu.Unlock()
		if out == "" {
			out = `{"path_dirs":[],"binaries":[],"mise_tools":[]}`
		}
		return out, "", 0
	}
	if strings.Contains(script, "has-session -t main") && strings.Contains(script, "ratchet-webterm.sock") {
		f.mu.Lock()
		active := c != nil && c.tmuxActive
		f.mu.Unlock()
		if active {
			return "", "", 0
		}
		return "", "", 1
	}
	if strings.Contains(script, "list-panes -a -F") && strings.Contains(script, "kill-server") {
		f.mu.Lock()
		killed := 0
		if c != nil {
			for _, p := range c.procs {
				if strings.Contains(p.cmd, "tmux") {
					p.running = false
					p.exitCode = 143
					killed++
				}
			}
			c.tmuxActive = false
		}
		f.mu.Unlock()
		return strconv.Itoa(killed), "", 0
	}
	if strings.Contains(script, "# ratchet-import-stage") {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(stdin) == 0 {
			return "", "uploaded archive is empty\n", 47
		}
		if bytes.Equal(stdin, []byte("CORRUPT")) {
			return "", "7z archive extraction failed (exit 2)\n", 46
		}
		if f.sevenzMissing {
			return "", "7zip not installed\n", 45
		}
		f.staged = append([]byte(nil), stdin...)
		if f.importManifest == "" {
			return "none\n", "", 0
		}
		return f.importManifest, "", 0
	}
	if strings.Contains(script, "# ratchet-import-extract") {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fs["/workspace/restored.txt"] = string(f.staged)
		if f.importBoot != "" {
			f.fs["/workspace/etc/bootstrap.sh"], f.executable["/workspace/etc/bootstrap.sh"] = f.importBoot, true
		}
		if bytes.Equal(f.staged, []byte("CUT OFF")) {
			return "", "7z archive extraction failed (exit 2)\n", 46
		}
		return "", "", 0
	}
	if strings.Contains(script, ".ratchet-tmp-$$") && !strings.Contains(script, "# ratchet-atomic-write") {
		if len(cmd) < 5 {
			return "", "sh: bad args", 1
		}
		dst := cmd[4]
		f.mu.Lock()
		if f.dirs[dst] {
			f.mu.Unlock()
			return "", "destination is an existing directory\n", 48
		}
		f.fs[dst] = string(stdin)
		f.mu.Unlock()
		return "", "", 0
	}
	if strings.Contains(script, "# ratchet-export") {
		f.mu.Lock()
		f.exportArgs, f.exportStdin = append([]string(nil), cmd[4:]...), string(stdin)
		missing := f.sevenzMissing
		out := append([]byte(nil), f.sevenzOutput...)
		f.mu.Unlock()
		if missing {
			return "", "7zip (7zz/7z) is not installed in this Pod container", 45
		}
		return string(out), "", 0
	}
	if strings.Contains(script, "gocryptfs -q") {
		key := strings.TrimSpace(string(stdin))
		if key == "" {
			return "", "empty volume encryption key", 1
		}
		f.mu.Lock()
		if f.gocryptfsNoMount {
			f.mu.Unlock()
			return "", "", 0
		}
		c.gocryptfsMounted = true
		c.gocryptfsStdin = key
		pid := f.nextPID
		f.nextPID++
		c.procs = append(c.procs, &fakeProc{
			pid:     pid,
			cmd:     "gocryptfs -q -allow_other -force_owner 1000:1000 -noprealloc -passfile /dev/stdin /var/lib/ratchet-cipher /workspace",
			running: true,
		})
		f.mu.Unlock()
		return "", "", 0
	}
	if strings.Contains(script, "fuse\\.gocryptfs") {
		f.mu.Lock()
		mounted := c != nil && c.gocryptfsMounted
		f.mu.Unlock()
		if mounted {
			return "", "", 0
		}
		return "", "", 1
	}
	if strings.Contains(script, "ratchet-secret-inspect") {
		return f.runSecretInspect(cmd)
	}
	if strings.Contains(script, "ratchet-secret-write") {
		return f.runSecretWrite(cmd, stdin)
	}
	if strings.Contains(script, "# ratchet-atomic-write") {
		// writeFileAtomic: sh -c SCRIPT sh PATH SIZE NONCE LINKS; a short stdin
		// leaves the file as it was.
		if len(cmd) < 7 {
			return "", "sh: bad args", 1
		}
		if len(cmd) > 7 && cmd[7] == pathCheck {
			return "", "", 0
		}
		n, _ := strconv.Atoi(cmd[5])
		if len(stdin) != n {
			return "", fmt.Sprintf("short write to %s: %d of %d bytes\n", cmd[4], len(stdin), n), 1
		}
		f.mu.Lock()
		f.dirs[filepath.Dir(cmd[4])] = true
		f.fs[cmd[4]] = string(stdin)
		f.mu.Unlock()
		return "", "", 0
	}
	if strings.Contains(script, "cat >") {
		if len(cmd) >= 5 {
			f.mu.Lock()
			f.fs[cmd[4]] = string(stdin)
			f.mu.Unlock()
			return "", "", 0
		}
		return "", "sh: bad args", 1
	}
	if strings.Contains(script, "head -c") {
		// `test -f "$1" && head -c "$2" "$1"` (argv: sh -c script sh path n)
		if len(cmd) < 6 {
			return "", "sh: bad args", 1
		}
		path := cmd[4]
		n, _ := strconv.Atoi(cmd[5])
		f.mu.Lock()
		content, ok := f.fs[path]
		f.mu.Unlock()
		if !ok {
			return "", "", 1
		}
		if n > 0 && len(content) > n {
			content = content[:n]
		}
		return content, "", 0
	}
	if strings.Contains(script, "kill") {
		if m := killNegPIDRe.FindString(script); m != "" {
			pid, _ := strconv.Atoi(strings.TrimPrefix(m, "-"))
			f.mu.Lock()
			for _, p := range c.procs {
				if p.pid == pid {
					p.running = false
					p.exitCode = 143
				}
			}
			f.mu.Unlock()
		}
		return "", "", 0
	}
	return "", "", 0
}

// runSecretInspect emulates inspectSecretTargetScript against the fake FS
// (which has no symlinks or special files): the ancestor walk starts at dst's
// parent, an existing file among the ancestors is exit 44, an existing file at
// dst is FILE, a directory at dst is DIR.
func (f *fakeDocker) runSecretInspect(cmd []string) (string, string, int) {
	if len(cmd) < 5 {
		return "", "sh: bad args", 1
	}
	dst := cmd[4]
	f.mu.Lock()
	defer f.mu.Unlock()

	inWS := func(p string) bool { return p == "/workspace" || strings.HasPrefix(p, "/workspace/") }
	reserved := func(p string) bool {
		return p == "/workspace/.ratchet" || strings.HasPrefix(p, "/workspace/.ratchet/")
	}
	isDir := func(p string) bool { return p == "/" || p == "/workspace" || f.dirs[p] }
	exists := func(p string) bool {
		_, fe := f.fs[p]
		return fe || isDir(p)
	}

	anc := filepath.Dir(dst)
	for !exists(anc) {
		anc = filepath.Dir(anc)
	}
	if !isDir(anc) {
		return "", "ERR:parent component " + anc + " is an existing non-directory", 44
	}
	if !inWS(anc) {
		return "", "path escapes /workspace", 43
	}
	if !exists(dst) {
		if !inWS(dst) || dst == "/workspace" || reserved(dst) {
			return "", "path escapes /workspace", 43
		}
		return "MISSING|1|0\n", "", 0
	}
	if isDir(dst) {
		return "DIR|0|0\n", "", 0
	}
	if dir := filepath.Dir(dst); reserved(dir) || !inWS(dir) {
		return "", "path escapes /workspace", 43
	}
	return fmt.Sprintf("FILE|1|%d\n", len(f.fs[dst])), "", 0
}

// runSecretWrite emulates writeSecretFileScript: mkdir -p parent, then write
// stdin to dst with mode 0600 (refusing directories).
func (f *fakeDocker) runSecretWrite(cmd []string, stdin []byte) (string, string, int) {
	if len(cmd) < 5 {
		return "", "sh: bad args", 1
	}
	dst := cmd[4]
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := filepath.Dir(dst)
	if dir != "/workspace" && !strings.HasPrefix(dir, "/workspace/") {
		return "", "path escapes /workspace", 43
	}
	if dir == "/workspace/.ratchet" || strings.HasPrefix(dir, "/workspace/.ratchet/") {
		return "", "reserved .ratchet path", 43
	}
	if _, isDir := f.dirs[dst]; isDir {
		return "", "destination is an existing directory", 48
	}
	f.dirs[dir] = true
	f.fs[dst] = string(stdin)
	f.modes[dst] = "0600"
	return "", "", 0
}

func envGet(env []string, key string) string {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return strings.TrimPrefix(e, prefix)
		}
	}
	return ""
}

func writeStreamFrame(w io.Writer, streamType byte, data []byte) {
	if len(data) == 0 {
		return
	}
	hdr := make([]byte, 8)
	hdr[0] = streamType
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(data)))
	_, _ = w.Write(hdr)
	_, _ = w.Write(data)
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// serveEngine serves h like an engine, on a unix socket, and returns its DockerHost. Each exec
// is a connection of its own. Over TCP the many of these tests fill the machine's table of
// connections (nf_conntrack), which keeps closed ones for minutes: then the kernel drops new
// ones, also those of other programs, and a test that waits for one seems to hang.
func serveEngine(t *testing.T, h http.Handler) (host string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "e") // t.TempDir's can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(func() { srv.Close(); _ = os.RemoveAll(dir) })
	return "unix://" + sock
}

func newTestManager(t *testing.T, image string, mod func(*config.Config)) (*SandboxManager, *fakeDocker) {
	t.Helper()
	f := newFakeDocker()
	host := serveEngine(t, f)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, b := range f.badExecs {
			t.Errorf("fake docker refused: %s", b)
		}
	})
	if image == "" {
		image = "ratchet-sandbox:latest"
	}
	f.mu.Lock()
	f.images[image] = true
	f.mu.Unlock()

	cfg := config.Config{
		DockerHost:       host,
		SandboxImage:     image,
		DefaultIdleReapS: 120,
		ReaperIntervalS:  30,
	}
	if mod != nil {
		mod(&cfg)
	}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m, f
}

func testPod(slug string) model.Pod {
	return model.Pod{ID: "pod-" + slug, Slug: slug}
}

func containsEnv(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

// snapshotExecs returns a copy of every exec the fake Docker has been asked to
// create, so tests can assert on the User (and Cmd) each ran with.
func snapshotExecs(f *fakeDocker) []ExecConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ExecConfig, 0, len(f.execs))
	for _, ex := range f.execs {
		out = append(out, ex.cfg)
	}
	return out
}

// rootExecScript returns the script of a root exec made by rootShellExec, or
// "" when ex is not one.
func rootExecScript(ex ExecConfig) string {
	want := rootShellExec("")
	if ex.User != sandboxRootUserSpec || len(ex.Cmd) < len(want.Cmd) {
		return ""
	}
	for i := 0; i < len(want.Cmd)-1; i++ {
		if ex.Cmd[i] != want.Cmd[i] {
			return ""
		}
	}
	return ex.Cmd[len(want.Cmd)-1]
}

// ownershipFixupExec reports whether an exec is the hardened root ownership fixup,
// with nothing added to the script that TestOwnershipScriptOnlyChangesOwners reads.
func ownershipFixupExec(ex ExecConfig) bool {
	return slices.Equal(withoutSentinel(ex), withoutSentinel(rootShellExec(ownershipScript)))
}

// withoutSentinel is ex's command with the mark that each exec has of its own cut out.
func withoutSentinel(ex ExecConfig) []string {
	cmd := slices.Clone(ex.Cmd)
	for i := range cmd {
		cmd[i] = fakeRootSentinelRe.ReplaceAllString(cmd[i], "")
	}
	return cmd
}

// firewallNftExec reports whether an exec is the sidecar firewall nftables load.
func firewallNftExec(ex ExecConfig) bool {
	return strings.Contains(rootExecScript(ex), "nft -f -")
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestDemuxStream(t *testing.T) {
	var buf bytes.Buffer
	frame := func(streamType byte, data []byte) {
		hdr := make([]byte, 8)
		hdr[0] = streamType
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(data)))
		buf.Write(hdr)
		buf.Write(data)
	}
	frame(1, []byte("hello"))
	frame(2, []byte("oops"))
	frame(1, []byte(" world"))
	frame(0, []byte("ignored"))

	var stdout, stderr bytes.Buffer
	if err := demuxStream(&buf, &stdout, &stderr); err != nil {
		t.Fatalf("demux: %v", err)
	}
	if stdout.String() != "hello world" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "hello world")
	}
	if stderr.String() != "oops" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "oops")
	}
}

func TestNewDockerClientHosts(t *testing.T) {
	for _, h := range []string{
		"unix:///var/run/docker.sock",
		"tcp://127.0.0.1:2375",
		"http://127.0.0.1:2375",
		"https://example.com:2376",
		"ssh://user@host",
		"ssh://host:2222",
		"ssh://user@host:2222",
	} {
		c, err := NewDockerClient(h)
		if err != nil {
			t.Errorf("%s: %v", h, err)
			continue
		}
		if c == nil {
			t.Errorf("%s: nil client", h)
		}
	}
	if _, err := NewDockerClient("bogus://x"); err == nil {
		t.Error("expected error for bogus scheme")
	}
}

func TestEnsurePodResourcesBoots(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	pod.Env = map[string]string{"Z": "z", "A": "a"}

	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/bash\necho boot\n"
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.mu.Unlock()

	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.volumes["ratchet-ws-infra"] {
		t.Error("volume not created")
	}
	if _, ok := f.networks["ratchet-net-infra"]; !ok {
		t.Error("network not created")
	}
	if f.networks["ratchet-net-infra"]["ratchet.pod"] != "infra" {
		t.Error("network label missing")
	}
	fw := f.containers["ratchet-fw-infra"]
	if fw == nil || !fw.running {
		t.Fatal("firewall sidecar container not created/started")
	}
	if fw.networkMode != "ratchet-net-infra" {
		t.Errorf("fw network mode = %q, want ratchet-net-infra", fw.networkMode)
	}
	c := f.containers["ratchet-pod-infra"]
	if c == nil {
		t.Fatal("container not created")
	}
	if !c.running {
		t.Error("container not started")
	}
	if c.image != "ratchet-sandbox:latest" {
		t.Errorf("image = %q", c.image)
	}
	if !c.init {
		t.Error("HostConfig.Init not set")
	}
	if c.networkMode != "container:"+fw.id {
		t.Errorf("network mode = %q, want container:%s", c.networkMode, fw.id)
	}
	if c.workingDir != "/workspace" {
		t.Errorf("working dir = %q", c.workingDir)
	}
	if len(c.binds) != 1 || c.binds[0] != "ratchet-ws-infra:/workspace" {
		t.Errorf("binds = %v", c.binds)
	}
	if !containsEnv(c.env, "HOME=/workspace/home") {
		t.Error("HOME env missing")
	}
	if !containsEnv(c.env, "USER=ratchet") {
		t.Error("USER env missing")
	}
	if !containsEnv(c.env, "LOGNAME=ratchet") {
		t.Error("LOGNAME env missing")
	}
	if !containsEnv(c.env, "MISE_DATA_DIR=/workspace/home/.local/share/mise") {
		t.Error("MISE_DATA_DIR env missing")
	}
	if !containsEnv(c.env, "DRT_ENV_DIR=/workspace/home/.local/share/d.rymcg.tech/env") {
		t.Error("DRT_ENV_DIR env missing")
	}
	if !containsEnv(c.env, rootExecPath) {
		t.Error("the container's PATH is not the system's")
	}
	if len(c.env) >= 2 && (c.env[len(c.env)-2] != "A=a" || c.env[len(c.env)-1] != "Z=z") {
		t.Errorf("pod env not sorted/appended: %v", c.env)
	}
	if !f.bootstrapRan["infra"] {
		t.Error("bootstrap.sh not run")
	}
	if !f.dirs["/workspace/home/.ssh"] || !f.dirs["/workspace/home/.local/share/d.rymcg.tech/env"] || !f.dirs["/workspace/.ratchet/procs"] {
		t.Error("workspace directories not initialized")
	}
}

func TestEnsurePodResourcesGlobalSkillsBind(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) {
		cfg.GlobalSkillsHostPath = "/data/skills"
	})
	pod := testPod("infra")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers["ratchet-pod-infra"]
	if c == nil {
		t.Fatal("container not created")
	}
	if len(c.binds) != 2 || c.binds[1] != "/data/skills:/opt/ratchet/skills:ro" {
		t.Errorf("binds = %v", c.binds)
	}
}

func TestEnsurePodResourcesPullsImage(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	pod.SandboxImage = "custom:latest"
	pod.SandboxImageSetBy = "u-admin"
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.images["custom:latest"] {
		t.Error("image not pulled after 404 on create")
	}
	if c := f.containers["ratchet-pod-infra"]; c == nil || c.image != "custom:latest" {
		t.Errorf("container image = %v", c)
	}
}

func TestRunBashForeground(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		return "hello", 0, 0
	}
	pod := testPod("infra")
	res, err := m.RunBash(context.Background(), model.BashRequest{Pod: pod, Command: "echo hi", WaitSeconds: 5})
	if err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	if res.Backgrounded {
		t.Error("expected foreground result")
	}
	if res.Output != "hello" {
		t.Errorf("output = %q", res.Output)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit = %d", res.ExitCode)
	}
}

func TestRunBashTimeoutBackgrounds(t *testing.T) {
	f := newFakeDocker()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg := config.Config{DockerHost: srv.URL, SandboxImage: "ratchet-sandbox:latest", DefaultIdleReapS: 120, ReaperIntervalS: 30}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		return "", 0, 3 * time.Second
	}
	pod := testPod("infra")
	res, err := m.RunBash(context.Background(), model.BashRequest{Pod: pod, Command: "slow", WaitSeconds: 1})
	if err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	if !res.Backgrounded {
		t.Fatal("expected auto-backgrounded result")
	}
	if res.ProcID == "" || res.LogPath == "" {
		t.Errorf("missing proc metadata: %+v", res)
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	_, tracked := ps.jobs[res.ProcID]
	ps.mu.Unlock()
	if !tracked {
		t.Error("job not tracked after timeout")
	}
}

func TestRunBashForegroundDoesNotSerializeSamePod(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	const slowDur = 5 * time.Second
	started := make(chan struct{})
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		if strings.HasPrefix(cmd, "slow") {
			close(started)
			return "slow-output", 0, slowDur
		}
		return "fast-output", 0, 0
	}
	pod := testPod("infra")

	type result struct {
		res model.BashResult
		err error
	}
	slowDone := make(chan result, 1)
	go func() {
		res, err := m.RunBash(context.Background(), model.BashRequest{
			Pod: pod, Command: "slow", WaitSeconds: 8,
		})
		slowDone <- result{res, err}
	}()

	// Wait until the slow command's detached wrapper has been launched (and the
	// foreground RunBash has released ps.mu and entered its polling loop).
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow command never started")
	}

	// A second same-pod RunBash must acquire ps.mu and complete immediately,
	// without waiting for the slow command to exit or time out.
	fastStart := time.Now()
	res, err := m.RunBash(context.Background(), model.BashRequest{
		Pod: pod, Command: "fast", WaitSeconds: 5,
	})
	fastElapsed := time.Since(fastStart)
	if err != nil {
		t.Fatalf("fast RunBash: %v", err)
	}
	if res.Backgrounded {
		t.Fatalf("fast RunBash unexpectedly backgrounded: %+v", res)
	}
	if res.Output != "fast-output" {
		t.Errorf("fast output = %q", res.Output)
	}
	if fastElapsed >= 2*time.Second {
		t.Fatalf("fast RunBash took %v; it should complete while the slow command is still running (ps.mu still held?)", fastElapsed)
	}

	// The slow command should still be running now; wait for it to finish
	// (foreground result once its exit receipt appears).
	select {
	case slow := <-slowDone:
		if slow.err != nil {
			t.Fatalf("slow RunBash: %v", slow.err)
		}
		if slow.res.Backgrounded {
			t.Fatalf("slow RunBash unexpectedly backgrounded: %+v", slow.res)
		}
		if slow.res.Output != "slow-output" {
			t.Errorf("slow output = %q", slow.res.Output)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("slow RunBash did not finish")
	}
}

func TestRunBashForegroundExitsCleanlyWhenContainerRemoved(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	started := make(chan struct{})
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		if strings.HasPrefix(cmd, "slow") {
			close(started)
			return "", 0, 5 * time.Second
		}
		return "", 0, 0
	}
	pod := testPod("infra")

	done := make(chan error, 1)
	go func() {
		_, err := m.RunBash(context.Background(), model.BashRequest{
			Pod: pod, Command: "slow", WaitSeconds: 10,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("command never started")
	}

	// Remove the container out from under the foreground polling loop.
	f.mu.Lock()
	for name, c := range f.containers {
		if name == "ratchet-pod-infra" {
			delete(f.containers, name)
			delete(f.byID, c.id)
		}
	}
	f.mu.Unlock()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error once the container disappears mid-poll")
		}
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("error = %v, want ErrNotFound", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunBash hung after the container was removed mid-poll")
	}
}

func TestReassignBotJobs(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("infra")
	ps := m.getPodState(podKey(pod))

	// Seed tracked background jobs for two bots.
	now := time.Now()
	ps.mu.Lock()
	ps.jobs["p1"] = &bgJob{ProcID: "p1", PodID: pod.ID, PodSlug: pod.Slug, BotID: "bot-A", Command: "a1", LogPath: "/workspace/.ratchet/procs/p1.log", StartedAt: now}
	ps.jobs["p2"] = &bgJob{ProcID: "p2", PodID: pod.ID, PodSlug: pod.Slug, BotID: "bot-A", Command: "a2", LogPath: "/workspace/.ratchet/procs/p2.log", StartedAt: now}
	ps.jobs["p3"] = &bgJob{ProcID: "p3", PodID: pod.ID, PodSlug: pod.Slug, BotID: "bot-B", Command: "b1", LogPath: "/workspace/.ratchet/procs/p3.log", StartedAt: now}
	ps.jobs["p4"] = &bgJob{ProcID: "p4", PodID: pod.ID, PodSlug: pod.Slug, BotID: "bot-A", Command: "a3", LogPath: "/workspace/.ratchet/procs/p4.log", StartedAt: now}
	ps.mu.Unlock()

	// Only the named ones, and none of another bot.
	if got := m.ReassignBotJobs(pod.ID, "bot-A", "bot-D", "p3", "p4"); !slices.Equal(got, []string{"p4"}) {
		t.Errorf("reassigned = %v, want p4 only", got)
	}
	m.ReassignBotJobs(pod.ID, "bot-D", "bot-A", "p4")

	reassigned := m.ReassignBotJobs(pod.ID, "bot-A", "bot-C")

	// Sorted proc IDs of only bot-A's jobs.
	want := []string{"p1", "p2", "p4"}
	if len(reassigned) != len(want) {
		t.Fatalf("reassigned = %v, want %v", reassigned, want)
	}
	for i := range want {
		if reassigned[i] != want[i] {
			t.Fatalf("reassigned = %v, want %v", reassigned, want)
		}
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.jobs["p1"].BotID != "bot-C" || ps.jobs["p2"].BotID != "bot-C" || ps.jobs["p4"].BotID != "bot-C" {
		t.Errorf("bot-A jobs not reassigned to bot-C")
	}
	if ps.jobs["p3"].BotID != "bot-B" {
		t.Errorf("other bot's job touched: BotID = %q", ps.jobs["p3"].BotID)
	}
}

func TestReassignBotJobsNotifiesNewBot(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")

	// Boot a real (fake) container so monitorPass's exit-receipt `cat` exec has
	// a live container to run against.
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	ps := m.getPodState(podKey(pod))
	now := time.Now()
	ps.mu.Lock()
	ps.jobs["p1"] = &bgJob{ProcID: "p1", PodID: pod.ID, PodSlug: pod.Slug, BotID: "bot-A", Command: "a1", LogPath: "/workspace/.ratchet/procs/p1.log", NotifyOnExit: true, StartedAt: now}
	ps.mu.Unlock()

	f.setFS("/workspace/.ratchet/procs/p1.exit", "0")
	f.setFS("/workspace/.ratchet/procs/p1.log", "tail output")

	notices := make(chan model.ProcessExitNotice, 4)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })

	m.ReassignBotJobs(pod.ID, "bot-A", "bot-B")

	m.monitorPass(context.Background())

	select {
	case n := <-notices:
		if n.ProcID != "p1" {
			t.Errorf("proc id = %q, want p1", n.ProcID)
		}
		if n.BotID != "bot-B" {
			t.Errorf("notice BotID = %q, want bot-B after reassignment", n.BotID)
		}
	default:
		t.Fatal("no exit notice delivered")
	}
}

func TestRunBashNotifyOnExit(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		return "done output", 7, 0
	}
	notices := make(chan model.ProcessExitNotice, 8)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })

	pod := testPod("infra")
	res, err := m.RunBash(context.Background(), model.BashRequest{
		Pod: pod, BotID: "bot-1", Command: "echo done", Background: true, NotifyOnExit: true,
	})
	if err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	if !res.Backgrounded {
		t.Fatal("expected backgrounded result")
	}

	var got model.ProcessExitNotice
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.monitorPass(context.Background())
		select {
		case got = <-notices:
			goto received
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no exit notice received")
received:
	if got.ExitCode != 7 {
		t.Errorf("exit code = %d, want 7", got.ExitCode)
	}
	if got.ProcID != res.ProcID {
		t.Errorf("proc id = %q, want %q", got.ProcID, res.ProcID)
	}
	if got.BotID != "bot-1" {
		t.Errorf("bot id = %q", got.BotID)
	}
	if got.TailOutput != "done output" {
		t.Errorf("tail output = %q", got.TailOutput)
	}
}

func TestFileOperations(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("webapp")
	ctx := context.Background()

	if err := m.WriteFile(ctx, pod, "/workspace/projects/a.txt", "line one\nline two\nline three\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := f.getFS("/workspace/projects/a.txt"); got != "line one\nline two\nline three\n" {
		t.Errorf("written content = %q", got)
	}

	tricky := "a'b\"c\nline2\t${HOME} `rm -rf /`\n\x00\x01\x02"
	if err := m.WriteFile(ctx, pod, "/workspace/bots/x/MEMORY.md", tricky); err != nil {
		t.Fatalf("WriteFile tricky: %v", err)
	}
	if got := f.getFS("/workspace/bots/x/MEMORY.md"); got != tricky {
		t.Errorf("tricky content mismatch (injection/escaping?): %q", got)
	}

	out, err := m.ReadFile(ctx, pod, "/workspace/projects/a.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if out != "1: line one\n2: line two\n3: line three" {
		t.Errorf("ReadFile = %q", out)
	}

	out, err = m.ReadFile(ctx, pod, "/workspace/projects/a.txt", 2, 2)
	if err != nil {
		t.Fatalf("ReadFile range: %v", err)
	}
	if out != "2: line two" {
		t.Errorf("ReadFile range = %q", out)
	}

	if err := m.EditFile(ctx, pod, "/workspace/projects/a.txt", "line", "L"); err != nil {
		t.Fatalf("EditFile: %v", err)
	}
	if got := f.getFS("/workspace/projects/a.txt"); got != "L one\nL two\nL three\n" {
		t.Errorf("edited content = %q", got)
	}

	if err := m.EditFile(ctx, pod, "/workspace/projects/a.txt", "nonexistent", "x"); err == nil {
		t.Error("expected error for missing edit target")
	}
}

func TestValidatePath(t *testing.T) {
	readRoots := []string{workspaceDir, globalSkills}
	writeRoots := []string{workspaceDir}

	valid := []string{"/workspace/foo", "/opt/ratchet/skills/x/SKILL.md"}
	invalid := []string{
		"/etc/passwd",
		"/workspace/../../etc/passwd",
		"/workspace/../etc/passwd",
		"/opt/ratchet/skills/../../etc",
		"relative/path",
	}
	for _, p := range valid {
		if _, err := validatePath(p, readRoots...); err != nil {
			t.Errorf("validatePath(%q) unexpected error: %v", p, err)
		}
	}
	for _, p := range invalid {
		if _, err := validatePath(p, readRoots...); err == nil {
			t.Errorf("validatePath(%q) should be rejected", p)
		}
	}
	if _, err := validatePath("/opt/ratchet/skills/x", writeRoots...); err == nil {
		t.Error("/opt/ratchet/skills should be rejected for write")
	}
	if _, err := validatePath("/workspace/x", writeRoots...); err != nil {
		t.Errorf("/workspace/x should be allowed for write: %v", err)
	}
}

func TestWriteFileRejectsOutsideWorkspace(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("webapp")
	ctx := context.Background()
	if err := m.WriteFile(ctx, pod, "/opt/ratchet/skills/x", "x"); err == nil {
		t.Error("WriteFile to /opt/ratchet/skills should be rejected")
	}
	if err := m.WriteFile(ctx, pod, "/workspace/../../etc/passwd", "x"); err == nil {
		t.Error("WriteFile escaping /workspace should be rejected")
	}
}

func TestReadFileBytesPreservesBinary(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("media")
	ctx := context.Background()

	// Trailing CR/LF/NUL/0xFF bytes must survive untouched (no trimming).
	bin := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0xff, 0x00, '\n', '\n'}
	f.setFS("/workspace/uploads/pic.png", string(bin))

	got, err := m.ReadFileBytes(ctx, pod, "/workspace/uploads/pic.png", 16<<20)
	if err != nil {
		t.Fatalf("ReadFileBytes: %v", err)
	}
	if !bytes.Equal(got, bin) {
		t.Fatalf("binary bytes corrupted: got %v want %v", got, bin)
	}
}

func TestReadFileBytesSizeLimit(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("media")
	ctx := context.Background()
	f.setFS("/workspace/big.bin", strings.Repeat("x", 100))

	if _, err := m.ReadFileBytes(ctx, pod, "/workspace/big.bin", 10); err == nil {
		t.Fatal("expected size-limit error for oversized file")
	}
}

func TestReadFileBytesNotFoundAndPathValidation(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("media")
	ctx := context.Background()

	if _, err := m.ReadFileBytes(ctx, pod, "/workspace/missing.bin", 100); err == nil {
		t.Fatal("expected not-found error")
	}
	if _, err := m.ReadFileBytes(ctx, pod, "/etc/passwd", 100); err == nil {
		t.Fatal("expected path-validation error for /etc/passwd")
	}
	if _, err := m.ReadFileBytes(ctx, pod, "/opt/ratchet/skills/x", 100); err == nil {
		t.Fatal("expected path-validation error for /opt/ratchet/skills")
	}
}

func TestWriteFileBytesIfActive(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("media")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	bin := []byte{0x00, 0x01, 0x02, 'A', '\n', 0xff, 0x00}
	ok, err := m.WriteFileBytesIfActive(ctx, pod, "/workspace/uploads/x.bin", bin)
	if err != nil || !ok {
		t.Fatalf("WriteFileBytesIfActive: ok=%v err=%v", ok, err)
	}
	if got := []byte(f.getFS("/workspace/uploads/x.bin")); !bytes.Equal(got, bin) {
		t.Fatalf("written bytes mismatch: got %v want %v", got, bin)
	}
}

func TestWriteFileBytesIfActiveReapedAndPathValidation(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("media")
	ctx := context.Background()

	ok, err := m.WriteFileBytesIfActive(ctx, pod, "/workspace/x.bin", []byte("hi"))
	if err != nil || ok {
		t.Fatalf("expected (false, nil) for reaped pod, got ok=%v err=%v", ok, err)
	}
	if _, err := m.WriteFileBytesIfActive(ctx, pod, "/etc/passwd", []byte("x")); err == nil {
		t.Fatal("expected path-validation error for /etc/passwd")
	}
}

func TestReaperLifecycle(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	m.reapPass(ctx)
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	idle := ps.idleSince
	cid := ps.containerID
	ps.mu.Unlock()
	if idle == nil {
		t.Fatal("expected idleSince to be set on first idle pass")
	}
	if cid == "" {
		t.Fatal("container should still exist after first pass")
	}

	m.reapPass(ctx)
	ps.mu.Lock()
	cid = ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Error("expected container to be reaped after grace")
	}
	f.mu.Lock()
	vol := f.volumes["ratchet-ws-infra"]
	f.mu.Unlock()
	if !vol {
		t.Error("workspace volume should be preserved after reap")
	}
}

func TestReaperHoldsWithUserProcs(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	f.containers["ratchet-pod-infra"].procs = append(f.containers["ratchet-pod-infra"].procs, &fakeProc{pid: 100, cmd: "tmux", running: true})
	f.mu.Unlock()

	m.reapPass(ctx)
	m.reapPass(ctx)

	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()
	if cid == "" {
		t.Error("container should be held while user process runs")
	}
}

// A running Pod service keeps its Pod awake with no traffic at all, and so
// does the page a Webview tile shows (a live page needs a process serving its
// port): the tile itself sends nothing, and the Pod sleeps the normal idle
// time after the service stops (docs/design.md §4.7, backlog #82).
func TestReaperHoldsWhileAServiceRuns(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	ctr := func() *fakeContainer { return f.containers["ratchet-pod-infra"] }
	f.mu.Lock()
	anchors := append([]*fakeProc(nil), ctr().procs...)
	ctr().procs = append(ctr().procs,
		&fakeProc{pid: 200, cmd: "bash -c eval ratchet-svc:web web r1", running: true},
		&fakeProc{pid: 201, cmd: "python3 -m http.server 8000 --directory /workspace/site", running: true})
	f.mu.Unlock()
	for i := 0; i < 3; i++ {
		m.reapPass(ctx)
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid, idle := ps.containerID, ps.idleSince
	ps.mu.Unlock()
	if cid == "" || idle != nil {
		t.Fatalf("a running service must hold its Pod (cid %q, idleSince %v)", cid, idle)
	}
	// The service stops: the Pod is idle at the next pass and reaped after it.
	f.mu.Lock()
	ctr().procs = anchors
	f.mu.Unlock()
	m.reapPass(ctx)
	m.reapPass(ctx)
	ps.mu.Lock()
	cid = ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Fatal("the Pod should sleep once its service stopped")
	}
}

func TestReaperIgnoresDefunctProcesses(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	ctr := func() *fakeContainer { return f.containers["ratchet-pod-infra"] }

	// Simulate an image without an init as PID 1 (host PIDs in ContainerTop):
	// a live service and a live grep whose final argv token is "<defunct>" run
	// alongside un-reaped procps `[comm] <defunct>` zombies from an earlier run.
	f.mu.Lock()
	ctr().procs = []*fakeProc{
		{pid: 1001, cmd: "sleep infinity", running: true},
		{pid: 201, cmd: "python3 -m http.server 8000", running: true},
		{pid: 202, cmd: "[python3] <defunct>", running: false},
		{pid: 203, cmd: "[sh] <defunct>", running: false},
		{pid: 205, cmd: "grep --line-buffered <defunct>", running: true},
	}
	f.mu.Unlock()

	list, err := m.ManageProcess(ctx, pod, "list", "", 0)
	if err != nil {
		t.Fatalf("ManageProcess list (with live+defunct): %v", err)
	}
	if !strings.Contains(list, "pid\t201\tpython3 -m http.server 8000") || !strings.Contains(list, "pid\t205\tgrep --line-buffered <defunct>") {
		t.Fatalf("ManageProcess list missing live processes: %q", list)
	}
	if strings.Contains(list, "202") || strings.Contains(list, "203") || strings.Contains(list, "[python3]") || strings.Contains(list, "[sh]") {
		t.Fatalf("ManageProcess list included defunct process: %q", list)
	}

	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus (with live+defunct): %v", err)
	}
	if st.UserProcs != 2 || st.State != "active" {
		t.Fatalf("PodStatus (with live+defunct) = (userProcs=%d, state=%q), want (2, active)", st.UserProcs, st.State)
	}

	// Even when `grep --line-buffered <defunct>` is the sole live user process,
	// it is not in procps `[comm] <defunct>` form and must still count as live.
	f.mu.Lock()
	ctr().procs = []*fakeProc{
		{pid: 1001, cmd: "sleep infinity", running: true},
		{pid: 202, cmd: "[python3] <defunct>", running: false},
		{pid: 205, cmd: "grep --line-buffered <defunct>", running: true},
	}
	f.mu.Unlock()
	if stOnlyGrep, err := m.PodStatus(ctx, pod); err != nil || stOnlyGrep.UserProcs != 1 || stOnlyGrep.State != "active" {
		t.Fatalf("PodStatus (grep <defunct> only) = (%+v, %v), want UserProcs=1 State=active", stOnlyGrep, err)
	}

	for i := 0; i < 3; i++ {
		m.reapPass(ctx)
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid, idle := ps.containerID, ps.idleSince
	ps.mu.Unlock()
	if cid == "" || idle != nil {
		t.Fatalf("live user process must hold Pod awake despite zombies (cid=%q, idleSince=%v)", cid, idle)
	}

	// The live processes exit, leaving only `sleep infinity` and defunct zombies.
	f.mu.Lock()
	ctr().procs = []*fakeProc{
		{pid: 1001, cmd: "sleep infinity", running: true},
		{pid: 202, cmd: "[python3] <defunct>", running: false},
		{pid: 203, cmd: "[sh] <defunct>", running: false},
		{pid: 204, cmd: "[my worker] <defunct>", running: false},
	}
	f.mu.Unlock()

	list, err = m.ManageProcess(ctx, pod, "list", "", 0)
	if err != nil {
		t.Fatalf("ManageProcess list (only defunct): %v", err)
	}
	if list != "" {
		t.Fatalf("ManageProcess list with only defunct processes = %q, want empty", list)
	}

	st, err = m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus (only defunct): %v", err)
	}
	if st.UserProcs != 0 || st.State != "idle_grace" {
		t.Fatalf("PodStatus (only defunct) = (userProcs=%d, state=%q), want (0, idle_grace)", st.UserProcs, st.State)
	}

	topSt, err := m.PodTop(ctx, pod)
	if err != nil {
		t.Fatalf("PodTop (only defunct): %v", err)
	}
	if topSt.UserProcs != 0 || topSt.State != "idle_grace" {
		t.Fatalf("PodTop (only defunct) = (userProcs=%d, state=%q), want (0, idle_grace)", topSt.UserProcs, topSt.State)
	}
	// PodTop falls back to processesFromTop(ContainerTop) when /proc is absent:
	// defunct rows must synthesize State="Z" with Running=false, while live
	// anchor rows stay Running=true.
	sawDefunct, sawAnchor := 0, false
	for _, p := range topSt.Processes {
		switch p.PID {
		case 202, 203, 204:
			sawDefunct++
			if p.State != "Z" || p.Running {
				t.Fatalf("PodTop fallback defunct process %d = %+v, want State=\"Z\" Running=false", p.PID, p)
			}
		case 1001:
			sawAnchor = true
			if !p.Running || p.State != "" {
				t.Fatalf("PodTop fallback anchor process %d = %+v, want State=\"\" Running=true", p.PID, p)
			}
		}
	}
	if sawDefunct != 3 || !sawAnchor {
		t.Fatalf("PodTop fallback processes = %+v, sawDefunct=%d sawAnchor=%v", topSt.Processes, sawDefunct, sawAnchor)
	}

	m.reapPass(ctx)
	ps.mu.Lock()
	cid = ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Fatalf("expected Pod with only defunct user processes to be reaped, still had containerID=%q", cid)
	}
	f.mu.Lock()
	_, exists := f.containers["ratchet-pod-infra"]
	vol := f.volumes["ratchet-ws-infra"]
	f.mu.Unlock()
	if exists {
		t.Fatal("expected container ratchet-pod-infra to be removed after reap")
	}
	if !vol {
		t.Fatal("expected workspace volume ratchet-ws-infra to be preserved")
	}

	// Verify state-column listings (STAT / STATE / S with Z, Z+, Z (zombie)):
	// an explicit live state (e.g. S or D) is authoritative even if COMMAND
	// ends with `] <defunct>`.
	statTop := &ContainerTopResponse{
		Titles: []string{"USER", "PID", "STAT", "COMMAND"},
		Processes: [][]string{
			{"1000", "1", "Ss", "sleep infinity"},
			{"1000", "30", "Z", "[python3]"},
			{"1000", "31", "Z+", "[node]"},
			{"1000", "32", "Z (zombie)", "worker"},
			{"1000", "33", "S", "grep --line-buffered <defunct>"},
			{"1000", "34", "D", "[notzombie] <defunct>"},
		},
	}
	if n := countUserProcs(statTop); n != 2 {
		t.Fatalf("countUserProcs(statTop) = %d, want 2", n)
	}
	if got := userProcesses(statTop); len(got) != 2 || got[0].PID != 33 || got[1].PID != 34 {
		t.Fatalf("userProcesses(statTop) = %+v, want PIDs 33 and 34", got)
	}
	fromStatTop := processesFromTop(statTop)
	if len(fromStatTop) != 6 {
		t.Fatalf("processesFromTop(statTop) len = %d, want 6", len(fromStatTop))
	}
	for _, p := range fromStatTop {
		wantRunning := p.PID == 1 || p.PID == 33 || p.PID == 34
		if p.Running != wantRunning {
			t.Fatalf("processesFromTop(statTop) PID %d Running = %v, want %v (%+v)", p.PID, p.Running, wantRunning, p)
		}
	}

	// Verify /proc-based PodTop parsing (where a zombie has state Z and cmd
	// "[comm]" without a "<defunct>" suffix) does not count zombies as active.
	procOut := "1\t0\tratchet\tS\t1\t0\t0\t10\t64\t110000\tsleep infinity\n" +
		"40\t1\tratchet\tZ\t1\t10\t5\t100\t0\t110000\t[python3]\n" +
		"41\t1\tratchet\tS\t2\t20\t5\t200\t128\t110000\tpython3 worker.py\n"
	parsed, _ := parseProcTopOutput(procOut, time.Now(), 8388608, &podState{procSamples: map[string]procCPUSample{}})
	sorted, liveCount := sortProcesses(parsed)
	if liveCount != 1 {
		t.Fatalf("sortProcesses liveCount = %d, want 1 (procs=%+v)", liveCount, sorted)
	}
	for _, p := range sorted {
		if p.PID == 40 && p.Running {
			t.Fatalf("expected zombie PID 40 Running=false, got %+v", p)
		}
	}
	if hasTmuxProcess([]model.ProcessInfo{{PID: 50, State: "Z", Command: "tmux"}, {PID: 51, Command: "[tmux] <defunct>"}}) {
		t.Fatal("defunct tmux should not report TmuxActive")
	}
	if !hasTmuxProcess([]model.ProcessInfo{{PID: 52, State: "S", Command: "tmux new-session"}}) {
		t.Fatal("live tmux should report TmuxActive")
	}
}

func TestReaperHoldsWithActiveTurns(t *testing.T) {
	m, _ := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	m.BeginTurn(pod.ID)
	m.reapPass(ctx)
	m.reapPass(ctx)

	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()
	if cid == "" {
		t.Fatal("container should be held during active turn")
	}

	m.EndTurn(pod.ID)
	m.reapPass(ctx)
	m.reapPass(ctx)

	ps.mu.Lock()
	cid = ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Error("container should be reaped after turn ends and grace expires")
	}
}

func TestResetPodVM(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.mu.Lock()
	if f.containers["ratchet-pod-infra"] == nil {
		f.mu.Unlock()
		t.Fatal("container should exist before reset")
	}
	f.mu.Unlock()

	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}

	f.mu.Lock()
	_, exists := f.containers["ratchet-pod-infra"]
	vol := f.volumes["ratchet-ws-infra"]
	f.mu.Unlock()
	if exists {
		t.Error("container should be removed by ResetPodVM")
	}
	if !vol {
		t.Error("volume should be preserved by ResetPodVM")
	}
}

func TestReadRawFileIfActiveReaped(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()

	content, active, err := m.ReadRawFileIfActive(ctx, pod, "/workspace/bots/x/MEMORY.md")
	if err != nil {
		t.Fatalf("ReadRawFileIfActive: %v", err)
	}
	if active {
		t.Error("expected inactive (reaped) pod")
	}
	if content != "" {
		t.Errorf("content = %q, want empty", content)
	}

	entries, active, err := m.ListPodSkillFilesIfActive(ctx, pod, "x")
	if err != nil {
		t.Fatalf("ListPodSkillFilesIfActive: %v", err)
	}
	if active {
		t.Error("expected inactive (reaped) pod for skills")
	}
	if len(entries) != 0 {
		t.Errorf("entries = %v, want none", entries)
	}
}

func TestListPodSkillFilesIfActive(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.setFS("/workspace/skills/foo/SKILL.md", "pod skill")
	f.setFS("/workspace/bots/b1/skills/bar/SKILL.md", "bot skill")
	f.setFS("/workspace/skills/ignored/README.md", "not a skill")

	entries, active, err := m.ListPodSkillFilesIfActive(ctx, pod, "b1")
	if err != nil {
		t.Fatalf("ListPodSkillFilesIfActive: %v", err)
	}
	if !active {
		t.Fatal("expected active pod")
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2: %+v", len(entries), entries)
	}
	var sawPod, sawBot bool
	for _, e := range entries {
		if e.Scope == "pod" && e.SandboxPath == "/workspace/skills/foo/SKILL.md" && e.Content == "pod skill" {
			sawPod = true
		}
		if e.Scope == "bot" && e.SandboxPath == "/workspace/bots/b1/skills/bar/SKILL.md" && e.Content == "bot skill" {
			sawBot = true
		}
	}
	if !sawPod || !sawBot {
		t.Errorf("missing expected skill entries: %+v", entries)
	}
}

func TestManageProcess(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		return "process output", 0, 0
	}
	pod := testPod("infra")
	ctx := context.Background()

	res, err := m.RunBash(ctx, model.BashRequest{Pod: pod, Command: "run-job", Background: true})
	if err != nil {
		t.Fatalf("RunBash: %v", err)
	}

	list, err := m.ManageProcess(ctx, pod, "list", "", 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(list, res.ProcID) || !strings.Contains(list, "run-job") {
		t.Errorf("list missing job: %q", list)
	}

	// Wait for the background job to finish so its log is available.
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.monitorPass(ctx)
		ps := m.getPodState(podKey(pod))
		ps.mu.Lock()
		j := ps.jobs[res.ProcID]
		done := j != nil && j.FinishedAt != nil
		ps.mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	logs, err := m.ManageProcess(ctx, pod, "logs", res.ProcID, 100)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if logs != "process output" {
		t.Errorf("logs = %q", logs)
	}

	if _, err := m.ManageProcess(ctx, pod, "kill", res.ProcID, 0); err != nil {
		t.Fatalf("kill: %v", err)
	}
	f.mu.Lock()
	var killed bool
	for _, c := range f.containers {
		for _, p := range c.procs {
			if p.cmd == "run-job" && !p.running {
				killed = true
			}
		}
	}
	f.mu.Unlock()
	if !killed {
		t.Error("process not killed")
	}
}

func TestPodStatusSeedsStats(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus: %v", err)
	}
	if st.State == "reaped" {
		t.Fatal("expected running state")
	}
	// memory = usage - inactive_file = 1048576 - 262144 = 786432
	if st.MemoryBytes != 786432 {
		t.Fatalf("memory bytes = %d", st.MemoryBytes)
	}
	if st.MemoryLimitBytes != 8388608 {
		t.Fatalf("memory limit = %d", st.MemoryLimitBytes)
	}
	if st.CPUCores != 4 {
		t.Fatalf("cores = %d", st.CPUCores)
	}
	if st.SampledAt == nil {
		t.Fatal("sampled_at nil")
	}
	if f.statsCalls == 0 {
		t.Fatal("expected at least one stats call")
	}
}

func TestPodTopCPUPercentDelta(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()

	f.mu.Lock()
	f.statsCPUTotal = 1_000_000_000
	f.statsCPUSys = 10_000_000_000
	f.mu.Unlock()
	ps.mu.Lock()
	m.updateStatsLocked(ctx, ps, cid)
	ps.mu.Unlock()

	f.mu.Lock()
	f.statsCPUTotal = 1_050_000_000
	f.statsCPUSys = 11_000_000_000
	f.mu.Unlock()
	ps.mu.Lock()
	m.updateStatsLocked(ctx, ps, cid)
	ps.mu.Unlock()

	if ps.lastCPUPercent <= 0 {
		t.Fatalf("expected positive CPU percent, got %v", ps.lastCPUPercent)
	}
}

func TestPodTop(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	f.containers["ratchet-pod-infra"].procs = append(f.containers["ratchet-pod-infra"].procs, &fakeProc{pid: 100, cmd: "tmux", running: true})
	f.mu.Unlock()

	st, err := m.PodTop(ctx, pod)
	if err != nil {
		t.Fatalf("PodTop: %v", err)
	}
	if st.State == "reaped" {
		t.Fatal("expected running state")
	}
	if st.UserProcs != 1 {
		t.Fatalf("user procs = %d", st.UserProcs)
	}
	if len(st.Processes) < 1 || st.Processes[0].PID != 100 {
		t.Fatalf("processes = %+v", st.Processes)
	}
	if !st.TmuxActive {
		t.Error("it does not tell of the terminal that runs, as PodStatus does")
	}
	if st.MemoryBytes == 0 || st.MemoryLimitBytes == 0 || st.SampledAt == nil {
		t.Fatalf("stats missing: %+v", st)
	}
}

func TestPodTopReaped(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("infra")
	st, err := m.PodTop(context.Background(), pod)
	if err != nil {
		t.Fatalf("PodTop: %v", err)
	}
	if st.State != "reaped" {
		t.Fatalf("expected reaped, got %q", st.State)
	}
}

func TestKillPodPIDValidation(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.KillPodPID(ctx, pod, 1, ""); err == nil {
		t.Fatal("expected pid <= 1 validation error")
	}
	if err := m.KillPodPID(ctx, pod, 2, "BOGUS"); err == nil {
		t.Fatal("expected invalid signal error")
	}
}

func TestKillPodPIDReaped(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("infra")
	if err := m.KillPodPID(context.Background(), pod, 100, ""); err == nil {
		t.Fatal("expected not-running error for reaped pod")
	}
}

func TestKillPodPIDKillsProcess(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	f.containers["ratchet-pod-infra"].procs = append(f.containers["ratchet-pod-infra"].procs, &fakeProc{pid: 100, cmd: "sleep 100", running: true})
	f.mu.Unlock()

	if err := m.KillPodPID(ctx, pod, 100, "KILL"); err == nil || !strings.Contains(err.Error(), "wait for a fresh list") {
		t.Fatalf("a PID that no list had: %v", err)
	}
	listsInPod(f, topScriptRow, "100\t1\troot\tS\t1\t0\t0\t0\t0\t100\tsleep 100\n")
	if st, err := m.PodTop(ctx, pod); err != nil || st.ProcessesFromEngine {
		t.Fatalf("PodTop: %+v, %v", st, err)
	}
	if err := m.KillPodPID(ctx, pod, 100, "KILL"); err != nil {
		t.Fatalf("KillPodPID: %v", err)
	}
	f.mu.Lock()
	var dead bool
	for _, p := range f.containers["ratchet-pod-infra"].procs {
		if p.pid == 100 && !p.running {
			dead = true
		}
	}
	f.mu.Unlock()
	if !dead {
		t.Fatal("process not killed")
	}
}

func TestNormalizeSignal(t *testing.T) {
	cases := map[string]string{
		"":        "TERM",
		"term":    "TERM",
		"TERM":    "TERM",
		"SIGKILL": "KILL",
		"INT":     "INT",
		"HUP":     "HUP",
	}
	for in, want := range cases {
		got, err := normalizeSignal(in)
		if err != nil || got != want {
			t.Errorf("normalizeSignal(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := normalizeSignal("BOGUS"); err == nil {
		t.Fatal("expected error for bogus signal")
	}
}

func TestParseProcTopOutput(t *testing.T) {
	ps := &podState{procSamples: map[string]procCPUSample{}}
	now := time.Now()
	out := "PROC\tp1\t100\n" +
		"100\t2\troot\tS\t4\t500\t500\t1000\t256\t110000\tsleep 100\n" +
		"2\t1\troot\tS\t1\t0\t0\t10\t64\t110000\tsleep infinity\n"

	procs, pidToProc := parseProcTopOutput(out, now, 8388608, ps)
	if len(procs) != 2 {
		t.Fatalf("procs = %d", len(procs))
	}
	if pidToProc[100] != "p1" {
		t.Fatalf("pidToProc = %v", pidToProc)
	}
	p := procs[0]
	if p.PID != 100 || p.RSSBytes != 256*1024 || p.CPUTimeSec != 10.0 || p.ElapsedSec != 1090 {
		t.Fatalf("parsed process = %+v", p)
	}
}

func TestReaperAndStatusIgnoreHostPIDDoubleInitAndTini(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("infra")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	// Simulate real Docker Engine `GET /containers/{id}/top` where PIDs are host
	// PIDs (not container PID 1) and both `HostConfig.Init: true` (docker-init)
	// and Dockerfile ENTRYPOINT (`tini -- sleep infinity`) are present.
	f.mu.Lock()
	f.containers["ratchet-pod-infra"].procs = []*fakeProc{
		{pid: 2345678, cmd: "/sbin/docker-init -- /usr/bin/tini -- sleep infinity", running: true},
		{pid: 2345690, cmd: "/usr/bin/tini -- sleep infinity", running: true},
		{pid: 2345691, cmd: "sleep infinity", running: true},
		{pid: 2345692, cmd: "gocryptfs -q -allow_other -force_owner 1000:1000 -noprealloc -passfile /dev/stdin /var/lib/ratchet-cipher /workspace", running: true},
		{pid: 2345693, cmd: "logger -t gocryptfs-29-logger", running: true},
		{pid: 2345694, cmd: "/usr/bin/logger -t gocryptfs-142-logger", running: true},
	}
	f.mu.Unlock()

	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus: %v", err)
	}
	if st.UserProcs != 0 {
		t.Fatalf("PodStatus UserProcs = %d, want 0", st.UserProcs)
	}
	if st.State != "idle_grace" {
		t.Fatalf("PodStatus State = %q, want idle_grace", st.State)
	}

	topSt, err := m.PodTop(ctx, pod)
	if err != nil {
		t.Fatalf("PodTop: %v", err)
	}
	if topSt.UserProcs != 0 || topSt.State != "idle_grace" {
		t.Fatalf("PodTop = (userProcs=%d, state=%q), want (0, idle_grace)", topSt.UserProcs, topSt.State)
	}

	// Because idleSince was already set and DefaultIdleReapS == 0, the next reap
	// pass must reap the idle container while keeping the workspace volume.
	m.reapPass(ctx)

	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	cid := ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		t.Fatalf("expected container to be reaped, still had containerID=%q", cid)
	}
	f.mu.Lock()
	_, exists := f.containers["ratchet-pod-infra"]
	vol := f.volumes["ratchet-ws-infra"]
	f.mu.Unlock()
	if exists {
		t.Fatal("expected container ratchet-pod-infra to be removed after reap")
	}
	if !vol {
		t.Fatal("expected workspace volume ratchet-ws-infra to be preserved")
	}

	// Ensure user-wrapped `tini -- my-daemon`, `sleep 100`, or user `logger` are still counted as user workloads.
	if isSystemAnchorProc(500, "/usr/bin/tini -- python3 app.py") {
		t.Fatal("user command wrapped in tini should not be classified as system anchor")
	}
	// Ratchet's own in-Pod helpers never keep a Pod awake; a user's Python does.
	if !isSystemAnchorProc(502, `python3 -c import os;exec(os.environ["RATCHET_POD_HELPER"]) `+PodHelperMarker) {
		t.Fatal("a Ratchet pod helper should be classified as system anchor")
	}
	if isSystemAnchorProc(503, "python3 app.py") || isSystemAnchorProc(504, "node "+PodHelperMarker) {
		t.Fatal("user programs should not be classified as system anchor")
	}
	if isSystemAnchorProc(501, "sleep 100") {
		t.Fatal("sleep 100 should not be classified as system anchor")
	}
	if !isSystemAnchorProc(502, "logger -t gocryptfs-29-logger") {
		t.Fatal("gocryptfs logger helper should be classified as system anchor")
	}
	if !isSystemAnchorProc(503, "/usr/bin/logger -tgocryptfs-9-logger") {
		t.Fatal("gocryptfs compact -t logger helper should be classified as system anchor")
	}
	if isSystemAnchorProc(504, "logger -t myapp hello") {
		t.Fatal("user logger invocation should not be classified as system anchor")
	}
}

func TestPodResourceLimitsCreateLiveUpdateAndCeiling(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) {
		cfg.MaxPodCPUs = 4.0
		cfg.MaxPodMemoryMB = 8192
	})
	ctx := context.Background()

	// 1. Boot with per-Pod limits (2.5 CPUs, 2048 MB) -> HostConfig gets NanoCPUs & Memory.
	pod := testPod("capped")
	pod.CPULimit = 2.5
	pod.MemoryLimitMB = 2048
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-capped"]
	gotNano, gotMem, gotSwap := c.nanoCPUs, c.memory, c.memorySwap
	f.mu.Unlock()
	if gotNano != 2_500_000_000 {
		t.Fatalf("NanoCPUs = %d, want 2500000000", gotNano)
	}
	if gotMem != 2048*1024*1024 || gotSwap != 2*2048*1024*1024 {
		t.Fatalf("Memory/MemorySwap = (%d, %d), want (%d, %d)", gotMem, gotSwap, 2048*1024*1024, 4096*1024*1024)
	}

	// 2. Live update exceeding Control Plane MaxPodCPUs/MaxPodMemoryMB clamps to (4.0 CPUs, 8192 MB)
	// via POST /containers/{id}/update without removing the running container.
	pod.CPULimit = 16.0
	pod.MemoryLimitMB = 32768
	if err := m.ApplyPodLimits(ctx, pod); err != nil {
		t.Fatalf("ApplyPodLimits: %v", err)
	}
	f.mu.Lock()
	c = f.containers["ratchet-pod-capped"]
	if c == nil {
		f.mu.Unlock()
		t.Fatal("expected running container to be updated in place")
	}
	gotNano, gotMem = c.nanoCPUs, c.memory
	f.mu.Unlock()
	if gotNano != 4_000_000_000 || gotMem != 8192*1024*1024 {
		t.Fatalf("clamped live update = (nano=%d, mem=%d), want (4e9, 8GiB)", gotNano, gotMem)
	}

	// 3. On a manager without hard ceilings, clearing a cap to 0 while the container
	// is idle reaps the idle container so the next boot starts uncapped.
	m2, f2 := newTestManager(t, "", nil)
	p2 := testPod("clearcap")
	p2.CPULimit = 1.0
	p2.MemoryLimitMB = 512
	if err := m2.EnsurePodResources(ctx, p2); err != nil {
		t.Fatalf("EnsurePodResources p2: %v", err)
	}
	p2.CPULimit = 0
	p2.MemoryLimitMB = 0
	if err := m2.ApplyPodLimits(ctx, p2); err != nil {
		t.Fatalf("ApplyPodLimits clear: %v", err)
	}
	f2.mu.Lock()
	_, stillThere := f2.containers["ratchet-pod-clearcap"]
	f2.mu.Unlock()
	if stillThere {
		t.Fatal("expected idle container to be reaped when clearing cgroup caps back to unlimited")
	}
}

type fakeKeyring struct {
	mu   sync.Mutex
	deks map[string][]byte
	gets int // GetPodDEK calls
}

func (k *fakeKeyring) GetPodDEK(podID string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets++
	d, ok := k.deks[podID]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(d))
	copy(cp, d)
	return cp, true
}

func (k *fakeKeyring) TouchPod(string) {}

func (k *fakeKeyring) PodLockState(pod model.Pod) (bool, *time.Time) {
	if !pod.Encrypted {
		return false, nil
	}
	k.mu.Lock()
	_, ok := k.deks[pod.ID]
	k.mu.Unlock()
	if !ok {
		return true, nil
	}
	u := time.Now().UTC().Add(12 * time.Hour)
	return false, &u
}

func TestEncryptedPodGocryptfsBootReapAndLock(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	pod := testPod("secret")
	pod.Encrypted = true
	pod.AutoLockSeconds = 43200

	// 1. Locked by default -> PodStatus is "locked" and EnsurePodResources fails with ErrPodLocked.
	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus locked: %v", err)
	}
	if st.State != "locked" || !st.Encrypted || !st.Locked {
		t.Fatalf("expected locked PodVMStatus, got %+v", st)
	}
	if err := m.EnsurePodResources(ctx, pod); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked while locked, got %v", err)
	}

	// 2. Unlock in keyring -> PodStatus is "reaped" with Encrypted=true, Locked=false (🔓).
	dek := bytes.Repeat([]byte{0xab}, 32)
	kr.mu.Lock()
	kr.deks[pod.ID] = dek
	kr.mu.Unlock()

	st, err = m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus unlocked+reaped: %v", err)
	}
	if st.State != "reaped" || !st.Encrypted || st.Locked || st.UnlockedUntil == nil {
		t.Fatalf("expected unlocked+reaped status, got %+v", st)
	}

	// 3. Boot -> the Pod container has no volume, /dev/fuse or capability of
	// its own; its crypt helper holds the ciphertext volume and gets the hex
	// DEK over its mount exec's stdin (never in Env or Cmd); gocryptfs is
	// treated as a system anchor.
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources unlocked: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-secret"]
	h := f.containers[PodCryptHelperName(pod)]
	if c == nil || h == nil {
		f.mu.Unlock()
		t.Fatalf("expected ratchet-pod-secret and its helper: %v %v", c, h)
	}
	binds := append([]string(nil), c.binds...)
	caps := append([]string(nil), c.capAdd...)
	devs := append([]DeviceMapping(nil), c.devices...)
	hbinds := append([]string(nil), h.binds...)
	mounted := c.gocryptfsMounted
	stdinHex := c.gocryptfsStdin
	envStr := strings.Join(append(append([]string(nil), c.env...), h.env...), "\n")
	f.mu.Unlock()

	if len(binds) != 0 || len(caps) != 0 || len(devs) != 0 {
		t.Fatalf("encrypted Pod container binds=%v caps=%v devs=%v, want none", binds, caps, devs)
	}
	if len(hbinds) != 1 || hbinds[0] != "ratchet-ws-secret:/cipher" {
		t.Fatalf("unexpected crypt helper binds: %v", hbinds)
	}
	if !mounted || len(stdinHex) != 64 {
		t.Fatalf("expected 64-char hex DEK over stdin, mounted=%v len=%d", mounted, len(stdinHex))
	}
	if strings.Contains(envStr, stdinHex) {
		t.Fatal("DEK leaked into container environment!")
	}

	// 4. Even with gocryptfs running inside the container, UserProcs must be 0 so idle reaping works!
	st, err = m.PodStatus(ctx, pod)
	if err != nil {
		t.Fatalf("PodStatus active: %v", err)
	}
	if st.UserProcs != 0 || st.State != "idle_grace" {
		t.Fatalf("expected gocryptfs to be ignored as system anchor (0 user procs, idle_grace), got %+v", st)
	}
	m.reapPass(ctx)
	f.mu.Lock()
	_, stillRunning := f.containers["ratchet-pod-secret"]
	f.mu.Unlock()
	if stillRunning {
		t.Fatal("expected encrypted container to reap when idle while keeping DEK unlocked in RAM")
	}

	// 5. Wipe DEK from keyring -> returns to "locked" (🔒).
	kr.mu.Lock()
	delete(kr.deks, pod.ID)
	kr.mu.Unlock()
	st, _ = m.PodStatus(ctx, pod)
	if st.State != "locked" || !st.Locked {
		t.Fatalf("expected locked after keyring wipe, got %+v", st)
	}
}

func TestExportWorkspace7z(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	// 1. Locked encrypted Pod returns ErrPodLocked without booting a container.
	pod := testPod("secret")
	pod.Encrypted = true
	if err := m.ExportWorkspace7z(ctx, pod, nil, io.Discard); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked, got %v", err)
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-secret"]
	f.mu.Unlock()
	if booted {
		t.Fatal("locked encrypted Pod must not boot a container")
	}

	// 2. Unlocked encrypted Pod exports the .7z payload bytes to dst.
	kr.mu.Lock()
	kr.deks[pod.ID] = bytes.Repeat([]byte{0xcd}, 32)
	kr.mu.Unlock()

	want := []byte{0x37, 0x7a, 0xbc, 0xaf, 0x27, 0x1c}
	f.mu.Lock()
	f.sevenzOutput = append([]byte(nil), want...)
	f.sevenzMissing = false
	f.mu.Unlock()

	var dst bytes.Buffer
	if err := m.ExportWorkspace7z(ctx, pod, nil, &dst); err != nil {
		t.Fatalf("ExportWorkspace7z unlocked: %v", err)
	}
	if !bytes.Equal(dst.Bytes(), want) {
		t.Fatalf("dst = %v, want %v", dst.Bytes(), want)
	}

	// 3. Missing 7zip -> exit 45 error and 0 bytes written to dst.
	f.mu.Lock()
	f.sevenzMissing = true
	f.mu.Unlock()
	dst.Reset()
	err := m.ExportWorkspace7z(ctx, pod, nil, &dst)
	if err == nil || !strings.Contains(err.Error(), "exit 45") {
		t.Fatalf("expected exit 45 error, got %v", err)
	}
	if dst.Len() != 0 {
		t.Fatalf("expected 0 bytes written when 7zip is missing, got %d", dst.Len())
	}
}

func TestImportWorkspace7z(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	// 1. Locked encrypted Pod returns ErrPodLocked without booting a container.
	pod := testPod("secret")
	pod.Encrypted = true
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("data"), nil); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("expected ErrPodLocked, got %v", err)
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-secret"]
	f.mu.Unlock()
	if booted {
		t.Fatal("locked encrypted Pod must not boot a container")
	}

	// 2. Unlock the pod so the remaining attempts boot/stream the archive.
	kr.mu.Lock()
	kr.deks[pod.ID] = bytes.Repeat([]byte{0xcd}, 32)
	kr.mu.Unlock()

	// 3. Empty stream -> ErrInvalidArchive (exit 47).
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader(""), nil); !errors.Is(err, model.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for empty stream, got %v", err)
	}

	// 4. Corrupt archive -> ErrInvalidArchive (exit 46).
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("CORRUPT"), nil); !errors.Is(err, model.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for corrupt archive, got %v", err)
	}

	// 5. Missing 7zip -> exit 45 error (distinct from ErrInvalidArchive).
	f.mu.Lock()
	f.sevenzMissing = true
	f.mu.Unlock()
	err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("valid"), nil)
	if err == nil || !strings.Contains(err.Error(), "exit 45") {
		t.Fatalf("expected exit 45 error, got %v", err)
	}
	if errors.Is(err, model.ErrInvalidArchive) {
		t.Fatalf("exit 45 must not map to ErrInvalidArchive: %v", err)
	}

	// 6. Valid stream writes into the container and re-runs bootstrap after the
	//    (already-booted) container is reused, so only the post-extraction
	//    bootstrap can set bootstrapRan here.
	f.mu.Lock()
	f.sevenzMissing = false
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.mu.Unlock()
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("archive-bytes"), nil); err != nil {
		t.Fatalf("ImportWorkspace7z valid: %v", err)
	}
	if got := f.getFS("/workspace/restored.txt"); got != "archive-bytes" {
		t.Fatalf("restored.txt = %q, want %q", got, "archive-bytes")
	}
	f.mu.Lock()
	bsRan := f.bootstrapRan["secret"]
	f.mu.Unlock()
	if !bsRan {
		t.Fatal("expected bootstrap to re-run after successful import")
	}
}

func TestWriteWorkspaceFile(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	// 1. Locked encrypted Pod returns ErrPodLocked without booting a container.
	encPod := testPod("secret")
	encPod.Encrypted = true
	if _, err := m.WriteWorkspaceFile(ctx, encPod, "/workspace/x.txt", strings.NewReader("data")); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("expected ErrPodLocked, got %v", err)
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-secret"]
	f.mu.Unlock()
	if booted {
		t.Fatal("locked encrypted Pod must not boot a container")
	}

	// 2. Invalid destination paths are rejected without touching the container.
	pod := testPod("webapp")
	for _, p := range []string{"/workspace", "/workspace/../etc/passwd", "/workspace/.ratchet/foo"} {
		if _, err := m.WriteWorkspaceFile(ctx, pod, p, strings.NewReader("x")); err == nil {
			t.Fatalf("expected error for path %q, got nil", p)
		}
	}

	// 3. Valid nested path streams exact bytes (0-byte and binary payloads).
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	if n, err := m.WriteWorkspaceFile(ctx, pod, "/workspace/sub/hello.txt", nil); err != nil || n != 0 {
		t.Fatalf("0-byte write: n=%d err=%v", n, err)
	}
	if got := f.getFS("/workspace/sub/hello.txt"); got != "" {
		t.Fatalf("0-byte content = %q, want empty", got)
	}

	bin := []byte{0x00, 0x01, 0x02, 0xff, 0x00, 'A', '\n'}
	n, err := m.WriteWorkspaceFile(ctx, pod, "/workspace/sub/hello.txt", bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("binary write: %v", err)
	}
	if n != int64(len(bin)) {
		t.Fatalf("written count = %d, want %d", n, len(bin))
	}
	if got := []byte(f.getFS("/workspace/sub/hello.txt")); !bytes.Equal(got, bin) {
		t.Fatalf("stored bytes = %v, want %v", got, bin)
	}

	// 4. Writing to an existing directory maps to ErrPathIsDirectory.
	f.mu.Lock()
	f.dirs["/workspace/sub/existing-dir"] = true
	f.mu.Unlock()
	if _, err := m.WriteWorkspaceFile(ctx, pod, "/workspace/sub/existing-dir", strings.NewReader("x")); !errors.Is(err, model.ErrPathIsDirectory) {
		t.Fatalf("expected ErrPathIsDirectory, got %v", err)
	}
}

func TestCoalesceBotRenames(t *testing.T) {
	cases := []struct {
		name     string
		pending  [][2]string
		old, new string
		want     [][2]string
	}{
		{name: "append", old: "a", new: "b", want: [][2]string{{"a", "b"}}},
		{name: "chain", pending: [][2]string{{"a", "b"}}, old: "b", new: "c", want: [][2]string{{"a", "c"}}},
		{name: "self-canceling cycle", pending: [][2]string{{"a", "b"}}, old: "b", new: "a", want: [][2]string{}},
		{name: "unrelated append", pending: [][2]string{{"x", "y"}}, old: "a", new: "b", want: [][2]string{{"x", "y"}, {"a", "b"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := coalesceBotRenames(tc.pending, tc.old, tc.new)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestRenameBotWorkspaceValidation(t *testing.T) {
	m := &SandboxManager{}
	ctx := context.Background()
	pod := testPod("ren")

	// No-ops: empty names or an identity rename.
	for _, tc := range [][2]string{{"", "b"}, {"a", ""}, {"a", "a"}} {
		if err := m.RenameBotWorkspace(ctx, pod, tc[0], tc[1]); err != nil {
			t.Fatalf("expected nil error for (%q, %q), got %v", tc[0], tc[1], err)
		}
	}
	// Invalid names are rejected before any Docker interaction.
	for _, tc := range [][2]string{{"has space", "ok"}, {"ok", "has space"}, {"a/b", "ok"}} {
		if err := m.RenameBotWorkspace(ctx, pod, tc[0], tc[1]); err == nil {
			t.Fatalf("expected error for (%q, %q)", tc[0], tc[1])
		}
	}
}

func TestValidateWorkspaceRootAndTraversal(t *testing.T) {
	if got, err := validatePath("/workspace", workspaceDir); err != nil || got != "/workspace" {
		t.Fatalf("validatePath(/workspace) = %q, %v", got, err)
	}
	if _, err := validatePath("/workspace/../etc", workspaceDir); err == nil {
		t.Fatal("validatePath(/workspace/../etc) should be rejected")
	}
}

func TestTrimIncompleteUTF8(t *testing.T) {
	cases := []struct {
		name      string
		data      []byte
		truncated bool
		want      []byte
	}{
		{"not truncated keeps invalid bytes", []byte("a\xffb"), false, []byte("a\xffb")},
		{"valid unchanged", []byte("hello"), true, []byte("hello")},
		{"trims one trailing continuation byte", []byte("abc\xc3"), true, []byte("abc")},
		{"trims two trailing continuation bytes", []byte("abc\xe2\x82"), true, []byte("abc")},
		{"trims three trailing continuation bytes", []byte("x\xf0\x9f\x98"), true, []byte("x")},
		{"full multibyte rune intact", []byte("abc\xe2\x82\xac"), true, []byte("abc\xe2\x82\xac")},
	}
	for _, c := range cases {
		if got := TrimIncompleteUTF8(c.data, c.truncated); !bytes.Equal(got, c.want) {
			t.Errorf("%s: TrimIncompleteUTF8(%q, %v) = %q, want %q", c.name, c.data, c.truncated, got, c.want)
		}
	}
}

func TestSortWorkspaceEntries(t *testing.T) {
	entries := []model.WorkspaceEntry{
		{Name: "beta", IsDir: false},
		{Name: "Alpha", IsDir: true},
		{Name: "alpha", IsDir: false},
		{Name: "Zeta", IsDir: true},
		{Name: "BETA", IsDir: false},
	}
	sortWorkspaceEntries(entries)
	var got []string
	for _, e := range entries {
		got = append(got, fmt.Sprintf("%s:%v", e.Name, e.IsDir))
	}
	want := []string{"Alpha:true", "Zeta:true", "alpha:false", "BETA:false", "beta:false"}
	if len(got) != len(want) {
		t.Fatalf("sort order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sort order = %v, want %v", got, want)
		}
	}
}

func TestHasTmuxProcessAndTerminalLifecycle(t *testing.T) {
	// hasTmuxProcess: executable basename is the first token of the command.
	for _, c := range []struct {
		cmd  string
		want bool
	}{
		{"tmux -S /tmp/ratchet-webterm.sock new-session -s main", true},
		{"/usr/bin/tmux -S /tmp/ratchet-webterm.sock attach", true},
		{"sh -c 'sleep 5'", false},
		{"sleep infinity", false},
		{"", false},
	} {
		if got := hasTmuxProcess([]model.ProcessInfo{{Command: c.cmd}}); got != c.want {
			t.Errorf("hasTmuxProcess(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}

	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("term")

	// 1. PodTerminalActive never boots a stopped container.
	active, err := m.PodTerminalActive(ctx, pod)
	if err != nil {
		t.Fatalf("PodTerminalActive reaped: %v", err)
	}
	if active {
		t.Fatal("expected inactive for reaped container")
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-term"]
	f.mu.Unlock()
	if booted {
		t.Fatal("PodTerminalActive booted a container")
	}

	// 2. ServePodTerminal mode=attach returns ErrTerminalNotRunning without booting.
	stillActive, code, err := m.ServePodTerminal(ctx, pod, false, "", 24, 80, strings.NewReader(""), io.Discard, nil)
	if err != model.ErrTerminalNotRunning {
		t.Fatalf("ServePodTerminal attach inactive err = %v, want ErrTerminalNotRunning", err)
	}
	if stillActive || code != 0 {
		t.Fatalf("unexpected stillActive=%v code=%d", stillActive, code)
	}
	f.mu.Lock()
	_, booted = f.containers["ratchet-pod-term"]
	f.mu.Unlock()
	if booted {
		t.Fatal("ServePodTerminal attach booted a container")
	}

	// 3. StopPodTerminal on a stopped container is idempotent and never boots.
	killed, err := m.StopPodTerminal(ctx, pod)
	if err != nil {
		t.Fatalf("StopPodTerminal reaped: %v", err)
	}
	if killed != 0 {
		t.Fatalf("StopPodTerminal killed = %d, want 0", killed)
	}
	f.mu.Lock()
	_, booted = f.containers["ratchet-pod-term"]
	f.mu.Unlock()
	if booted {
		t.Fatal("StopPodTerminal booted a container")
	}

	// 4. Boot the container, activate tmux, then detect and surgically stop it.
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-term"]
	if c == nil {
		f.mu.Unlock()
		t.Fatal("container not booted")
	}
	c.tmuxActive = true
	c.procs = append(c.procs,
		&fakeProc{pid: 100, cmd: "tmux -S /tmp/ratchet-webterm.sock new-session -s main", running: true},
		&fakeProc{pid: 101, cmd: "bash", running: true},
	)
	f.mu.Unlock()

	active, err = m.PodTerminalActive(ctx, pod)
	if err != nil {
		t.Fatalf("PodTerminalActive active: %v", err)
	}
	if !active {
		t.Fatal("expected active tmux terminal")
	}

	killed, err = m.StopPodTerminal(ctx, pod)
	if err != nil {
		t.Fatalf("StopPodTerminal active: %v", err)
	}
	if killed != 1 {
		t.Fatalf("StopPodTerminal killed = %d, want 1", killed)
	}
	f.mu.Lock()
	stillTActive := c.tmuxActive
	f.mu.Unlock()
	if stillTActive {
		t.Fatal("tmux still active after StopPodTerminal")
	}

	active, err = m.PodTerminalActive(ctx, pod)
	if err != nil {
		t.Fatalf("PodTerminalActive after stop: %v", err)
	}
	if active {
		t.Fatal("expected inactive after StopPodTerminal")
	}
}

func TestClassifyPodBinaryOrigin(t *testing.T) {
	cases := []struct {
		name          string
		dir, realPath string
		want          string
	}{
		{"mise shim by dir", "/workspace/home/.local/share/mise/shims/docker", "/usr/local/bin/mise", "mise"},
		{"mise tool by realpath", "/usr/local/bin", "/workspace/home/.local/share/mise/installs/node/22/bin/node", "mise"},
		{"workspace bin", "/workspace/home/.local/bin", "/workspace/home/.local/bin/my-script", "workspace"},
		{"workspace go bin", "/workspace/home/go/bin", "/workspace/home/go/bin/tool", "workspace"},
		{"local mise", "/usr/local/bin", "/usr/local/bin/mise", "local"},
		{"local uv", "/usr/local/bin", "/usr/local/bin/uv", "local"},
		{"system git", "/usr/bin", "/usr/bin/git", "system"},
		{"system sbin", "/usr/sbin", "/usr/sbin/sshd", "system"},
		{"opt local", "/opt/foo/bin", "/opt/foo/bin/x", "local"},
	}
	for _, tc := range cases {
		if got := classifyPodBinaryOrigin(tc.dir, tc.realPath, "/workspace/home/.local/share/mise"); got != tc.want {
			t.Errorf("%s: classifyPodBinaryOrigin(%q, %q) = %q, want %q", tc.name, tc.dir, tc.realPath, got, tc.want)
		}
	}
}

func TestBuildPodBinariesResponse(t *testing.T) {
	raw := rawPodBinariesScan{
		PathDirs: []rawPodPathDir{
			{Path: "/workspace/home/.local/share/mise/shims", RealPath: "/workspace/home/.local/share/mise/shims", Exists: true},
			{Path: "/workspace/home/.local/bin", RealPath: "/workspace/home/.local/bin", Exists: true},
			{Path: "/usr/local/bin", RealPath: "/usr/local/bin", Exists: true},
			{Path: "/usr/bin", RealPath: "/usr/bin", Exists: true},
		},
		MiseTools: []rawPodMiseTool{
			{
				Name:             "docker-cli",
				Version:          "27.5.1",
				RequestedVersion: "latest",
				Active:           true,
				InstallPath:      "/workspace/home/.local/share/mise/installs/docker-cli/27.5.1",
				Source:           "/workspace/home/.config/mise/config.toml",
				BinPaths: map[string]rawPodMiseBinPath{
					"docker": {RealPath: "/workspace/home/.local/share/mise/installs/docker-cli/27.5.1/bin/docker", Size: 123, MTime: 456},
				},
			},
		},
		Binaries: []rawPodBinary{
			{Name: "docker", Dir: "/workspace/home/.local/share/mise/shims", Path: "/workspace/home/.local/share/mise/shims/docker", RealPath: "/usr/local/bin/mise", Size: 5, MTime: 1},
			{Name: "my-script", Dir: "/workspace/home/.local/bin", Path: "/workspace/home/.local/bin/my-script", RealPath: "/workspace/home/.local/bin/my-script", Size: 10, MTime: 2},
			{Name: "mise", Dir: "/usr/local/bin", Path: "/usr/local/bin/mise", RealPath: "/usr/local/bin/mise", Size: 20, MTime: 3},
			{Name: "uv", Dir: "/usr/local/bin", Path: "/usr/local/bin/uv", RealPath: "/usr/local/bin/uv", Size: 30, MTime: 4},
			{Name: "git", Dir: "/usr/bin", Path: "/usr/bin/git", RealPath: "/usr/bin/git", Size: 40, MTime: 5},
			{Name: "docker", Dir: "/usr/bin", Path: "/usr/bin/docker", RealPath: "/usr/bin/docker", Size: 50, MTime: 6},
		},
	}

	res := buildPodBinariesResponse(model.Pod{ID: "pod-1"}, raw)

	find := func(name string) *model.PodBinary {
		for i := range res.Binaries {
			if res.Binaries[i].Name == name {
				return &res.Binaries[i]
			}
		}
		return nil
	}

	docker := find("docker")
	if docker == nil {
		t.Fatal("docker binary missing")
	}
	if docker.Origin != "mise" {
		t.Errorf("docker origin = %q, want mise", docker.Origin)
	}
	if docker.Tool != "docker-cli" || docker.Version != "27.5.1" {
		t.Errorf("docker tool/version = %q/%q, want docker-cli/27.5.1", docker.Tool, docker.Version)
	}
	if docker.RealPath != "/workspace/home/.local/share/mise/installs/docker-cli/27.5.1/bin/docker" {
		t.Errorf("docker real_path = %q", docker.RealPath)
	}
	if docker.Size != 123 || docker.ModTime != 456 {
		t.Errorf("docker size/mtime = %d/%d, want 123/456", docker.Size, docker.ModTime)
	}
	if len(docker.Shadowed) != 1 || docker.Shadowed[0] != "/usr/bin/docker" {
		t.Errorf("docker shadowed = %v, want [/usr/bin/docker]", docker.Shadowed)
	}

	if myScript := find("my-script"); myScript == nil || myScript.Origin != "workspace" {
		t.Errorf("my-script origin = %v, want workspace", myScript)
	}
	if m := find("mise"); m == nil || m.Origin != "local" {
		t.Errorf("mise origin = %v, want local", m)
	}
	if u := find("uv"); u == nil || u.Origin != "local" {
		t.Errorf("uv origin = %v, want local", u)
	}
	if g := find("git"); g == nil || g.Origin != "system" {
		t.Errorf("git origin = %v, want system", g)
	}

	countFor := func(dir string) int {
		for _, d := range res.PathDirs {
			if d.Path == dir {
				return d.Count
			}
		}
		return -1
	}
	if c := countFor("/workspace/home/.local/share/mise/shims"); c != 1 {
		t.Errorf("shims count = %d, want 1", c)
	}
	if c := countFor("/workspace/home/.local/bin"); c != 1 {
		t.Errorf("workspace bin count = %d, want 1", c)
	}
	if c := countFor("/usr/local/bin"); c != 2 {
		t.Errorf("/usr/local/bin count = %d, want 2", c)
	}
	if c := countFor("/usr/bin"); c != 1 {
		t.Errorf("/usr/bin count = %d, want 1", c)
	}
}

func TestBuildPodBinariesResponseTruncation(t *testing.T) {
	raw := rawPodBinariesScan{Binaries: make([]rawPodBinary, 5001)}
	for i := range raw.Binaries {
		raw.Binaries[i] = rawPodBinary{Name: fmt.Sprintf("bin-%d", i), Dir: "/usr/bin", Path: fmt.Sprintf("/usr/bin/bin-%d", i)}
	}
	res := buildPodBinariesResponse(model.Pod{}, raw)
	if !res.Truncated {
		t.Error("expected Truncated=true")
	}
	if len(res.Binaries) != 5000 {
		t.Errorf("len = %d, want 5000", len(res.Binaries))
	}
}

func TestListPodBinariesReapedAndLocked(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	// 1. Reaped/missing container with wake=false -> reaped, no boot.
	pod := testPod("infra")
	res, err := m.ListPodBinaries(ctx, pod, false)
	if err != nil {
		t.Fatalf("ListPodBinaries reaped: %v", err)
	}
	if res.Active || res.State != "reaped" {
		t.Fatalf("expected reaped response, got %+v", res)
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-infra"]
	f.mu.Unlock()
	if booted {
		t.Fatal("passive scan must not boot a container")
	}

	// 2. Locked encrypted pod: wake=false -> locked (nil err); wake=true -> ErrPodLocked.
	secret := testPod("secret")
	secret.Encrypted = true
	res, err = m.ListPodBinaries(ctx, secret, false)
	if err != nil {
		t.Fatalf("locked passive: %v", err)
	}
	if res.Active || res.State != "locked" || !res.Locked {
		t.Fatalf("expected locked response, got %+v", res)
	}
	if _, err := m.ListPodBinaries(ctx, secret, true); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked on wake, got %v", err)
	}
}

func TestListPodBinariesRunningScan(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("infra")

	f.mu.Lock()
	f.podBinariesOutput = `{"path_dirs":[{"path":"/usr/bin","real_path":"/usr/bin","exists":true}],"binaries":[{"name":"git","dir":"/usr/bin","path":"/usr/bin/git","real_path":"/usr/bin/git","size":10,"mtime":20}],"mise_tools":[]}`
	f.mu.Unlock()

	res, err := m.ListPodBinaries(ctx, pod, true)
	if err != nil {
		t.Fatalf("ListPodBinaries wake: %v", err)
	}
	if !res.Active || res.State != "active" {
		t.Fatalf("expected active response, got %+v", res)
	}
	if len(res.PathDirs) != 1 || len(res.Binaries) != 1 || len(res.MiseTools) != 0 {
		t.Fatalf("unexpected parsed response: %+v", res)
	}
	if res.Binaries[0].Name != "git" || res.Binaries[0].Origin != "system" {
		t.Fatalf("unexpected binary: %+v", res.Binaries[0])
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-infra"]
	f.mu.Unlock()
	if c == nil || !c.running {
		t.Fatal("wake=true should boot the container")
	}
}

func TestUnprivilegedSandboxUserAndOwnershipMigration(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("migrate")
	ctx := context.Background()

	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.mu.Lock()
	c := f.containers["ratchet-pod-migrate"]
	if c == nil {
		f.mu.Unlock()
		t.Fatal("container not created")
	}
	if c.user != sandboxUserSpec {
		t.Errorf("container user = %q, want %q", c.user, sandboxUserSpec)
	}
	sentinel := f.fs[ownershipMarker]
	f.mu.Unlock()
	if sentinel != "1000:1000\n" {
		t.Errorf("ownership sentinel = %q, want %q", sentinel, "1000:1000\n")
	}

	// Stage A must have run as root; Stage B and every other exec as 1000:1000.
	assertUsers := func() {
		t.Helper()
		execs := snapshotExecs(f)
		var sawStageARoot, sawStageBUnpriv bool
		for _, ex := range execs {
			switch {
			case ex.User == sandboxRootUserSpec:
				if ownershipFixupExec(ex) {
					sawStageARoot = true
				} else if firewallNftExec(ex) {
					// runs strictly inside the isolated ratchet-fw-* sidecar
				} else {
					t.Errorf("unexpected root exec: %v", ex.Cmd)
				}
			case ex.User == sandboxUserSpec:
				if _, ok := bootstrapSetupExec(ex); ok {
					sawStageBUnpriv = true
				}
			default:
				t.Errorf("unexpected exec user %q: %v", ex.User, ex.Cmd)
			}
		}
		if !sawStageARoot {
			t.Error("Stage A ownership fixup did not run as root")
		}
		if !sawStageBUnpriv {
			t.Error("Stage B bootstrap did not run as unprivileged user")
		}
	}
	assertUsers()

	// Bot/file/terminal execs must all stay unprivileged.
	if _, err := m.RunBash(ctx, model.BashRequest{Pod: pod, Command: "echo hi", WaitSeconds: 5}); err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	if err := m.WriteFile(ctx, pod, "/workspace/a.txt", "x"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := m.WriteWorkspaceFile(ctx, pod, "/workspace/b.txt", strings.NewReader("y")); err != nil {
		t.Fatalf("WriteWorkspaceFile: %v", err)
	}
	if _, err := m.ListWorkspaceDir(ctx, pod, "/workspace"); err != nil {
		t.Fatalf("ListWorkspaceDir: %v", err)
	}
	if err := m.ExportWorkspace7z(ctx, pod, nil, io.Discard); err != nil {
		t.Fatalf("ExportWorkspace7z: %v", err)
	}
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("archive"), nil); err != nil {
		t.Fatalf("ImportWorkspace7z: %v", err)
	}
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "", 24, 80, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("ServePodTerminal: %v", err)
	}
	if _, err := m.PodTerminalActive(ctx, pod); err != nil {
		t.Fatalf("PodTerminalActive: %v", err)
	}

	// Re-assert across the whole lifecycle: the only root execs are the
	// (idempotent, re-run on import) ownership fixups.
	assertUsers()
}

func TestEncryptedPodNoRootExecInPod(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &fakeKeyring{deks: map[string][]byte{"pod-secret": bytes.Repeat([]byte{0xab}, 32)}}
	m.SetKeyring(kr)
	ctx := context.Background()

	pod := testPod("secret")
	pod.Encrypted = true

	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.mu.Lock()
	c := f.containers["ratchet-pod-secret"]
	if c == nil {
		f.mu.Unlock()
		t.Fatal("container not created")
	}
	if c.user != sandboxUserSpec {
		t.Errorf("container user = %q, want %q", c.user, sandboxUserSpec)
	}
	_, marker := f.fs[ownershipMarker]
	f.mu.Unlock()
	if marker {
		t.Fatal("encrypted Pod must not get the ownership fixup's marker")
	}

	// Backlog #103: no root exec runs in the Pod container. The only root
	// execs are the firewall sidecar's and cryptmount's, in the crypt helper.
	mounts := 0
	f.mu.Lock()
	for _, ex := range f.execs {
		switch {
		case strings.Contains(rootExecScript(ex.cfg), cryptmountScript):
			if ex.container.name != PodCryptHelperName(pod) {
				t.Errorf("cryptmount exec in %s", ex.container.name)
			}
			if strings.Contains(" "+strings.Join(ex.cfg.Cmd, " ")+" ", " sh mount ") {
				mounts++
			}
		case ex.cfg.User == sandboxRootUserSpec && firewallNftExec(ex.cfg):
			// runs strictly inside the isolated ratchet-fw-* sidecar
		case ex.cfg.User == sandboxRootUserSpec:
			t.Errorf("unexpected root exec in %s: %v", ex.container.name, ex.cfg.Cmd)
		case ex.cfg.User == sandboxUserSpec:
			if ex.container.name != PodContainerName(pod) {
				t.Errorf("unprivileged exec outside the Pod: %s %v", ex.container.name, ex.cfg.Cmd)
			}
		default:
			t.Errorf("unexpected exec user %q: %v", ex.cfg.User, ex.cfg.Cmd)
		}
	}
	f.mu.Unlock()
	if mounts != 1 {
		t.Fatalf("cryptmount mount execs = %d, want 1", mounts)
	}

	// A bot/file exec after the mount must be unprivileged.
	if err := m.WriteFile(ctx, pod, "/workspace/x.txt", "hi"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for _, ex := range snapshotExecs(f) {
		if ex.User != sandboxUserSpec && ex.User != sandboxRootUserSpec {
			t.Errorf("unexpected exec user %q: %v", ex.User, ex.Cmd)
		}
	}
}

func TestLegacyRootContainerRecreatedOnEnsure(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("legacy")
	ctx := context.Background()

	// Seed a running legacy container with no Config.User (pre-upgrade root).
	f.mu.Lock()
	legacy := &fakeContainer{
		id:      "legacy-cid",
		name:    "ratchet-pod-legacy",
		image:   "ratchet-sandbox:latest",
		running: true,
	}
	f.containers["ratchet-pod-legacy"] = legacy
	f.byID["legacy-cid"] = legacy
	f.mu.Unlock()

	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	f.mu.Lock()
	c := f.containers["ratchet-pod-legacy"]
	if c == nil {
		f.mu.Unlock()
		t.Fatal("replacement container not created")
	}
	replaced := c.id != "legacy-cid"
	user := c.user
	f.mu.Unlock()
	if !replaced {
		t.Error("legacy root container was not removed and recreated")
	}
	if user != sandboxUserSpec {
		t.Errorf("replacement container user = %q, want %q", user, sandboxUserSpec)
	}
}

func TestSecretInspectAndWrite0600(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()

	// 1. Preflight a missing path reports MISSING (writable, not existing).
	info, err := m.InspectSecretTarget(ctx, pod, "/workspace/.env")
	if err != nil {
		t.Fatalf("InspectSecretTarget missing: %v", err)
	}
	if info.Exists || info.IsDir || info.IsRegular || info.Size != 0 {
		t.Fatalf("unexpected missing info: %+v", info)
	}
	if !info.Writable {
		t.Fatalf("missing target under writable /workspace should be writable: %+v", info)
	}

	// 2. Preflight an existing directory reports DIR.
	f.mu.Lock()
	f.dirs["/workspace/secrets"] = true
	f.mu.Unlock()
	info, err = m.InspectSecretTarget(ctx, pod, "/workspace/secrets")
	if err != nil {
		t.Fatalf("InspectSecretTarget dir: %v", err)
	}
	if !info.Exists || !info.IsDir || info.IsRegular {
		t.Fatalf("expected directory info, got %+v", info)
	}

	// 3. Preflight an existing regular file reports FILE + size.
	f.setFS("/workspace/token.txt", "old")
	info, err = m.InspectSecretTarget(ctx, pod, "/workspace/token.txt")
	if err != nil {
		t.Fatalf("InspectSecretTarget file: %v", err)
	}
	if !info.Exists || !info.IsRegular || info.IsDir || info.Size != 3 {
		t.Fatalf("expected regular file info, got %+v", info)
	}
	if !info.Writable {
		t.Fatalf("expected writable file info, got %+v", info)
	}

	// 4. Reserved /workspace/.ratchet path is rejected in Go before any exec.
	if _, err := m.InspectSecretTarget(ctx, pod, "/workspace/.ratchet/procs/x"); err == nil {
		t.Fatal("expected /workspace/.ratchet path rejection")
	}
	if err := m.WriteSecretBytes(ctx, pod, "/workspace/.ratchet/procs/x", []byte("secret")); err == nil {
		t.Fatal("expected /workspace/.ratchet write rejection")
	}

	// 5. Write secret bytes atomically with mode 0600.
	secret := []byte("dop_v1_SUPER_SECRET_TOKEN_999")
	if err := m.WriteSecretBytes(ctx, pod, "/workspace/.env", secret); err != nil {
		t.Fatalf("WriteSecretBytes: %v", err)
	}
	if got := f.getFS("/workspace/.env"); got != string(secret) {
		t.Fatalf("written secret = %q, want %q", got, string(secret))
	}
	if got := f.getMode("/workspace/.env"); got != "0600" {
		t.Fatalf("written secret mode = %q, want 0600", got)
	}

	// 6. The secret must never appear in any exec Cmd or Env.
	for _, ex := range snapshotExecs(f) {
		for _, c := range ex.Cmd {
			if strings.Contains(c, string(secret)) {
				t.Fatalf("secret leaked into exec Cmd: %v", ex.Cmd)
			}
		}
		for _, env := range ex.Env {
			if strings.Contains(env, string(secret)) {
				t.Fatalf("secret leaked into exec Env: %q", env)
			}
		}
	}

	// 7. Locked encrypted Pod fails closed for both operations without booting.
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
	lockedPod := model.Pod{ID: "pod-enc", Slug: "enc", Encrypted: true}
	if _, err := m.InspectSecretTarget(ctx, lockedPod, "/workspace/.env"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("expected ErrPodLocked from InspectSecretTarget, got %v", err)
	}
	if err := m.WriteSecretBytes(ctx, lockedPod, "/workspace/.env", secret); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("expected ErrPodLocked from WriteSecretBytes, got %v", err)
	}
	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-enc"]
	f.mu.Unlock()
	if booted {
		t.Fatal("locked Pod must not be booted")
	}
}

func TestDockerDemuxReaderStreaming(t *testing.T) {
	frame := func(buf *bytes.Buffer, streamType byte, data []byte) {
		hdr := make([]byte, 8)
		hdr[0] = streamType
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(data)))
		buf.Write(hdr)
		buf.Write(data)
	}

	var raw bytes.Buffer
	frame(&raw, 1, []byte("hello"))
	frame(&raw, 2, []byte("oops"))
	frame(&raw, 1, []byte(" world"))
	frame(&raw, 0, []byte("ignored-stdin-echo"))
	frame(&raw, 1, []byte("!"))

	var stderr bytes.Buffer
	d := newDockerDemuxReader(&raw, func(b []byte) { stderr.Write(b) })
	out, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != "hello world!" {
		t.Errorf("stdout = %q, want %q", string(out), "hello world!")
	}
	if stderr.String() != "oops" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "oops")
	}
}

func TestDockerDemuxReaderPartialReads(t *testing.T) {
	var raw bytes.Buffer
	big := bytes.Repeat([]byte("A"), 100*1024) // 100 KiB stdout, larger than any Read buffer
	frame := func(streamType byte, data []byte) {
		hdr := make([]byte, 8)
		hdr[0] = streamType
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(data)))
		raw.Write(hdr)
		raw.Write(data)
	}
	frame(1, big)
	frame(2, []byte("log line"))
	frame(1, []byte("tail"))

	var stderr bytes.Buffer
	d := newDockerDemuxReader(&raw, func(b []byte) { stderr.Write(b) })

	var got bytes.Buffer
	buf := make([]byte, 7) // intentionally tiny + non-aligned
	for {
		n, err := d.Read(buf)
		got.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if got.Len() != len(big)+len("tail") {
		t.Fatalf("stdout len = %d, want %d", got.Len(), len(big)+len("tail"))
	}
	if !bytes.Equal(got.Bytes(), append(append([]byte(nil), big...), []byte("tail")...)) {
		t.Fatal("stdout content mismatch across partial reads")
	}
	if stderr.String() != "log line" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "log line")
	}
}

func TestDockerDemuxReaderOversizedFrame(t *testing.T) {
	var raw bytes.Buffer
	hdr := make([]byte, 8)
	hdr[0] = 1 // stdout
	binary.BigEndian.PutUint32(hdr[4:8], uint32(maxDockerDemuxFrame)+1)
	raw.Write(hdr)

	d := newDockerDemuxReader(&raw, nil)
	buf := make([]byte, 1024)
	if _, err := d.Read(buf); err == nil {
		t.Fatal("expected an error for an oversized demux frame header")
	} else if !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnsurePodRunning(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	ctx := context.Background()

	// Unencrypted sleeping Pod boots and returns a container ID.
	pod := testPod("ssh-boot")
	cid, err := m.EnsurePodRunning(ctx, pod)
	if err != nil {
		t.Fatalf("EnsurePodRunning: %v", err)
	}
	if cid == "" {
		t.Fatal("expected non-empty container id")
	}

	// Locked encrypted Pod (no keyring) fails closed without booting.
	enc := testPod("ssh-locked")
	enc.Encrypted = true
	enc.EncryptedDEK = "sealed"
	if _, err := m.EnsurePodRunning(ctx, enc); err != model.ErrPodLocked {
		t.Fatalf("expected ErrPodLocked, got %v", err)
	}
}

func TestServePodSSHExecConfig(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	keys := []string{"ssh-ed25519 AAAA key1", "ssh-rsa AAAA key2"}
	sess, err := m.ServePodSSH(context.Background(), testPod("ssh-exec"), keys)
	if err != nil {
		t.Fatalf("ServePodSSH: %v", err)
	}
	if sess == nil {
		t.Fatal("nil session")
	}
	defer func() {
		_ = sess.Close()
		_ = sess.Wait()
	}()

	execs := snapshotExecs(f)
	var sshd *ExecConfig
	for i := range execs {
		if len(execs[i].Cmd) >= 3 && strings.Contains(execs[i].Cmd[2], "exec /usr/sbin/sshd -i") {
			sshd = &execs[i]
			break
		}
	}
	if sshd == nil {
		t.Fatal("sshd exec not found")
	}
	if sshd.Tty {
		t.Error("sshd exec must use Tty:false")
	}
	if sshd.User != "1000:1000" {
		t.Errorf("sshd exec User = %q, want 1000:1000", sshd.User)
	}
	if !sshd.AttachStdin || !sshd.AttachStdout || !sshd.AttachStderr {
		t.Errorf("sshd exec must attach stdin/stdout/stderr: %+v", sshd)
	}
	if !containsEnv(sshd.Env, "HOME=/workspace/home") {
		t.Errorf("sshd exec missing HOME env: %v", sshd.Env)
	}
	if !containsEnv(sshd.Env, "RATCHET_SSH_AUTHORIZED_KEYS="+strings.Join(keys, "\n")) {
		t.Errorf("sshd exec missing RATCHET_SSH_AUTHORIZED_KEYS env: %v", sshd.Env)
	}
}

func TestSSHSessionStdinWritesRawUnframedBytes(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	const (
		clientBanner = "SSH-2.0-OpenSSH_10.6\r\n"
		serverBanner = "SSH-2.0-OpenSSH_9.6\r\n"
		extraPacket  = "\x00\x00\x00\x0c\x0a\x14payload!"
	)

	gotBannerCh := make(chan []byte, 1)
	gotRestCh := make(chan []byte, 1)
	handlerErrCh := make(chan error, 1)

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		if len(cfg.Cmd) != 3 || cfg.Cmd[2] != sshdScript {
			return false
		}
		// Emit a stderr diagnostic frame (stream 2) and the server SSH banner on
		// stdout (stream 1) to verify demultiplexing keeps stderr out of Stdout().
		if framer, ok := stdout.(*fakeStdoutFramer); ok {
			framer.mu.Lock()
			writeStreamFrame(framer.w, 2, []byte("debug1: sshd inetd session started\n"))
			_ = framer.w.Flush()
			framer.mu.Unlock()
		}
		if _, err := stdout.Write([]byte(serverBanner)); err != nil {
			handlerErrCh <- fmt.Errorf("write server banner: %w", err)
			return true
		}

		// Read the exact client banner length from raw stdin as a real Docker or
		// Podman daemon delivers it to `sshd -i`. If the client prefixed an 8-byte
		// stream header, gotBanner[0] would be 0x00 instead of 'S'.
		gotBanner := make([]byte, len(clientBanner))
		if _, err := io.ReadFull(stdin, gotBanner); err != nil {
			handlerErrCh <- fmt.Errorf("read client banner: %w", err)
			return true
		}
		gotBannerCh <- gotBanner

		rest, err := io.ReadAll(stdin)
		if err != nil {
			handlerErrCh <- fmt.Errorf("read remaining stdin: %w", err)
			return true
		}
		gotRestCh <- rest

		// Half-closing client stdin must still allow sshd's final stdout bytes through.
		_, _ = stdout.Write([]byte("EOF-ACK"))
		handlerErrCh <- nil
		return true
	}
	f.mu.Unlock()

	sess, err := m.ServePodSSH(context.Background(), testPod("ssh-raw-stdin"), []string{"ssh-ed25519 AAAA key1"})
	if err != nil {
		t.Fatalf("ServePodSSH: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = sess.Wait()
	}()

	n, err := sess.Stdin().Write([]byte(clientBanner))
	if err != nil || n != len(clientBanner) {
		t.Fatalf("Stdin().Write(clientBanner) = (%d, %v), want (%d, nil)", n, err, len(clientBanner))
	}

	select {
	case got := <-gotBannerCh:
		if len(got) == 0 || got[0] != 'S' {
			t.Fatalf("first byte delivered to sshd stdin = 0x%02x (full=%x), want 'S' (0x53) with zero 8-byte header", got[0], got)
		}
		if string(got) != clientBanner {
			t.Fatalf("sshd stdin banner = %q (%x), want exact raw %q", string(got), got, clientBanner)
		}
	case err := <-handlerErrCh:
		t.Fatalf("streamHandler failed reading banner: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake daemon to receive raw SSH banner")
	}

	gotServerBanner := make([]byte, len(serverBanner))
	if _, err := io.ReadFull(sess.Stdout(), gotServerBanner); err != nil {
		t.Fatalf("read server banner from Stdout(): %v", err)
	}
	if string(gotServerBanner) != serverBanner {
		t.Fatalf("Stdout() banner = %q, want %q", string(gotServerBanner), serverBanner)
	}

	if _, err := sess.Stdin().Write([]byte(extraPacket)); err != nil {
		t.Fatalf("Stdin().Write(extraPacket): %v", err)
	}
	if err := sess.Stdin().Close(); err != nil {
		t.Fatalf("Stdin().Close(): %v", err)
	}
	if _, err := sess.Stdin().Write([]byte("after-close")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Stdin().Write after Close err = %v, want net.ErrClosed", err)
	}

	select {
	case rest := <-gotRestCh:
		if !bytes.Equal(rest, []byte(extraPacket)) {
			t.Fatalf("remaining sshd stdin = %x, want exact raw %x", rest, []byte(extraPacket))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stdin EOF after Stdin().Close()")
	}

	ack, err := io.ReadAll(sess.Stdout())
	if err != nil {
		t.Fatalf("read final stdout after stdin half-close: %v", err)
	}
	if string(ack) != "EOF-ACK" {
		t.Fatalf("final stdout = %q, want %q", string(ack), "EOF-ACK")
	}
	if herr := <-handlerErrCh; herr != nil {
		t.Fatalf("streamHandler error: %v", herr)
	}
}

type partialCloseWriteConn struct {
	net.Conn
	mu          sync.Mutex
	maxChunk    int
	buf         bytes.Buffer
	closeWrites int
}

func (c *partialCloseWriteConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) > c.maxChunk && c.maxChunk > 0 {
		p = p[:c.maxChunk]
	}
	return c.buf.Write(p)
}

func (c *partialCloseWriteConn) CloseWrite() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeWrites++
	return nil
}

func (c *partialCloseWriteConn) Close() error { return nil }

func TestDockerStdinPartialWritesConcurrencyAndClose(t *testing.T) {
	stub := &partialCloseWriteConn{maxChunk: 3}
	w := &dockerStdin{conn: stub}

	const workers = 8
	var messages []string
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		msg := fmt.Sprintf("SSH-PACKET-%02d-ABCDEFGHIJ\n", i)
		messages = append(messages, msg)
		wg.Add(1)
		go func(m string) {
			defer wg.Done()
			n, err := w.Write([]byte(m))
			if err != nil || n != len(m) {
				t.Errorf("Write(%q) = (%d, %v), want (%d, nil)", m, n, err, len(m))
			}
		}(msg)
	}
	wg.Wait()

	stub.mu.Lock()
	raw := stub.buf.String()
	stub.mu.Unlock()

	wantLen := 0
	for _, m := range messages {
		wantLen += len(m)
		if !strings.Contains(raw, m) {
			t.Fatalf("serialized output %q missing atomic write %q", raw, m)
		}
	}
	if len(raw) != wantLen {
		t.Fatalf("raw written len = %d, want %d (must contain zero framing bytes)", len(raw), wantLen)
	}

	// Empty write before Close is a no-op; Close triggers CloseWrite once;
	// subsequent writes (empty or non-empty) return net.ErrClosed.
	if n, err := w.Write(nil); err != nil || n != 0 {
		t.Fatalf("Write(nil) before Close = (%d, %v), want (0, nil)", n, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close(): %v", err)
	}
	stub.mu.Lock()
	cw := stub.closeWrites
	stub.mu.Unlock()
	if cw != 1 {
		t.Fatalf("CloseWrite count = %d, want 1", cw)
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Write after Close err = %v, want net.ErrClosed", err)
	}
	if _, err := w.Write(nil); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Write(nil) after Close err = %v, want net.ErrClosed", err)
	}

	// Verify execStream.Close() unblocks an in-flight blocked Stdin().Write without deadlocking.
	c1, c2 := net.Pipe()
	defer c2.Close()
	pr, pw := io.Pipe()
	defer pw.Close()
	es := &execStream{
		conn:   c1,
		stdin:  &dockerStdin{conn: c1},
		stdout: pr,
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := es.Stdin().Write([]byte("blocked-on-unbuffered-pipe"))
		writeDone <- err
	}()
	// Give the goroutine a moment to enter c1.Write under w.mu.Lock().
	time.Sleep(20 * time.Millisecond)
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- es.Close()
	}()
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("execStream.Close() deadlocked while Stdin().Write was blocked")
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked Write to fail when execStream closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked Stdin().Write did not return after execStream.Close()")
	}
}

func TestSSHDScriptBootstrapStreamCleanliness(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found")
	}

	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	authKeysPath := filepath.Join(tmpDir, "ratchet-ssh-authkeys")
	fakeSSHD := filepath.Join(tmpDir, "fake-sshd")

	// fake-sshd stands in for /usr/sbin/sshd -i: it emits a prefix followed by
	// every byte still waiting on its stdin, so any stray stdout emitted before
	// exec or any stdin consumed before exec is caught immediately.
	fakeSSHDScript := "#!" + shPath + "\nprintf 'SSHD:'\nexec cat\n"
	if err := os.WriteFile(fakeSSHD, []byte(fakeSSHDScript), 0o755); err != nil {
		t.Fatalf("write fake-sshd: %v", err)
	}

	script := strings.ReplaceAll(sshdScript, "/usr/sbin/sshd", fakeSSHD)
	script = strings.ReplaceAll(script, "/workspace/home", homeDir)
	script = strings.ReplaceAll(script, "/tmp/ratchet-ssh-authkeys", authKeysPath)

	const banner = "SSH-2.0-OpenSSH_10.6\r\n"
	const authKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@host"

	// Run twice: first boot generates the Ed25519 host key via ssh-keygen;
	// second boot reuses the existing host key.
	for round := 1; round <= 2; round++ {
		cmd := exec.Command(shPath, "-c", script)
		cmd.Env = append(os.Environ(),
			"HOME="+homeDir,
			"RATCHET_SSH_AUTHORIZED_KEYS="+authKey,
		)
		cmd.Stdin = strings.NewReader(banner)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("round %d sshdScript failed: %v (stderr=%q)", round, err, stderr.String())
		}
		if stdout.String() != "SSHD:"+banner {
			t.Fatalf("round %d stdout = %q, want exact %q (stderr=%q)", round, stdout.String(), "SSHD:"+banner, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("round %d unexpected stderr = %q", round, stderr.String())
		}
	}

	hostKeyInfo, err := os.Stat(filepath.Join(homeDir, ".ssh", "ratchet_host_ed25519_key"))
	if err != nil {
		t.Fatalf("stat generated host key: %v", err)
	}
	if perm := hostKeyInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("host key mode = %04o, want 0600", perm)
	}
	akBytes, err := os.ReadFile(authKeysPath)
	if err != nil {
		t.Fatalf("read authorized_keys: %v", err)
	}
	if string(akBytes) != authKey+"\n" {
		t.Errorf("authorized_keys = %q, want %q", string(akBytes), authKey+"\n")
	}
}

func TestPodHostname(t *testing.T) {
	rfc1123Label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

	cases := []struct {
		name string
		pod  model.Pod
		want string
	}{
		{
			name: "normal slug",
			pod:  model.Pod{ID: "pod-1", Slug: "python", DisplayName: "Python Lab"},
			want: "python",
		},
		{
			name: "uppercase spaces and punctuation in slug",
			pod:  model.Pod{ID: "pod-2", Slug: "My Cool_Pod!!", DisplayName: "Ignored"},
			want: "my-cool-pod",
		},
		{
			name: "leading trailing and repeated hyphens",
			pod:  model.Pod{ID: "pod-3", Slug: "---Foo---Bar---"},
			want: "foo-bar",
		},
		{
			name: "dots and slashes collapsed to single hyphen",
			pod:  model.Pod{ID: "pod-4", Slug: "api.v2 / prod__1"},
			want: "api-v2-prod-1",
		},
		{
			name: "single char slug",
			pod:  model.Pod{ID: "pod-5", Slug: "A"},
			want: "a",
		},
		{
			name: "unicode-only slug falls back to DisplayName",
			pod:  model.Pod{ID: "pod-6", Slug: "日本語🚀", DisplayName: "My Cool_Pod!!"},
			want: "my-cool-pod",
		},
		{
			name: "punctuation-only slug and unicode-only DisplayName falls back to ID",
			pod:  model.Pod{ID: "POD_abc-99", Slug: "!!!", DisplayName: "日本語"},
			want: "pod-abc-99",
		},
		{
			name: "all candidates empty or non-ASCII falls back to pod",
			pod:  model.Pod{ID: "---", Slug: "🚀", DisplayName: "日本語"},
			want: "pod",
		},
		{
			name: "empty pod falls back to pod",
			pod:  model.Pod{},
			want: "pod",
		},
		{
			name: "exact 63-char slug preserved",
			pod:  model.Pod{Slug: strings.Repeat("a", 63)},
			want: strings.Repeat("a", 63),
		},
		{
			name: "over 63-char slug truncated to 63 chars",
			pod:  model.Pod{Slug: strings.Repeat("a", 70)},
			want: strings.Repeat("a", 63),
		},
		{
			name: "over 63-char slug with hyphen at byte 63 re-trims trailing hyphen",
			pod:  model.Pod{Slug: strings.Repeat("a", 62) + "-beta"},
			want: strings.Repeat("a", 62),
		},
		{
			name: "over 63-char slug with punctuation run at byte 63 re-trims trailing hyphen",
			pod:  model.Pod{Slug: strings.Repeat("x", 62) + "___tail"},
			want: strings.Repeat("x", 62),
		},
		{
			name: "multi-tenant pod uses clean slug without tenant hash",
			pod:  model.Pod{ID: "pod-alice-1", OwnerUserID: "u-alice", Slug: "webapp", DisplayName: "Web App"},
			want: "webapp",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := PodHostname(tc.pod)
			if got != tc.want {
				t.Fatalf("PodHostname(%+v) = %q, want %q", tc.pod, got, tc.want)
			}
			if !rfc1123Label.MatchString(got) {
				t.Fatalf("PodHostname(%+v) = %q is not a valid RFC 1123 label", tc.pod, got)
			}
		})
	}
}

func TestCreateContainerHostname(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/containers/create" {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			bodies = append(bodies, body)
			id := fmt.Sprintf("cid-%d", len(bodies))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		t.Fatalf("NewDockerClient: %v", err)
	}
	ctx := context.Background()

	// 1. Non-empty Hostname is included in the JSON request body.
	if _, err := dc.CreateContainer(ctx, "ratchet-pod-python", ContainerCreateConfig{
		Image:    "ratchet-sandbox:latest",
		Hostname: "python",
	}); err != nil {
		t.Fatalf("CreateContainer with hostname: %v", err)
	}

	// 2. Empty Hostname is omitted from the JSON request body.
	if _, err := dc.CreateContainer(ctx, "ratchet-pod-default", ContainerCreateConfig{
		Image: "ratchet-sandbox:latest",
	}); err != nil {
		t.Fatalf("CreateContainer without hostname: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("captured %d create requests, want 2", len(bodies))
	}
	if got, ok := bodies[0]["Hostname"]; !ok || got != "python" {
		t.Fatalf("first CreateContainer Hostname = %v (present=%v), want %q", got, ok, "python")
	}
	if got, ok := bodies[1]["Hostname"]; ok {
		t.Fatalf("second CreateContainer unexpectedly included Hostname=%v when empty", got)
	}
}

func TestEnsurePodResourcesSetsHostname(t *testing.T) {
	mgr, fake := newTestManager(t, "", nil)
	ctx := context.Background()

	cases := []struct {
		name    string
		pod     model.Pod
		want    string
		offline bool
	}{
		{
			name: "slug (standard mode sets hostname on ratchet-fw netns owner)",
			pod:  model.Pod{ID: "pod-h1", Slug: "python", DisplayName: "Python"},
			want: "python",
		},
		{
			name: "fallback to sanitized DisplayName",
			pod:  model.Pod{ID: "pod-h2", Slug: "日本語", DisplayName: "My Cool_Pod!!"},
			want: "my-cool-pod",
		},
		{
			name: "multi-tenant pod keeps clean hostname",
			pod:  model.Pod{ID: "pod-h3", OwnerUserID: "u-alice", Slug: "webapp", DisplayName: "Alice Webapp"},
			want: "webapp",
		},
		{
			name: "offline mode sets hostname directly on ratchet-pod",
			pod: model.Pod{
				ID:           "pod-h4",
				Slug:         "airgap",
				DisplayName:  "Airgap",
				EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline},
			},
			want:    "airgap",
			offline: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := mgr.EnsurePodResources(ctx, tc.pod); err != nil {
				t.Fatalf("EnsurePodResources: %v", err)
			}
			cname := PodContainerName(tc.pod)
			fwName := PodFirewallContainerName(tc.pod)
			fake.mu.Lock()
			c := fake.containers[cname]
			fw := fake.containers[fwName]
			fake.mu.Unlock()
			if c == nil {
				t.Fatalf("container %q not created", cname)
			}
			if tc.offline {
				if fw != nil {
					t.Fatalf("unexpected firewall sidecar %q in offline mode", fwName)
				}
				if c.hostname != tc.want {
					t.Fatalf("offline container %q hostname = %q, want %q", cname, c.hostname, tc.want)
				}
			} else {
				if fw == nil {
					t.Fatalf("firewall sidecar %q not created", fwName)
				}
				if fw.hostname != tc.want {
					t.Fatalf("firewall sidecar %q hostname = %q, want %q", fwName, fw.hostname, tc.want)
				}
				if c.hostname != "" {
					t.Fatalf("pod container %q sharing container:%s netns must omit Hostname, got %q", cname, fw.id, c.hostname)
				}
			}
		})
	}
}

func TestSandboxDockerfileIncludesBasicUnixAndNetworkingTools(t *testing.T) {
	// Extract standalone package lines from non-comment apt-get install blocks
	// so short names like "file" or "zip" cannot match comments or unrelated lines.
	installed := map[string]int{}
	inAptInstall := false
	for _, raw := range strings.Split(EmbeddedSandboxDockerfile, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "apt-get install") {
			inAptInstall = strings.HasSuffix(line, "\\")
			continue
		}
		if !inAptInstall {
			continue
		}
		if strings.HasPrefix(line, "&&") {
			inAptInstall = false
			continue
		}
		pkg := strings.TrimSpace(strings.TrimSuffix(line, "\\"))
		if pkg != "" {
			installed[pkg]++
		}
		if !strings.HasSuffix(line, "\\") {
			inAptInstall = false
		}
	}

	required := []string{
		// Networking & Firewall
		"nftables",
		"iputils-ping",
		"netcat-openbsd",
		"traceroute",
		"wget",
		"rsync",
		// Everyday CLI / diagnostics / archives / editors
		"less",
		"file",
		"tree",
		"lsof",
		"psmisc",
		"unzip",
		"zip",
		"xz-utils",
		"zstd",
		"sqlite3",
		"openssl",
		"nano",
		"vim-tiny",
	}
	for _, pkg := range required {
		if installed[pkg] == 0 {
			t.Errorf("sandbox Dockerfile missing required apt package %q", pkg)
		}
	}
	for pkg, count := range installed {
		if count > 1 {
			t.Errorf("sandbox Dockerfile lists apt package %q %d times; deduplicate", pkg, count)
		}
	}
}

// fakeCryptExec is one cryptmount exec seen by the fake engine.
type fakeCryptExec struct {
	helper string // the helper container's name
	cmd    []string
	env    []string
	stdin  string
}

// runCryptmount imitates cryptmount in a crypt helper: "mount" marks the Pod
// container the helper joined (PidMode) as mounted with the key from stdin,
// "check" reports whether it is, "umount" unmounts it.
func (f *fakeDocker) runCryptmount(cmd, env []string, stdin []byte, c *fakeContainer) (string, string, int) {
	f.mu.Lock()
	hook, blk := f.cryptMountHook, f.cryptUmountBlock
	f.mu.Unlock()
	if len(cmd) >= 2 && cmd[1] == "mount" && hook != nil {
		hook()
	}
	if len(cmd) >= 2 && cmd[1] == "umount" && blk != nil {
		<-blk
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cryptExecs = append(f.cryptExecs, fakeCryptExec{helper: c.name, cmd: append([]string(nil), cmd...), env: append([]string(nil), env...), stdin: string(stdin)})
	var pod *fakeContainer
	if target, ok := strings.CutPrefix(c.pidMode, "container:"); ok {
		pod = f.lookup(target)
	}
	if len(cmd) < 2 {
		return "", "usage", 2
	}
	switch cmd[1] {
	case "mount":
		if f.cryptMountFail != "" {
			return "", "cryptmount mount: " + f.cryptMountFail, 1
		}
		if pod == nil || !pod.running {
			return "", "cryptmount mount: no Pod", 1
		}
		if strings.TrimSpace(string(stdin)) == "" {
			return "", "cryptmount mount: empty volume key", 1
		}
		if f.gocryptfsNoMount {
			return "mounted /workspace\n", "", 0
		}
		pod.gocryptfsMounted = true
		pod.gocryptfsStdin = strings.TrimSpace(string(stdin))
		return "mounted /workspace\n", "", 0
	case "check":
		if pod != nil && pod.running && pod.gocryptfsMounted && c.running {
			return "", "", 0
		}
		return "", "cryptmount check: not mounted", 1
	case "umount":
		if pod != nil {
			pod.gocryptfsMounted = false
		}
		return "", "", 0
	}
	return "", "usage", 2
}

// has reports whether a container named name exists.
func (f *fakeDocker) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name] != nil
}

// runUserFile emulates userFileScript (readUserFile) over the fake fs: the
// size line, then the content (at most n bytes, or exit 6 in exact mode when
// it is longer); exit 1 when missing, 45 for a directory.
func (f *fakeDocker) runUserFile(mode, path, n, ws string) (string, string, int) {
	max, _ := strconv.Atoi(n)
	f.mu.Lock()
	content, ok := f.fs[path]
	isDir := f.dirs[path]
	f.mu.Unlock()
	if isDir && !ok {
		return "", "", 45
	}
	if !ok {
		return "", "", 1
	}
	head := strconv.Itoa(len(content)) + "\n"
	if len(content) > max {
		if mode == "exact" {
			return head, "", 6
		}
		content = content[:max]
	}
	return head + content, "", 0
}

// runProcFile emulates procFileScript (readProcFile) over the fake fs: a
// regular file read from its head or tail, at most n bytes; exit 1 when
// missing.
func (f *fakeDocker) runProcFile(mode, path, n string) (string, string, int) {
	max, _ := strconv.Atoi(n)
	f.mu.Lock()
	content, ok := f.fs[path]
	f.mu.Unlock()
	if !ok {
		return "", "", 1
	}
	if len(content) > max {
		if mode == "tail" {
			content = content[len(content)-max:]
		} else {
			content = content[:max]
		}
	}
	return content, "", 0
}

// TestSecretInspectExistingFileAndFileParent (#122): the preflight walks
// ancestors from dst's parent, so an existing file at dst is FILE while an
// existing file used as a parent component is refused with exit 44.
func TestSecretInspectExistingFileAndFileParent(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	f.setFS("/workspace/sub/token.txt", "abcde")
	f.mu.Lock()
	f.dirs["/workspace/sub"] = true
	f.mu.Unlock()

	info, err := m.InspectSecretTarget(ctx, pod, "/workspace/sub/token.txt")
	if err != nil {
		t.Fatalf("existing file: %v", err)
	}
	if !info.Exists || !info.IsRegular || info.IsDir || !info.Writable || info.Size != 5 {
		t.Fatalf("existing file: %+v", info)
	}
	if err := m.WriteSecretBytes(ctx, pod, "/workspace/sub/token.txt", []byte("new")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	for _, p := range []string{"/workspace/sub/token.txt/x", "/workspace/sub/token.txt/x/y"} {
		if _, err := m.InspectSecretTarget(ctx, pod, p); err == nil || !strings.Contains(err.Error(), "existing non-directory") {
			t.Fatalf("%s: got %v, want non-directory refusal", p, err)
		}
	}
}

// TestSecretPathRefusesControlCharacters (#123 N1): the scripts' $(dirname)
// and $(basename) strip trailing newlines, so a secret path with a control
// character is refused in Go before any exec: "/workspace/nlfile\n" can no
// longer be inspected as missing and then overwrite /workspace/nlfile.
func TestSecretPathRefusesControlCharacters(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("infra")
	ctx := context.Background()
	f.setFS("/workspace/nlfile", "keep")
	for _, p := range []string{
		"/workspace/nlfile\n",
		"/workspace/nl\nfile",
		"/workspace/dir\n/x",
		"/workspace/tab\tfile",
		"/workspace/cr\r",
		"/workspace/esc\x1b[0m",
		"/workspace/del\x7f",
	} {
		if _, err := m.InspectSecretTarget(ctx, pod, p); err == nil || !strings.Contains(err.Error(), "control character") {
			t.Fatalf("inspect %q: %v, want control character refusal", p, err)
		}
		if err := m.WriteSecretBytes(ctx, pod, p, []byte("secret")); err == nil || !strings.Contains(err.Error(), "control character") {
			t.Fatalf("write %q: %v, want control character refusal", p, err)
		}
	}
	f.mu.Lock()
	got := f.fs["/workspace/nlfile"]
	f.mu.Unlock()
	if got != "keep" {
		t.Fatalf("/workspace/nlfile = %q after refused writes", got)
	}
	// Printable non-ASCII is still a valid name.
	if _, err := m.InspectSecretTarget(ctx, pod, "/workspace/clé.txt"); err != nil {
		t.Fatalf("inspect non-ASCII name: %v", err)
	}
}
