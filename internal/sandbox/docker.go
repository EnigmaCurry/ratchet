package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/sshconn"
)

// Sentinel errors returned by the Docker client for common HTTP statuses.
var (
	ErrNotFound = errors.New("docker: not found")
	ErrConflict = errors.New("docker: conflict")
)

// DockerError is an HTTP-level error returned by the Docker Engine API.
type DockerError struct {
	Status  int
	Message string

	// notMissing is that the answer does not say that what was asked for is missing, though it
	// may say so of another container (missingFrom). It is then no ErrNotFound.
	notMissing bool
}

func (e *DockerError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("docker: HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("docker: HTTP %d", e.Status)
}

// Is reports whether e matches the given sentinel by status code.
//
// Podman can answer a container removal racing an exec operation with a 500
// whose body still names the missing container ("retrieving exec session ...
// from container ...: no container with ID ... found in database: no such
// container") where Docker answers a clean 404. Such a 500 is a not-found in
// substance — the container is gone — so errors.Is maps it to ErrNotFound as
// well; a 500 that does not name a missing container (an engine failure, or
// a different exec teardown race) stays a plain error.
func (e *DockerError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound ||
			(e.Status == http.StatusInternalServerError && !e.notMissing &&
				strings.Contains(strings.ToLower(e.Message), "no such container"))
	case ErrConflict:
		return e.Status == http.StatusConflict
	}
	return false
}

// inspected is the error of inspecting name, which has id if the engine did describe it.
// container is that name is one of a container.
//
// ErrNotFound is only an answer that name itself is not there: a 404, or for a container
// Podman's 500 (DockerError.Is) if that names it. The 500 can be about another container, one
// that it depends on. And an answer without an id describes nothing: what has no labels in it
// must not be taken for unlabelled.
func inspected(err error, name, id string, container bool) error {
	var answer *DockerError
	switch {
	case err == nil && id == "":
		return fmt.Errorf("docker: the engine's answer about %q does not describe it", name)
	case errors.As(err, &answer) && answer.Status != http.StatusNotFound && !(container && saysMissing(answer.Message, name)):
		return &DockerError{Status: answer.Status, Message: answer.Message, notMissing: true}
	case errors.Is(err, ErrNotFound):
		return ErrNotFound
	}
	return err
}

// saysMissing reports whether message, a Podman error, says that the container name (or id) is
// missing: it is named from the last "no container with" on, or anywhere if that is not there.
func saysMissing(message, name string) bool {
	message, name = strings.ToLower(message), strings.ToLower(name)
	if i := strings.LastIndex(message, "no container with"); i >= 0 {
		message = message[i:]
	}
	return slices.Contains(strings.FieldsFunc(message, func(r rune) bool {
		return !('a' <= r && r <= 'z' || '0' <= r && r <= '9' || strings.ContainsRune("_.-", r))
	}), name)
}

// hostCPUsError is that the engine makes no container with more CPUs than its host has, in
// words for the Pod's user. refused is its answer, if it was asked.
type hostCPUsError struct {
	cpus    float64
	host    string
	refused error
}

func (e *hostCPUsError) Error() string {
	return fmt.Sprintf("the Pod's limit of %v CPUs is more than the %s of the container host; set a lower one in the Pod's settings", e.cpus, e.host)
}

func (e *hostCPUsError) Unwrap() error { return e.refused }

// hostCPUs is in Docker's answer to a container with more CPUs than there are. Podman
// takes any number.
var hostCPUs = regexp.MustCompile(`(?i)range of cpus is from .* only (\d+) cpus? available`)

// asHostCPUsError returns err, the engine's answer to a container of a Pod with this limit,
// as a *hostCPUsError if it is one. That is only for what checkHostCPUs could not tell before.
func asHostCPUsError(err error, cpus float64) error {
	var refused *DockerError
	if errors.As(err, &refused) {
		if host := hostCPUs.FindStringSubmatch(refused.Message); host != nil {
			return &hostCPUsError{cpus: cpus, host: host[1], refused: refused}
		}
	}
	return err
}

// ExecConfig configures an exec instance created against a container.
type ExecConfig struct {
	AttachStdout bool
	AttachStderr bool
	AttachStdin  bool
	Tty          bool
	Env          []string
	WorkingDir   string
	Cmd          []string
	User         string

	// rootSentinel is the line a rootShellExec or probeShellExec script
	// prints on stdout when it succeeds (checkRootExec, probeSucceeded). It
	// is part of Cmd, so the engine and the container see it; that is
	// harmless, since knowing it does not let anyone write to the exec's
	// stdout. It is not a field of the engine's exec request.
	rootSentinel string
}

// ContainerInspect mirrors the subset of Docker's container inspect payload we use.
type ContainerInspect struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"` // the image ID the container was created from
	State struct {
		Running   bool   `json:"Running"`
		Status    string `json:"Status"`
		StartedAt string `json:"StartedAt"` // of this run
	} `json:"State"`
	Config struct {
		Image    string            `json:"Image"`
		Hostname string            `json:"Hostname"`
		User     string            `json:"User"`
		Labels   map[string]string `json:"Labels"`
		Env      []string          `json:"Env"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode    string   `json:"NetworkMode"`
		PidMode        string   `json:"PidMode"`
		CapAdd         []string `json:"CapAdd"`
		CapDrop        []string `json:"CapDrop"`
		SecurityOpt    []string `json:"SecurityOpt"`
		ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
		Memory         int64    `json:"Memory"`
		MemorySwap     int64    `json:"MemorySwap"`
		NanoCPUs       int64    `json:"NanoCpus"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Gateway     string `json:"Gateway"`
		IPv6Gateway string `json:"IPv6Gateway"`
		Networks    map[string]struct {
			NetworkID   string `json:"NetworkID"`
			Gateway     string `json:"Gateway"`
			IPv6Gateway string `json:"IPv6Gateway"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// ContainerCreateConfig carries the body for POST /containers/create.
type ContainerCreateConfig struct {
	Image      string
	Hostname   string
	Env        []string
	WorkingDir string
	// Entrypoint, when non-empty, replaces the image's ENTRYPOINT (and with it
	// the image's default CMD); Cmd then supplies its arguments.
	Entrypoint []string
	Cmd        []string
	User       string
	Labels     map[string]string
	HostConfig HostConfig
}

// DeviceMapping maps a host device into a container (e.g. /dev/fuse for gocryptfs).
type DeviceMapping struct {
	PathOnHost        string `json:"PathOnHost"`
	PathInContainer   string `json:"PathInContainer"`
	CgroupPermissions string `json:"CgroupPermissions"`
}

// HostConfig is the subset of Docker's HostConfig we set.
type HostConfig struct {
	Init        bool
	NetworkMode string
	// PidMode, when set (e.g. "container:<id>"), joins another container's
	// PID namespace.
	PidMode        string
	Binds          []string
	CapAdd         []string
	CapDrop        []string
	ReadonlyRootfs bool
	Devices        []DeviceMapping
	SecurityOpt    []string
	Memory         int64 // bytes; 0 = unlimited
	MemorySwap     int64 // bytes; 0 = Docker default
	NanoCPUs       int64 // 1e-9 CPU units; 0 = unlimited
	AutoRemove     bool  // remove the container when its main process exits
	// Tmpfs mounts tmpfs at each path with the given mount options.
	Tmpfs map[string]string
	// ShmSize is the size of /dev/shm in bytes; 0 = engine default.
	ShmSize int64
	// PidsLimit bounds the number of PIDs in the container (cgroup pids.max);
	// 0 = engine default.
	PidsLimit int64
}

// ContainerResourcesUpdate carries live cgroup resource updates for POST /containers/{id}/update.
type ContainerResourcesUpdate struct {
	Memory     int64
	MemorySwap int64
	NanoCPUs   int64
	// CPUPeriod and CPUQuota express a CPU limit as a CFS quota over a period
	// (both in microseconds). Podman 6.2.1 silently ignores NanoCpus on
	// /update but honors CpuPeriod+CpuQuota (deriving NanoCpus from them), so
	// the Podman path sends these instead. 0 = omit.
	CPUPeriod int64
	CPUQuota  int64
}

// ContainerTopResponse mirrors Docker's container top payload.
type ContainerTopResponse struct {
	Titles    []string   `json:"Titles"`
	Processes [][]string `json:"Processes"`
}

// ContainerStatsResponse mirrors the subset of Docker's one-shot container
// stats payload used for live CPU/RAM telemetry.
type ContainerStatsResponse struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// ExecInspect mirrors the subset of Docker's exec inspect payload we use.
type ExecInspect struct {
	ID       string `json:"ID"`
	Running  bool   `json:"Running"`
	ExitCode int    `json:"ExitCode"`
	Pid      int    `json:"Pid"` // the engine's, not the one in the container
}

// DockerClient is a minimal pure-Go Docker Engine HTTP client supporting
// unix://, tcp://, http(s):// and ssh:// (docker system dial-stdio) hosts.
type DockerClient struct {
	scheme    string // http or https (used to build URLs and wrap TLS)
	host      string // Host header / URL host
	dialer    func(ctx context.Context, network, addr string) (net.Conn, error)
	transport *http.Transport
	httpc     *http.Client

	// instanceLabels are merged into every container, volume and network
	// this client creates (ratchet.instance=<id>), so each create path
	// carries the instance label without having to remember it.
	instanceLabels map[string]string

	lateMu sync.Mutex
	late   map[chan struct{}]string // creates given up and not answered yet: resource name

	updates chan struct{} // has an element for each open UpdateContainerResources request
}

// withInstanceLabels returns labels plus the client's instance labels (which
// win), or labels unchanged when there are none.
func (c *DockerClient) withInstanceLabels(labels map[string]string) map[string]string {
	if len(c.instanceLabels) == 0 {
		return labels
	}
	out := make(map[string]string, len(labels)+len(c.instanceLabels))
	for k, v := range labels {
		out[k] = v
	}
	for k, v := range c.instanceLabels {
		out[k] = v
	}
	return out
}

// NewDockerClient builds a client from a DockerHost value.
func NewDockerClient(host string) (*DockerClient, error) {
	c := &DockerClient{updates: make(chan struct{}, maxOpenUpdates)}
	tr := &http.Transport{
		// Docker Engine speaks HTTP/1.1; disable HTTP/2 (ALPN) so hijacked
		// upgrade requests always behave like the moby client expects.
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	}

	switch {
	case strings.HasPrefix(host, "unix://"):
		sockPath := strings.TrimPrefix(host, "unix://")
		if sockPath == "" {
			return nil, fmt.Errorf("docker: empty unix socket path")
		}
		c.scheme = "http"
		c.host = "docker"
		c.dialer = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
		}

	case strings.HasPrefix(host, "tcp://"):
		c.scheme = "http"
		c.host = strings.TrimPrefix(host, "tcp://")
		if c.host == "" {
			return nil, fmt.Errorf("docker: empty tcp address")
		}

	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		u, err := url.Parse(host)
		if err != nil {
			return nil, fmt.Errorf("docker: parse host %q: %w", host, err)
		}
		if u.Host == "" {
			return nil, fmt.Errorf("docker: host %q missing host", host)
		}
		c.scheme = u.Scheme
		c.host = u.Host

	case strings.HasPrefix(host, "ssh://"):
		u, err := url.Parse(host)
		if err != nil {
			return nil, fmt.Errorf("docker: parse ssh host %q: %w", host, err)
		}
		if u.Hostname() == "" {
			return nil, fmt.Errorf("docker: ssh host %q missing hostname", host)
		}
		target := u.Hostname()
		if u.User != nil && u.User.Username() != "" {
			target = u.User.Username() + "@" + target
		}
		port := u.Port()
		c.scheme = "http"
		c.host = "docker"
		c.dialer = sshDialer(target, port)

	default:
		return nil, fmt.Errorf("docker: unsupported host %q", host)
	}

	if c.dialer != nil {
		tr.DialContext = c.dialer
	}
	c.transport = tr
	// The engine redirects nothing, and a request to create a container has the Pod's env.
	c.httpc = &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		return fmt.Errorf("docker: the engine redirects to %s://%s: nothing is sent there", req.URL.Scheme, req.URL.Host)
	}}
	return c, nil
}

// sshDialer returns a DialContext that bridges the Docker Engine API over an
// SSH remote docker host using `docker system dial-stdio`.
//
// Note: ctx only covers starting ssh, intentionally, because
// http.Transport pools and reuses net.Conn across multiple HTTP requests after
// the originating request's context finishes; closing the connection ends ssh.
func sshDialer(target, port string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15"}
		if port != "" {
			args = append(args, "-p", port)
		}
		args = append(args, "-T", "--", target, "docker", "system", "dial-stdio")

		return sshconn.Dial(ctx, "docker", "docker", args...)
	}
}

// dial opens a raw connection to the Docker host (with TLS when scheme=https).
func (c *DockerClient) dial(ctx context.Context) (net.Conn, error) {
	var conn net.Conn
	var err error
	if c.dialer != nil {
		conn, err = c.dialer(ctx, "tcp", c.host)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", c.host)
	}
	if err != nil {
		return nil, err
	}
	if c.scheme == "https" {
		hostname := c.host
		if h, _, e := net.SplitHostPort(c.host); e == nil {
			hostname = h
		}
		tconn := tls.Client(conn, &tls.Config{ServerName: hostname})
		if err := tconn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tconn
	}
	return conn, nil
}

// url builds a request URL for the given API path and query.
func (c *DockerClient) url(path string, query url.Values) string {
	u := url.URL{Scheme: c.scheme, Host: c.host, Path: path}
	if query != nil {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

// queryTimeout bounds a request that only asks the engine something, for a caller that
// would wait for ever. A variable for tests.
var queryTimeout = 30 * time.Second

// doJSON performs a JSON request, decoding a JSON response into out when
// provided. On a 4xx/5xx response it returns a *DockerError. A GET ends after
// queryTimeout.
func (c *DockerClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) (int, error) {
	if method == http.MethodGet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, queryTimeout)
		defer cancel()
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, query), r)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return resp.StatusCode, &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return resp.StatusCode, err
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return resp.StatusCode, nil
}

// createGrace is how long the caller of a create or start is made to wait for it once
// it gave it up; lateCreateLimit is how long the request then goes on without it.
// Variables for tests.
var (
	createGrace     = 30 * time.Second
	lateCreateLimit = time.Hour
)

// finishRequest sends the request of a create, or of a container's start, with do.
// Cancelling ctx does not cut it off: the engine would finish it unseen, after the
// removal that the cancel made way for, and leave what it created behind. So the
// caller goes on holding its lock until the engine has answered. A create that succeeds
// after the cancel is a success; the caller's next request fails.
//
// An engine that hangs keeps the caller only for createGrace. The request then goes on
// alone, and lateCreates tells who removes the resource name that it is still to come.
// do must not touch what its caller reads after an error.
func (c *DockerClient) finishRequest(ctx context.Context, name string, do func(ctx context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	var err error
	go func() {
		defer cancel()
		err = do(cctx)
		c.lateMu.Lock()
		defer c.lateMu.Unlock()
		close(done)
		delete(c.late, done)
	}()
	grace, gaveUp := createGrace, make(chan struct{})
	defer context.AfterFunc(ctx, func() { time.AfterFunc(grace, func() { close(gaveUp) }) })()
	select {
	case <-done:
		return err
	case <-gaveUp:
	}
	c.lateMu.Lock()
	defer c.lateMu.Unlock()
	select {
	case <-done: // just now
		return err
	default:
	}
	if c.late == nil {
		c.late = map[chan struct{}]string{}
	}
	c.late[done] = name
	time.AfterFunc(lateCreateLimit, cancel)
	return ctx.Err()
}

// lateCreates returns, for the resources with these names, the creates that their
// callers gave up and the engine has not answered yet: each channel is closed when it
// has.
func (c *DockerClient) lateCreates(names ...string) (late []<-chan struct{}) {
	c.lateMu.Lock()
	defer c.lateMu.Unlock()
	for done, name := range c.late {
		if slices.Contains(names, name) {
			late = append(late, done)
		}
	}
	return late
}

// CreateVolume ensures a named volume exists (idempotent on 409 Conflict),
// creating it with labels plus the instance labels. An existing volume keeps
// the labels it was created with (engines cannot relabel a volume).
func (c *DockerClient) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	body := map[string]any{"Name": name}
	if l := c.withInstanceLabels(labels); len(l) > 0 {
		body["Labels"] = l
	}
	err := c.finishRequest(ctx, name, func(ctx context.Context) error {
		_, err := c.doJSON(ctx, http.MethodPost, "/volumes/create", nil, body, nil)
		return err
	})
	if errors.Is(err, ErrConflict) {
		return nil
	}
	return err
}

// VolumeInspect mirrors the subset of Docker's volume inspect payload we use.
type VolumeInspect struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint"`
	Labels     map[string]string `json:"Labels"`
}

// InspectVolume inspects a named volume, or returns ErrNotFound. It never
// creates the volume.
func (c *DockerClient) InspectVolume(ctx context.Context, name string) (*VolumeInspect, error) {
	var out VolumeInspect
	_, err := c.doJSON(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil, nil, &out)
	if err := inspected(err, name, out.Name, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// NetworkInspect mirrors the subset of Docker's network inspect payload we use.
type NetworkInspect struct {
	ID       string            `json:"Id"`
	Name     string            `json:"Name"`
	Driver   string            `json:"Driver"`
	Internal bool              `json:"Internal"`
	Labels   map[string]string `json:"Labels"`
	IPAM     struct {
		Config []struct {
			Subnet  string `json:"Subnet"`
			Gateway string `json:"Gateway"`
		} `json:"Config"`
	} `json:"IPAM"`
}

// InspectNetwork returns the network metadata or ErrNotFound.
func (c *DockerClient) InspectNetwork(ctx context.Context, name string) (*NetworkInspect, error) {
	var out NetworkInspect
	_, err := c.doJSON(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil, &out)
	if err := inspected(err, name, out.ID, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateNetwork creates a non-internal network with the given driver and labels.
func (c *DockerClient) CreateNetwork(ctx context.Context, name, driver string, labels map[string]string) error {
	return c.CreateNetworkWithOptions(ctx, name, driver, false, labels)
}

// CreateNetworkWithOptions creates a network with the given driver, internal
// air-gap mode, and labels.
func (c *DockerClient) CreateNetworkWithOptions(ctx context.Context, name, driver string, internal bool, labels map[string]string) error {
	body := map[string]any{
		"Name":   name,
		"Driver": driver,
		"Labels": c.withInstanceLabels(labels),
	}
	if internal {
		body["Internal"] = true
	}
	return c.finishRequest(ctx, name, func(ctx context.Context) error {
		_, err := c.doJSON(ctx, http.MethodPost, "/networks/create", nil, body, nil)
		return err
	})
}

// PullImage pulls an image, discarding the JSON progress stream.
func (c *DockerClient) PullImage(ctx context.Context, image string) error {
	q := url.Values{}
	q.Set("fromImage", image)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/images/create", q), nil)
	if err != nil {
		return err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// BuildImage streams a tar build context containing a Dockerfile to
// POST /build?t=<tag>&rm=true&forcerm=true, invoking onLog for each non-blank
// NDJSON stream/status line and returning an error on HTTP errors or build
// stream error frames.
func (c *DockerClient) BuildImage(ctx context.Context, tag string, tarContext io.Reader, onLog func(line string)) error {
	u := url.URL{
		Scheme:   c.scheme,
		Host:     c.host,
		Path:     "/build",
		RawQuery: "t=" + url.QueryEscape(tag) + "&rm=true&forcerm=true",
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), tarContext)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")

	resp, err := c.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		detail := strings.TrimSpace(string(raw))
		msg := `docker-socket-proxy returned 403 Forbidden on POST /build: enable BUILD=1 on docker-socket-proxy (set BUILD: "1" in deploy/docker-compose.yml)`
		if detail != "" {
			msg += " (" + detail + ")"
		}
		return &DockerError{Status: http.StatusForbidden, Message: msg}
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		rawLine := strings.TrimSpace(scanner.Text())
		if rawLine == "" {
			continue
		}
		var ev struct {
			Stream      string `json:"stream"`
			Status      string `json:"status"`
			ID          string `json:"id"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := json.Unmarshal([]byte(rawLine), &ev); err != nil {
			return fmt.Errorf("docker build %q: decode stream: %w", tag, err)
		}
		if ev.Stream != "" {
			for _, sub := range strings.Split(ev.Stream, "\n") {
				sub = strings.TrimRight(sub, "\r")
				if strings.TrimSpace(sub) != "" && onLog != nil {
					onLog(sub)
				}
			}
		} else if st := strings.TrimSpace(ev.Status); st != "" && onLog != nil {
			if id := strings.TrimSpace(ev.ID); id != "" {
				onLog(id + ": " + st)
			} else {
				onLog(st)
			}
		}
		errMsg := strings.TrimSpace(ev.Error)
		if errMsg == "" {
			errMsg = strings.TrimSpace(ev.ErrorDetail.Message)
		}
		if errMsg != "" {
			return fmt.Errorf("docker build %q: %s", tag, errMsg)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("docker build %q: read stream: %w", tag, err)
	}
	return nil
}

// ImageInspect is the subset of `GET /images/<name>/json` Ratchet reads.
type ImageInspect struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
	Config   struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	// RootFS.Layers are the image's layer diff IDs, base layers first.
	RootFS struct {
		Layers []string `json:"Layers"`
	} `json:"RootFS"`
}

// ImageSummary is one entry of `GET /images/json`.
type ImageSummary struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
}

// ContainerSummary is the subset of a container list entry we use.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"` // each with a leading slash
	Labels map[string]string `json:"Labels"`
}

// ListRunningContainers lists the engine's running containers, whoever made them.
func (c *DockerClient) ListRunningContainers(ctx context.Context) ([]ContainerSummary, error) {
	q := url.Values{}
	q.Set("filters", `{"status":["running"]}`)
	var out []ContainerSummary
	if _, err := c.doJSON(ctx, http.MethodGet, "/containers/json", q, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListImages lists the engine's images (`GET /images/json`).
func (c *DockerClient) ListImages(ctx context.Context) ([]ImageSummary, error) {
	var out []ImageSummary
	if _, err := c.doJSON(ctx, http.MethodGet, "/images/json", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// InspectImage inspects an image by tag or ID, or returns ErrNotFound. The
// reference is path-escaped in the raw URL (matching RemoveImage) so slashes,
// '?' and '#' in a tag or digest never break URL parsing.
func (c *DockerClient) InspectImage(ctx context.Context, image string) (*ImageInspect, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	u := url.URL{
		Scheme:  c.scheme,
		Host:    c.host,
		Path:    "/images/" + image + "/json",
		RawPath: "/images/" + url.PathEscape(image) + "/json",
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, ErrNotFound
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return nil, inspected(&DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}, image, "", false)
	}
	var out ImageInspect
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := inspected(nil, image, out.ID, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveImage deletes a Docker image by tag or ID (`DELETE /images/<image>`),
// treating 404 Not Found as nil.
func (c *DockerClient) RemoveImage(ctx context.Context, image string, force bool) error {
	u := url.URL{
		Scheme:  c.scheme,
		Host:    c.host,
		Path:    "/images/" + image,
		RawPath: "/images/" + url.PathEscape(image),
	}
	if force {
		q := url.Values{}
		q.Set("force", "true")
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// InspectContainer inspects a container by name or id, or returns ErrNotFound.
func (c *DockerClient) InspectContainer(ctx context.Context, nameOrID string) (*ContainerInspect, error) {
	var out ContainerInspect
	_, err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(nameOrID)+"/json", nil, nil, &out)
	if err := inspected(err, nameOrID, out.ID, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateContainer creates a named container, returning its id.
func (c *DockerClient) CreateContainer(ctx context.Context, name string, cfg ContainerCreateConfig) (string, error) {
	hc := map[string]any{
		"Init":        cfg.HostConfig.Init,
		"NetworkMode": cfg.HostConfig.NetworkMode,
		"Binds":       cfg.HostConfig.Binds,
	}
	if cfg.HostConfig.PidMode != "" {
		hc["PidMode"] = cfg.HostConfig.PidMode
	}
	if len(cfg.HostConfig.CapAdd) > 0 {
		hc["CapAdd"] = cfg.HostConfig.CapAdd
	}
	if len(cfg.HostConfig.CapDrop) > 0 {
		hc["CapDrop"] = cfg.HostConfig.CapDrop
	}
	if cfg.HostConfig.ReadonlyRootfs {
		hc["ReadonlyRootfs"] = true
	}
	if cfg.HostConfig.AutoRemove {
		hc["AutoRemove"] = true
	}
	if len(cfg.HostConfig.Tmpfs) > 0 {
		hc["Tmpfs"] = cfg.HostConfig.Tmpfs
	}
	if cfg.HostConfig.ShmSize > 0 {
		hc["ShmSize"] = cfg.HostConfig.ShmSize
	}
	if cfg.HostConfig.PidsLimit > 0 {
		hc["PidsLimit"] = cfg.HostConfig.PidsLimit
	}
	if len(cfg.HostConfig.Devices) > 0 {
		hc["Devices"] = cfg.HostConfig.Devices
	}
	if len(cfg.HostConfig.SecurityOpt) > 0 {
		hc["SecurityOpt"] = cfg.HostConfig.SecurityOpt
	}
	if cfg.HostConfig.Memory > 0 {
		hc["Memory"] = cfg.HostConfig.Memory
		if cfg.HostConfig.MemorySwap != 0 {
			hc["MemorySwap"] = cfg.HostConfig.MemorySwap
		}
	}
	if cfg.HostConfig.NanoCPUs > 0 {
		hc["NanoCpus"] = cfg.HostConfig.NanoCPUs
	}
	body := map[string]any{
		"Image":      cfg.Image,
		"Env":        cfg.Env,
		"WorkingDir": cfg.WorkingDir,
		"Cmd":        cfg.Cmd,
		"HostConfig": hc,
	}
	if cfg.Hostname != "" {
		body["Hostname"] = cfg.Hostname
	}
	if len(cfg.Entrypoint) > 0 {
		body["Entrypoint"] = cfg.Entrypoint
	}
	labels := map[string]string{podContainerLabel: ""} // not to be had from the image
	maps.Copy(labels, c.withInstanceLabels(cfg.Labels))
	body["Labels"] = labels
	if cfg.User != "" {
		body["User"] = cfg.User
	}
	var out struct {
		ID string `json:"Id"`
	}
	q := url.Values{}
	q.Set("name", name)
	err := c.finishRequest(ctx, name, func(ctx context.Context) error {
		_, err := c.doJSON(ctx, http.MethodPost, "/containers/create", q, body, &out)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", ErrNotFound
		}
		if errors.Is(err, ErrConflict) {
			return "", ErrConflict
		}
		return "", err
	}
	return out.ID, nil
}

// StartContainer starts a container by id or name.
func (c *DockerClient) StartContainer(ctx context.Context, id string) error {
	return c.finishRequest(ctx, id, func(ctx context.Context) error {
		_, err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
		return err
	})
}

// engineAnswer is what became of a request that goes on without its caller.
type engineAnswer struct {
	cancel context.CancelFunc // ends the request, for one whose outcome matters no more
	done   chan struct{}      // closed when the request has ended, so the rest may be read
	err    error
	ended  time.Time
}

// brokenSettle is for how long an engine is taken to be still at work on a request after
// the connection broke, which leaves its answer unknown. A variable for tests.
var brokenSettle = 30 * time.Second

// over reports whether the engine does nothing more for the request.
func (a *engineAnswer) over() bool {
	select {
	case <-a.done:
	default:
		return false
	}
	var answered *DockerError
	return a.err == nil || errors.As(a.err, &answered) || time.Since(a.ended) >= brokenSettle
}

// maxOpenUpdates is how many UpdateContainerResources requests can be open together, given
// up or not. An engine answers one in milliseconds; one that hangs on them would else
// collect them for as long as lateCreateLimit.
const maxOpenUpdates = 16

// updateSlotWait is how long another update waits for one of those to end. A variable for
// tests.
var updateSlotWait = 5 * time.Second

// errUpdateOpen is that a change of a container's caps was not sent because the engine has
// yet to answer earlier ones.
var errUpdateOpen = errors.New("the container engine has not answered an earlier change of limits yet; try again later, or stop the Pod first")

// noSlotWaitKey is set in a context whose update is not to wait for one of the open ones to
// end.
type noSlotWaitKey struct{}

// updateSlot takes the place of one more update, until release.
func (c *DockerClient) updateSlot(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release = func() { <-c.updates }
	select {
	case c.updates <- struct{}{}:
		return release, nil
	default:
	}
	if ctx.Value(noSlotWaitKey{}) != nil {
		return nil, errUpdateOpen
	}
	timer := time.NewTimer(updateSlotWait)
	defer timer.Stop()
	select {
	case c.updates <- struct{}{}:
		return release, nil
	case <-timer.C:
		return nil, errUpdateOpen
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// UpdateContainerResources updates CPU/memory cgroup limits on an existing container. When
// ctx ends it returns at once, but the request goes on (for lateCreateLimit at most): the
// engine can still carry it out, and late tells when it no longer will. late is nil if the
// engine answered, or was not asked: errUpdateOpen if too many are open.
func (c *DockerClient) UpdateContainerResources(ctx context.Context, id string, res ContainerResourcesUpdate) (late *engineAnswer, err error) {
	body := map[string]any{}
	if res.Memory > 0 {
		body["Memory"] = res.Memory
		if res.MemorySwap != 0 {
			body["MemorySwap"] = res.MemorySwap
		}
	}
	if res.NanoCPUs > 0 {
		body["NanoCpus"] = res.NanoCPUs
	}
	if res.CPUPeriod > 0 {
		body["CpuPeriod"] = res.CPUPeriod
	}
	if res.CPUQuota > 0 {
		body["CpuQuota"] = res.CPUQuota
	}
	if len(body) == 0 {
		return nil, nil
	}
	release, err := c.updateSlot(ctx)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lateCreateLimit)
	a := &engineAnswer{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer cancel()
		_, a.err = c.doJSON(rctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/update", nil, body, nil)
		a.ended = time.Now()
		release()
		close(a.done)
	}()
	select {
	case <-a.done:
		if a.over() {
			return nil, a.err
		}
		return a, a.err
	case <-ctx.Done():
		return a, ctx.Err()
	}
}

// goneLookTimeout bounds the look of RemoveContainer. A variable for tests.
var goneLookTimeout = 5 * time.Second

// RemoveContainer removes a container, optionally forcing it. One that is not there is no
// error. Podman's 500 "no such container" (DockerError.Is) can name the id of the one that was
// asked for by its name, or another container, and that one is still there then: one
// look tells, and if the engine does not say in it that the container is gone, that is an error.
func (c *DockerClient) RemoveContainer(ctx context.Context, id string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	status, err := c.doJSON(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), q, nil, nil)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if status == http.StatusNotFound {
		return nil // already gone
	}
	lctx, cancel := context.WithTimeout(ctx, goneLookTimeout)
	defer cancel()
	_, lerr := c.InspectContainer(lctx, id)
	if errors.Is(lerr, ErrNotFound) {
		return nil
	}
	var answer *DockerError
	if errors.As(err, &answer) {
		err = &DockerError{Status: answer.Status, Message: answer.Message, notMissing: true}
	}
	if lerr != nil {
		return fmt.Errorf("%w; whether the container is still there: %v", err, lerr)
	}
	return err
}

// RemoveVolume removes a named volume.
func (c *DockerClient) RemoveVolume(ctx context.Context, name string) error {
	_, err := c.doJSON(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
	return err
}

// RemoveNetwork removes a named network.
func (c *DockerClient) RemoveNetwork(ctx context.Context, name string) error {
	_, err := c.doJSON(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil, nil, nil)
	return err
}

// ContainerTop lists processes inside a container.
func (c *DockerClient) ContainerTop(ctx context.Context, id string) (*ContainerTopResponse, error) {
	var out ContainerTopResponse
	_, err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/top", nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ContainerStatsOneShot fetches a single non-streaming stats snapshot.
func (c *DockerClient) ContainerStatsOneShot(ctx context.Context, id string) (*ContainerStatsResponse, error) {
	q := url.Values{}
	q.Set("stream", "false")
	q.Set("one-shot", "true")
	var out ContainerStatsResponse
	_, err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/stats", q, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateExec creates an exec instance and returns its id.
func (c *DockerClient) CreateExec(ctx context.Context, containerID string, cfg ExecConfig) (string, error) {
	body := map[string]any{
		"AttachStdout": cfg.AttachStdout,
		"AttachStderr": cfg.AttachStderr,
		"AttachStdin":  cfg.AttachStdin,
		"Cmd":          cfg.Cmd,
		"Tty":          cfg.Tty,
	}
	if cfg.Env != nil {
		body["Env"] = cfg.Env
	}
	if cfg.WorkingDir != "" {
		body["WorkingDir"] = cfg.WorkingDir
	}
	if cfg.User != "" {
		body["User"] = cfg.User
	}
	var out struct {
		ID string `json:"Id"`
	}
	_, err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", nil, body, &out)
	if err != nil {
		return "", err
	}
	return out.ID, nil
}

// StartExecDetached starts an exec without attaching (Detach=true).
func (c *DockerClient) StartExecDetached(ctx context.Context, execID string) error {
	_, err := c.doJSON(ctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/start", nil, map[string]any{
		"Detach": true,
		"Tty":    false,
	}, nil)
	return err
}

// InspectExec returns an exec's running state and exit code.
func (c *DockerClient) InspectExec(ctx context.Context, execID string) (*ExecInspect, error) {
	var out ExecInspect
	_, err := c.doJSON(ctx, http.MethodGet, "/exec/"+url.PathEscape(execID)+"/json", nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ResizeExec resizes the PTY of a running TTY exec. rows is clamped to 1..500
// (default 24) and cols to 1..1000 (default 80).
func (c *DockerClient) ResizeExec(ctx context.Context, execID string, rows, cols int) error {
	if rows < 1 {
		rows = 24
	}
	if rows > 500 {
		rows = 500
	}
	if cols < 1 {
		cols = 80
	}
	if cols > 1000 {
		cols = 1000
	}
	q := url.Values{}
	q.Set("h", strconv.Itoa(rows))
	q.Set("w", strconv.Itoa(cols))
	status, err := c.doJSON(ctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/resize", q, nil, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusNoContent {
		return &DockerError{Status: status}
	}
	return nil
}

// StartExecTTY starts a Tty exec attached over a hijacked TCP-upgrade connection.
// Because Docker streams raw, unframed terminal bytes (no multiplexed headers)
// for Tty execs, stdout is copied directly from the connection. It returns the
// process exit code obtained from a follow-up exec inspect.
func (c *DockerClient) StartExecTTY(ctx context.Context, execID string, onReady func(), stdin io.Reader, stdout io.Writer) (exitCode int, err error) {
	if stdout == nil {
		stdout = io.Discard
	}

	conn, err := c.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// Close the connection when ctx ends, from now on: an engine that never
	// answers the request (or its headers) must not hold the caller, which
	// may have a Pod's lock, past its deadline.
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatch()

	body := []byte(`{"Detach":false,"Tty":true}`)
	path := "/exec/" + url.PathEscape(execID) + "/start"

	bw := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(bw, "POST %s HTTP/1.1\r\nHost: %s\r\n", path, c.host); err != nil {
		return 0, err
	}
	bw.WriteString("Content-Type: application/json\r\n")
	bw.WriteString("Connection: Upgrade\r\n")
	bw.WriteString("Upgrade: tcp\r\n")
	if _, err := fmt.Fprintf(bw, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return 0, err
	}
	if _, err := bw.Write(body); err != nil {
		return 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, err
	}

	br := bufio.NewReader(conn)
	status, header, err := readResponseHeader(br)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, err
	}
	if status != http.StatusSwitchingProtocols && status != http.StatusOK {
		var msg []byte
		if cl := header.Get("Content-Length"); cl != "" {
			if n, e := strconv.Atoi(cl); e == nil && n > 0 && n <= 1<<20 {
				msg = make([]byte, n)
				_, _ = io.ReadFull(br, msg)
			}
		}
		return 0, &DockerError{Status: status, Message: strings.TrimSpace(string(msg))}
	}

	if onReady != nil {
		onReady()
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, br)
		readDone <- err
	}()

	if stdin != nil {
		go func() {
			_, _ = io.Copy(conn, stdin)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}()
	}

	readErr := <-readDone
	stopWatch()

	// Inspect with a fresh 3s background context so that even a cancelled
	// request context can still retrieve the exit code cleanly.
	inspCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	insp, inspErr := c.InspectExec(inspCtx, execID)

	if readErr != nil && !errors.Is(readErr, io.EOF) {
		if ctx.Err() != nil {
			return 0, nil
		}
		return 0, readErr
	}
	if inspErr != nil {
		if ctx.Err() != nil {
			return 0, nil
		}
		return 0, inspErr
	}
	return insp.ExitCode, nil
}

// StartExecAttached starts an exec attached, optionally streaming stdin, and
// demultiplexes the Docker 8-byte framed stream into stdout/stderr. It returns
// the process exit code obtained from a follow-up exec inspect.
//
// The output is bounded (backlog #112): many execs run tools or read paths
// the bot controls, so none may grow the server's memory without limit.
// Past execStdoutMax bytes of stdout the exec is cut off and fails with
// errExecOutputTooLarge; stderr past execStderrMax is dropped.
func (c *DockerClient) StartExecAttached(ctx context.Context, execID string, stdin io.Reader) (stdout, stderr []byte, exitCode int, err error) {
	return c.startExecWatched(ctx, execID, stdin, nil)
}

// startExecWatched is StartExecAttached for who wants the stdout also as it comes: watch, if
// not nil, gets it too.
func (c *DockerClient) startExecWatched(ctx context.Context, execID string, stdin io.Reader, watch io.Writer) (stdout, stderr []byte, exitCode int, err error) {
	xctx, cancel := context.WithCancel(ctx)
	defer cancel()
	so := &capBuffer{max: execStdoutMax, cut: cancel}
	se := &capBuffer{max: execStderrMax}
	var out io.Writer = so
	if watch != nil {
		out = io.MultiWriter(so, watch)
	}
	code, err := c.StartExecStream(xctx, execID, stdin, out, se)
	if so.over {
		return nil, se.buf, 0, errExecOutputTooLarge
	}
	if err != nil {
		return so.buf, se.buf, 0, err
	}
	return so.buf, se.buf, code, nil
}

// Caps of StartExecAttached's output (variables so tests can lower them).
var (
	execStdoutMax = 32 << 20
	execStderrMax = 1 << 20
)

var errExecOutputTooLarge = errors.New("sandbox: exec output exceeds its limit")

// StartExecStream starts an exec attached and streams its demultiplexed stdout
// and stderr directly into the provided writers (nil writers discard output).
// It returns the process exit code from a follow-up exec inspect. From the
// dial on, ctx ending closes the connection, so neither an engine that never
// answers the request nor a demuxStream blocked on output outlives ctx
// (cancelled HTTP requests abort in-flight exports cleanly). The error is then
// ctx's, with its cause, not that of the closed connection.
func (c *DockerClient) StartExecStream(ctx context.Context, execID string, stdin io.Reader, stdout, stderr io.Writer) (exitCode int, err error) {
	defer func() {
		var answered *DockerError
		if err == nil || ctx.Err() == nil || errors.As(err, &answered) {
			return
		}
		err = ctx.Err()
		if cause := context.Cause(ctx); !errors.Is(cause, err) {
			err = fmt.Errorf("%w: %w", err, cause)
		}
	}()
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	conn, err := c.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// Close the connection when ctx ends, from now on: an engine that never
	// answers the request (or its headers) must not hold the caller, which
	// may have a Pod's lock, past its deadline.
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatch()

	body := []byte(`{"Detach":false,"Tty":false}`)
	path := "/exec/" + url.PathEscape(execID) + "/start"

	bw := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(bw, "POST %s HTTP/1.1\r\nHost: %s\r\n", path, c.host); err != nil {
		return 0, err
	}
	bw.WriteString("Content-Type: application/json\r\n")
	bw.WriteString("Connection: Upgrade\r\n")
	bw.WriteString("Upgrade: tcp\r\n")
	if _, err := fmt.Fprintf(bw, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return 0, err
	}
	if _, err := bw.Write(body); err != nil {
		return 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, err
	}

	br := bufio.NewReader(conn)
	status, header, err := readResponseHeader(br)
	if err != nil {
		return 0, err
	}
	if status != http.StatusSwitchingProtocols && status != http.StatusOK {
		var msg []byte
		if cl := header.Get("Content-Length"); cl != "" {
			if n, e := strconv.Atoi(cl); e == nil && n > 0 && n <= 1<<20 {
				msg = make([]byte, n)
				_, _ = io.ReadFull(br, msg)
			}
		}
		return 0, &DockerError{Status: status, Message: strings.TrimSpace(string(msg))}
	}

	readDone := make(chan error, 1)
	go func() {
		readDone <- demuxStream(br, stdout, stderr)
	}()

	if stdin != nil {
		if _, err := io.Copy(conn, stdin); err != nil {
			_ = conn.Close()
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}

	readErr := <-readDone
	stopWatch()

	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return 0, readErr
	}

	insp, err := c.InspectExec(ctx, execID)
	if err != nil {
		return 0, err
	}
	return insp.ExitCode, nil
}

// execStream is a live attached non-TTY exec connection returned by
// startExecInteractive. Daemon-to-client output uses Docker's 8-byte
// multiplexed framing, so Stdout() yields demultiplexed stdout (stream type 1)
// while stderr (stream type 2) is routed out-of-band; client-to-daemon stdin
// is not framed by Docker or Podman, so Stdin() writes raw unframed bytes to
// the hijacked connection. Wait() blocks until the exec's process exits and
// returns its exit code.
type execStream struct {
	conn      net.Conn
	client    *DockerClient
	execID    string
	stdin     *dockerStdin
	stdout    io.ReadCloser
	demuxDone chan error
	closeOnce sync.Once
	closeErr  error
}

func (es *execStream) Stdin() io.WriteCloser { return es.stdin }
func (es *execStream) Stdout() io.ReadCloser { return es.stdout }

// Close closes the hijacked connection and both stream ends. Closing conn
// before acquiring stdin's write lock ensures any in-flight blocked Write
// unblocks immediately instead of deadlocking Close.
func (es *execStream) Close() error {
	es.closeOnce.Do(func() {
		_ = es.stdout.Close()
		es.closeErr = es.conn.Close()
		_ = es.stdin.Close()
	})
	return es.closeErr
}

// Wait blocks until the exec stream ends and returns the process exit code
// obtained from a follow-up exec inspect.
func (es *execStream) Wait() (int, error) {
	err := <-es.demuxDone
	inspCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	insp, inspErr := es.client.InspectExec(inspCtx, es.execID)
	if inspErr != nil {
		if err != nil {
			return 0, err
		}
		return 0, inspErr
	}
	return insp.ExitCode, err
}

// startExecInteractive starts an attached non-TTY exec over a hijacked
// connection and returns a live stream handle after the 101 upgrade. Docker
// and Podman multiplex daemon-to-client output with 8-byte stream headers
// while passing client-to-daemon stdin bytes verbatim to the container
// process: a pump goroutine demultiplexes stdout (stream 1) into Stdout() and
// routes stderr (stream 2) to onStderr (never into stdout), and Stdin() writes
// raw unframed bytes to the connection.
func (c *DockerClient) startExecInteractive(ctx context.Context, execID string, onStderr func([]byte)) (*execStream, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	// Until the upgrade, ctx ending closes the connection (an engine that
	// never answers must not hold the caller); the stream after it has its
	// own lifetime.
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatch()

	body := []byte(`{"Detach":false,"Tty":false}`)
	path := "/exec/" + url.PathEscape(execID) + "/start"

	bw := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(bw, "POST %s HTTP/1.1\r\nHost: %s\r\n", path, c.host); err != nil {
		_ = conn.Close()
		return nil, err
	}
	bw.WriteString("Content-Type: application/json\r\n")
	bw.WriteString("Connection: Upgrade\r\n")
	bw.WriteString("Upgrade: tcp\r\n")
	if _, err := fmt.Fprintf(bw, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := bw.Write(body); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	status, header, err := readResponseHeader(br)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if status != http.StatusSwitchingProtocols && status != http.StatusOK {
		var msg []byte
		if cl := header.Get("Content-Length"); cl != "" {
			if n, e := strconv.Atoi(cl); e == nil && n > 0 && n <= 1<<20 {
				msg = make([]byte, n)
				_, _ = io.ReadFull(br, msg)
			}
		}
		_ = conn.Close()
		return nil, &DockerError{Status: status, Message: strings.TrimSpace(string(msg))}
	}

	if !stopWatch() {
		// ctx ended just as the upgrade came: the watcher closed conn.
		return nil, ctx.Err()
	}

	es := &execStream{
		conn:      conn,
		client:    c,
		execID:    execID,
		stdin:     &dockerStdin{conn: conn},
		demuxDone: make(chan error, 1),
	}
	pr, pw := io.Pipe()
	es.stdout = pr

	go func() {
		d := newDockerDemuxReader(br, onStderr)
		_, err := io.Copy(pw, d)
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		es.demuxDone <- err
	}()

	return es, nil
}

// dockerStdin writes raw unframed stdin bytes to an attached non-TTY Docker
// exec connection. Docker and Podman only apply 8-byte multiplexed framing to
// daemon-to-client stdout/stderr; client-to-daemon bytes on the hijacked
// connection are delivered directly to the container process's stdin.
type dockerStdin struct {
	conn   net.Conn
	mu     sync.Mutex
	closed bool
}

func (w *dockerStdin) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, net.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for written < len(p) {
		n, err := w.conn.Write(p[written:])
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (w *dockerStdin) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if cw, ok := w.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// maxDockerDemuxFrame caps the per-frame payload size accepted by the Docker
// attach-stream demultiplexer so a malformed/oversized header can never trigger
// an unbounded allocation. 16 MiB is far above any legitimate stream frame.
const maxDockerDemuxFrame = 16 << 20

// dockerDemuxReader demultiplexes Docker's 8-byte framed attach stream. Read
// returns only stdout (stream type 1) bytes; stderr (stream type 2) is routed
// to onStderr and never mixed into the Read output. Other stream types (stdin
// echo, system) are silently dropped.
type dockerDemuxReader struct {
	r       io.Reader
	onErr   func([]byte)
	hdr     [8]byte
	pending []byte
	off     int
}

func newDockerDemuxReader(r io.Reader, onStderr func([]byte)) *dockerDemuxReader {
	return &dockerDemuxReader{r: r, onErr: onStderr}
}

func (d *dockerDemuxReader) Read(p []byte) (int, error) {
	for {
		if d.off < len(d.pending) {
			n := copy(p, d.pending[d.off:])
			d.off += n
			return n, nil
		}
		if _, err := io.ReadFull(d.r, d.hdr[:]); err != nil {
			return 0, err
		}
		size := binary.BigEndian.Uint32(d.hdr[4:8])
		if size > maxDockerDemuxFrame {
			return 0, fmt.Errorf("docker: demux frame size %d exceeds limit %d", size, maxDockerDemuxFrame)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(d.r, buf); err != nil {
			return 0, err
		}
		switch d.hdr[0] {
		case 1:
			d.pending = buf
			d.off = 0
		case 2:
			if d.onErr != nil {
				d.onErr(buf)
			}
		default:
			// stream 0 (stdin echo) and other unknown types are dropped.
		}
	}
}

// readResponseHeader parses an HTTP/1.x status line and headers.
func readResponseHeader(br *bufio.Reader) (int, http.Header, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return 0, nil, fmt.Errorf("docker: read status line: %w", err)
	}
	line = strings.TrimRight(line, "\r\n")
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return 0, nil, fmt.Errorf("docker: malformed status line %q", line)
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, nil, fmt.Errorf("docker: bad status %q: %w", parts[1], err)
	}
	header := http.Header{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return status, header, fmt.Errorf("docker: read headers: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return status, header, nil
		}
		if i := strings.IndexByte(line, ':'); i > 0 {
			header.Add(strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]))
		}
	}
}

// demuxStream parses Docker's multiplexed stream framing (8-byte header:
// streamType, 0, 0, 0, size as big-endian uint32) into stdout/stderr writers.
func demuxStream(r io.Reader, stdout, stderr io.Writer) error {
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		size := binary.BigEndian.Uint32(hdr[4:8])
		buf := make([]byte, size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		switch hdr[0] {
		case 1:
			_, _ = stdout.Write(buf)
		case 2:
			_, _ = stderr.Write(buf)
		default:
			// Unknown stream types are ignored.
		}
	}
}
