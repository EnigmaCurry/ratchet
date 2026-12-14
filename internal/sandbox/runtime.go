package sandbox

import (
	"context"
	"encoding/json"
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
	}

	serverHdr := strings.ToLower(resp.Header.Get("Server"))
	if strings.Contains(serverHdr, "libpod") || strings.Contains(serverHdr, "podman") ||
		strings.Contains(strings.ToLower(payload.ServerVersion), "podman") {
		info.Kind = "podman"
	}
	// Podman also includes "Libpod" or rootless hints in JSON keys; inspect raw
	// lowercase only for unambiguous markers.
	if info.Kind != "podman" && strings.Contains(strings.ToLower(resp.Header.Get("Libpod-API-Version")), ".") {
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
