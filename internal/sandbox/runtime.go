package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
)

// RuntimeInfo captures container engine identity and host capabilities probed
// from GET /info so Ratchet adapts cleanly across Docker and rootless Podman.
type RuntimeInfo struct {
	Kind          string // "docker" or "podman"
	Rootless      bool
	CgroupVersion string // "1" or "2"
	SwapLimit     bool
	SELinux       bool
	AppArmor      bool
	ServerVersion string
	CPUs          int   // of the engine's host; 0 = unknown
	MemoryBytes   int64 // of the engine's host; 0 = unknown
	Probed        bool
	// KindKnown is whether Kind was identified (by GET /info, by the GET
	// /version fallback, or by an explicit RATCHET_CONTAINER_RUNTIME), not
	// merely assumed to be Docker after both probes failed.
	KindKnown bool
	// ProbedKind is the kind a probe (GET /info, GET /version, or the last
	// successful one) identified, before any RATCHET_CONTAINER_RUNTIME
	// override; "" when no probe has identified the engine.
	ProbedKind string
}

// DefaultDockerRuntimeInfo returns safe defaults used when GET /info is
// blocked (for example behind a minimal docker-socket-proxy without INFO=1).
func DefaultDockerRuntimeInfo() RuntimeInfo {
	return RuntimeInfo{
		Kind:          "docker",
		CgroupVersion: "2",
		SwapLimit:     true,
		AppArmor:      true,
	}
}

// IsPodman reports whether the container engine is Podman.
func (r RuntimeInfo) IsPodman() bool {
	return strings.EqualFold(strings.TrimSpace(r.Kind), "podman")
}

// UseInit reports whether HostConfig.Init should be requested on container
// create. Ratchet's sandbox image already runs tini as PID 1, and Podman's
// Init injects catatonit (which may be absent or double-wrap tini), so Init is
// kept enabled only on Docker.
func (r RuntimeInfo) UseInit() bool {
	return !r.IsPodman()
}

// EncryptedSecurityOpts returns the runtime-appropriate MAC SecurityOpt list
// for an encrypted Pod's crypt helper (crypt_helper.go), which opens
// /dev/fuse and mounts it into the Pod's mount namespace: Docker's AppArmor
// profile denies mount. The Pod container itself gets none of these.
//
// Never label=disable: encrypted Pods are refused on SELinux hosts
// (encrypted_selinux.go), so the helper never needs it, and no container
// Ratchet makes runs as spc_t.
func (r RuntimeInfo) EncryptedSecurityOpts() []string {
	if !r.IsPodman() {
		return []string{"apparmor:unconfined"}
	}
	if r.AppArmor {
		// Podman uses '=' syntax.
		return []string{"apparmor=unconfined"}
	}
	return nil
}

// hasSecurityOption reports whether one of an engine's SecurityOptions
// entries ("name=seccomp,profile=default", ...) has the exact field want
// (e.g. "name=selinux"), case-insensitively.
func hasSecurityOption(opts []string, want string) bool {
	for _, opt := range opts {
		for _, kv := range strings.Split(opt, ",") {
			if strings.EqualFold(strings.TrimSpace(kv), want) {
				return true
			}
		}
	}
	return false
}

// MemorySwapFor returns the MemorySwap limit to send alongside memBytes, or 0
// to omit MemorySwap when swap accounting is unavailable (common on cgroup v2
// and rootless Podman).
func (r RuntimeInfo) MemorySwapFor(memBytes int64) int64 {
	if memBytes <= 0 || !r.SwapLimit {
		return 0
	}
	return min(memBytes, math.MaxInt64/2) * 2
}

// CPUUpdateFor returns the CPU portion of a live resource update imposing
// wantNano NanoCPUs (0 = no CPU limit), in the form the engine honors.
// Docker accepts NanoCpus directly, but Podman 6.2.1 silently ignores NanoCpus
// on POST /containers/{id}/update while honoring CpuPeriod+CpuQuota (and
// deriving NanoCpus from them). One CPU is 1e9 NanoCPUs over a 100 000 µs
// period, so the quota is wantNano/1e4 µs, rounded and clamped to the CFS
// 1 000 µs minimum.
func (r RuntimeInfo) CPUUpdateFor(wantNano int64) ContainerResourcesUpdate {
	if wantNano <= 0 {
		return ContainerResourcesUpdate{}
	}
	if r.IsPodman() {
		return ContainerResourcesUpdate{
			CPUPeriod: 100_000,
			CPUQuota:  max(int64(1000), (wantNano+5_000)/10_000),
		}
	}
	return ContainerResourcesUpdate{NanoCPUs: wantNano}
}

// InspectRuntime queries GET /info on the Docker/Podman compatible socket and
// returns detected runtime metadata.
func (c *DockerClient) InspectRuntime(ctx context.Context) (RuntimeInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url("/info", nil), nil)
	if err != nil {
		return RuntimeInfo{}, err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return RuntimeInfo{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return RuntimeInfo{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RuntimeInfo{}, &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}

	var payload struct {
		ServerVersion   string   `json:"ServerVersion"`
		NCPU            int      `json:"NCPU"`
		MemTotal        int64    `json:"MemTotal"`
		CgroupVersion   string   `json:"CgroupVersion"`
		SwapLimit       bool     `json:"SwapLimit"`
		SecurityOptions []string `json:"SecurityOptions"`
		OSType          string   `json:"OSType"`
		OperatingSystem string   `json:"OperatingSystem"`
		Name            string   `json:"Name"`
		Driver          string   `json:"Driver"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return RuntimeInfo{}, err
	}

	info := RuntimeInfo{
		Kind:          "docker",
		CgroupVersion: strings.TrimSpace(payload.CgroupVersion),
		SwapLimit:     payload.SwapLimit,
		ServerVersion: strings.TrimSpace(payload.ServerVersion),
		CPUs:          payload.NCPU,
		MemoryBytes:   payload.MemTotal,
		Probed:        true,
		KindKnown:     true,
	}

	// Podman's /info body carries no marker of its own (ServerVersion is a
	// bare version), so only its headers tell it apart here; a proxy may
	// strip them, and RuntimeInfo then asks GET /version as well.
	if podmanHeaders(resp.Header) || strings.Contains(strings.ToLower(payload.ServerVersion), "podman") {
		info.Kind = "podman"
	}

	for _, opt := range payload.SecurityOptions {
		low := strings.ToLower(opt)
		if strings.Contains(low, "rootless") {
			info.Rootless = true
		}
		if strings.Contains(low, "apparmor") {
			info.AppArmor = true
		}
	}
	// Exactly as ProbeSELinux reads it.
	info.SELinux = hasSecurityOption(payload.SecurityOptions, "name=selinux")
	return info, nil
}

// podmanHeaders reports whether a compatible-API response carries Podman's
// markers: a Server header naming Libpod or Podman, or a Libpod-API-Version.
func podmanHeaders(h http.Header) bool {
	serverHdr := strings.ToLower(h.Get("Server"))
	return strings.Contains(serverHdr, "libpod") || strings.Contains(serverHdr, "podman") ||
		strings.Contains(h.Get("Libpod-API-Version"), ".")
}

// ProbeRuntimeKind identifies the engine ("docker" or "podman") from GET
// /version, the fallback when GET /info is blocked (a docker-socket-proxy
// without INFO=1 still allows /version by default). Podman answers with its
// headers and a "Podman Engine" component; any other engine answering with
// a version is taken to be Docker.
func (c *DockerClient) ProbeRuntimeKind(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url("/version", nil), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	var payload struct {
		Version    string `json:"Version"`
		APIVersion string `json:"ApiVersion"`
		Platform   struct {
			Name string `json:"Name"`
		} `json:"Platform"`
		Components []struct {
			Name string `json:"Name"`
		} `json:"Components"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	if podmanHeaders(resp.Header) || strings.Contains(strings.ToLower(payload.Platform.Name), "podman") {
		return "podman", nil
	}
	for _, comp := range payload.Components {
		if strings.Contains(strings.ToLower(comp.Name), "podman") {
			return "podman", nil
		}
	}
	if strings.TrimSpace(payload.Version) == "" && strings.TrimSpace(payload.APIVersion) == "" {
		return "", errors.New("sandbox: GET /version named no engine version")
	}
	return "docker", nil
}

// ProbeSELinux asks the engine, afresh, whether its host has SELinux
// enabled: Docker's GET /info lists "name=selinux" in SecurityOptions, and
// Podman's GET /libpod/info says host.security.selinuxEnabled (asked when
// /info names Podman by its headers, when podman is set, or when /info
// fails). An error means neither answered, so it is not known.
func (c *DockerClient) ProbeSELinux(ctx context.Context, podman bool) (bool, error) {
	var (
		enabled bool
		infoErr error
	)
	resp, raw, err := c.getRaw(ctx, "/info")
	if err != nil {
		infoErr = err
	} else {
		var payload struct {
			SecurityOptions []string `json:"SecurityOptions"`
		}
		if jerr := json.Unmarshal(raw, &payload); jerr != nil {
			infoErr = jerr
		} else {
			enabled = hasSecurityOption(payload.SecurityOptions, "name=selinux")
			podman = podman || podmanHeaders(resp.Header)
		}
	}
	if enabled || (infoErr == nil && !podman) {
		return enabled, nil
	}
	_, raw, err = c.getRaw(ctx, "/v4.0.0/libpod/info")
	if err != nil {
		if infoErr == nil {
			// Podman whose libpod API is blocked: its compatible /info
			// still lists name=selinux when SELinux is enabled.
			return false, nil
		}
		return false, fmt.Errorf("GET /info: %v; GET /libpod/info: %w", infoErr, err)
	}
	var lp struct {
		Host struct {
			Security struct {
				SELinuxEnabled *bool `json:"selinuxEnabled"`
			} `json:"security"`
		} `json:"host"`
	}
	if jerr := json.Unmarshal(raw, &lp); jerr != nil || lp.Host.Security.SELinuxEnabled == nil {
		if infoErr == nil {
			return false, nil
		}
		return false, fmt.Errorf("GET /info: %v; GET /libpod/info named no SELinux state", infoErr)
	}
	return *lp.Host.Security.SELinuxEnabled, nil
}

// getRaw GETs path and returns the response (body closed) and up to 1 MiB of
// its body, or an error for a transport failure or a non-2xx status.
func (c *DockerClient) getRaw(ctx context.Context, path string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path, nil), nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &DockerError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	return resp, raw, nil
}
