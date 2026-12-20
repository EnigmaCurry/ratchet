package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

// PodmanIdentified reports whether the engine is positively Podman: probed
// as Podman (which RATCHET_CONTAINER_RUNTIME=docker does not override for
// encrypted Pods), or declared Podman by RATCHET_CONTAINER_RUNTIME.
func (r RuntimeInfo) PodmanIdentified() bool {
	return strings.EqualFold(r.ProbedKind, "podman") || r.IsPodman()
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

// EncryptedPodsUnavailableReason returns why encrypted Pods may not be
// created or booted on this engine, or "" when they may (Docker).
//
// Podman's compatible API grants every CapAdd capability to a non-root
// container's processes as ambient capabilities, so the SYS_ADMIN the
// encrypted Pod's fusermount3 needs would be held by the bot's uid 1000
// itself: a container-escape risk. Until encrypted Pods mount without
// SYS_ADMIN on Podman (backlog #102), they are refused there.
//
// An engine Ratchet could not identify is refused new encrypted Pod
// containers as well: it might be Podman, and booting an encrypted Pod there
// would hand uid 1000 SYS_ADMIN (a running one, created while the engine was
// identified, is left alone).
// Docker behind a socket proxy that blocks GET /info is still identified by
// GET /version (allowed by default in tecnativa/docker-socket-proxy); an
// operator whose proxy blocks both can set RATCHET_CONTAINER_RUNTIME=docker,
// which counts only while no probe has identified the engine: a probe that
// says Podman wins over it.
func (r RuntimeInfo) EncryptedPodsUnavailableReason() string {
	if r.PodmanIdentified() {
		msg := podmanEncryptedRefusal
		if !r.IsPodman() {
			// RATCHET_CONTAINER_RUNTIME=docker, but the engine says Podman.
			msg += " (The engine identifies itself as Podman; RATCHET_CONTAINER_RUNTIME=docker does not change that.)"
		}
		return msg
	}
	if !r.KindKnown {
		return "Encrypted Pods are unavailable: Ratchet could not identify the container engine (GET /info and GET /version failed), and it might be Podman. If it is Docker, set RATCHET_CONTAINER_RUNTIME=docker."
	}
	return ""
}

// podmanEncryptedRefusal is the refusal for an engine identified as Podman.
const podmanEncryptedRefusal = "Encrypted Pods are not available on Podman yet: Podman would grant the bot the SYS_ADMIN capability the encrypted mount needs. Use Docker for encrypted Pods."

// UseInit reports whether HostConfig.Init should be requested on container
// create. Ratchet's sandbox image already runs tini as PID 1, and Podman's
// Init injects catatonit (which may be absent or double-wrap tini), so Init is
// kept enabled only on Docker.
func (r RuntimeInfo) UseInit() bool {
	return !r.IsPodman()
}

// EncryptedSecurityOpts returns the runtime-appropriate SecurityOpt list for
// mounting /dev/fuse + gocryptfs inside an encrypted Pod container.
func (r RuntimeInfo) EncryptedSecurityOpts() []string {
	if !r.IsPodman() {
		return []string{"apparmor:unconfined"}
	}
	var opts []string
	if r.SELinux {
		opts = append(opts, "label=disable")
	}
	if r.AppArmor {
		opts = append(opts, "apparmor=unconfined")
	}
	if len(opts) == 0 {
		// Podman uses '=' syntax; disable MAC confinement when capabilities
		// weren't reported so /dev/fuse mounts work out of the box.
		opts = []string{"label=disable"}
	}
	return opts
}

// MemorySwapFor returns the MemorySwap limit to send alongside memBytes, or 0
// to omit MemorySwap when swap accounting is unavailable (common on cgroup v2
// and rootless Podman).
func (r RuntimeInfo) MemorySwapFor(memBytes int64) int64 {
	if memBytes <= 0 || !r.SwapLimit {
		return 0
	}
	return memBytes * 2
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
		if strings.Contains(low, "selinux") {
			info.SELinux = true
		}
		if strings.Contains(low, "apparmor") {
			info.AppArmor = true
		}
	}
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
