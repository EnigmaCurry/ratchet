package sandbox

import (
	"context"
	"log"
	"slices"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// podHardeningLabel names the container label recording the capability and
// no-new-privileges profile a Pod container was created with, so that ensure
// reuses only containers created with the current profile (and recreates any
// made before it, or with another one).
const podHardeningLabel = "ratchet.hardening"

// podHardeningVersion is bumped whenever podContainerHardening changes in a
// way that must recreate running Pod containers.
const podHardeningVersion = "v1"

// podDropCaps lists capabilities 0-37 (CHOWN through AUDIT_READ), which every
// kernel and engine Ratchet supports knows by name. On Podman a Pod container
// drops all of these but the ones it keeps; PERFMON, BPF and
// CHECKPOINT_RESTORE are in no engine's default set and are left out so an
// older kernel never rejects the list.
var podDropCaps = []string{
	"CHOWN", "DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "FSETID", "KILL",
	"SETGID", "SETUID", "SETPCAP", "LINUX_IMMUTABLE", "NET_BIND_SERVICE",
	"NET_BROADCAST", "NET_ADMIN", "NET_RAW", "IPC_LOCK", "IPC_OWNER",
	"SYS_MODULE", "SYS_RAWIO", "SYS_CHROOT", "SYS_PTRACE", "SYS_PACCT",
	"SYS_ADMIN", "SYS_BOOT", "SYS_NICE", "SYS_RESOURCE", "SYS_TIME",
	"SYS_TTY_CONFIG", "MKNOD", "LEASE", "AUDIT_WRITE", "AUDIT_CONTROL",
	"SETFCAP", "MAC_OVERRIDE", "MAC_ADMIN", "SYSLOG", "WAKE_ALARM",
	"BLOCK_SUSPEND", "AUDIT_READ",
}

// podHardening is the capability and security-option part of a Pod
// container's HostConfig, and the label recording it.
type podHardening struct {
	CapAdd      []string
	CapDrop     []string
	SecurityOpt []string
	Label       string
	// NoNewPrivileges is whether SecurityOpt sets no-new-privileges.
	NoNewPrivileges bool
}

// podEncryptedHardeningVersion versions the encrypted Pod profile on its
// own: v2 is the profile of an unencrypted Pod, with the workspace mounted
// from the crypt helper (backlog #103); v1 kept SYS_ADMIN and /dev/fuse in
// the Pod. Bumping it recreates every running encrypted Pod container once.
const podEncryptedHardeningVersion = "v2"

// podKeptCaps returns the capabilities a Pod container keeps in its bounding
// set: CHOWN and DAC_OVERRIDE. The container runs as 1000:1000, which holds
// no capabilities; these exist only for Ratchet's own root setup exec, the
// one-time ownership fixup of an unencrypted volume (ownershipScript: chown
// -hR through 0700 directories owned by 1000 and writes into them).
//
// Encrypted Pods keep the same set: their gocryptfs workspace is mounted
// from the crypt helper container (crypt_helper.go), so nothing in the Pod
// needs SYS_ADMIN, SETUID, SETGID or FOWNER any more.
//
// Everything else (NET_RAW above all: with it a setuid or cap_net_raw binary
// in a Pod image could open an AF_PACKET socket and send frames past the
// firewall's nft output hook) is dropped.
func podKeptCaps() []string {
	return []string{"CHOWN", "DAC_OVERRIDE"}
}

// podContainerHardening returns the capability profile for a Pod container.
//
// Every capability but the kept ones is dropped by name and none is added
// back. This is the same on both engines, so the profile never depends on
// identifying the engine (a failed GET /info probe falls back to assuming
// Docker):
//
//   - Podman's compatible API grants every CapAdd capability to a non-root
//     container's processes as ambient capabilities, so CapDrop ALL plus
//     adding the kept set back would hand CHOWN and DAC_OVERRIDE to uid 1000.
//     Keeping its defaults by not dropping them grants uid 1000 nothing.
//   - Docker's default set holds every kept capability too, and Docker gives
//     a non-root container process none of them, only the bounding set,
//     which root execs (and setuid binaries) draw from.
//
// Pods also get no-new-privileges (where root execs keep their capabilities
// under it: rootExecKeepsCapsUnderNNP), so no setuid binary or file
// capability raises a process above uid 1000's empty set.
//
// An encrypted Pod has exactly this profile too (backlog #103): its
// workspace is a gocryptfs mount the crypt helper puts into the Pod's mount
// namespace. Its label carries ":encext" (and its own version) so a
// container made with the old in-Pod mount profile is recreated. On an
// SELinux host it also gets label=disable, untested: the FUSE mount made from
// the helper may carry a label the Pod's confined type cannot use (a
// stop-gap until a context= mount option is proven on such a host; it
// costs MAC labelling only, not capabilities).
func podContainerHardening(rt RuntimeInfo, encrypted bool) podHardening {
	kept := podKeptCaps()
	var h podHardening
	for _, c := range podDropCaps {
		if !slices.Contains(kept, c) {
			h.CapDrop = append(h.CapDrop, c)
		}
	}
	version := podHardeningVersion
	if encrypted {
		version = podEncryptedHardeningVersion
	}
	label := version + ":caps=" + strings.Join(kept, ",")
	if rootExecKeepsCapsUnderNNP(rt) {
		h.SecurityOpt = []string{"no-new-privileges"}
		label += ":nnp"
		h.NoNewPrivileges = true
	}
	if encrypted {
		label += ":encext"
		if rt.SELinux {
			h.SecurityOpt = append(h.SecurityOpt, "label=disable")
			label += ":nolabel"
		}
	}
	h.Label = label
	return h
}

// rootExecKeepsCapsUnderNNP reports whether a root exec into a uid-1000
// container keeps its capabilities under no-new-privileges, which the
// ownership fixup needs. A root exec only has the container process's
// permitted set to keep: no-new-privileges stops execve raising root to the
// bounding set. Podman sets the exec's capabilities itself; Docker gives a
// non-root container permitted capabilities only since Engine 24.0.6 (before,
// only the bounding set, so the fixup's chown would fail); the gate is the
// simpler major version 25, leaving 24.0.6-24.0.9 without it. An older or
// unknown Docker version (GET /info blocked) gets no no-new-privileges; the
// dropped capabilities still close the raw-socket path.
func rootExecKeepsCapsUnderNNP(rt RuntimeInfo) bool {
	if rt.IsPodman() {
		return true
	}
	v := strings.TrimSpace(rt.ServerVersion)
	end := strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(v)
	}
	major, err := strconv.Atoi(v[:end])
	return err == nil && major >= 25
}

// hasPodHardening reports whether a Pod container inspected as insp was
// created with the hardening profile want.
//
// The label alone is not proof: an image's labels are copied onto a
// container whose create request did not set the same key, so a container
// made before profiles existed, from an image carrying a forged
// ratchet.hardening label, would carry it too. The HostConfig is set only by
// the create request, so it must agree as well:
//
//   - CapDrop is non-empty and drops none of the kept capabilities. Docker
//     reports the list as sent; Podman reports only the drops from its own
//     default set (never empty: its defaults include capabilities the profile
//     drops). A container created without the profile reports none.
//   - CapAdd is empty (Docker as sent, Podman relative to its defaults: the
//     same here), for an encrypted Pod too.
//   - SecurityOpt has no-new-privileges when the profile sets it.
func hasPodHardening(insp *ContainerInspect, want podHardening) bool {
	if insp == nil || want.Label == "" || insp.Config.Labels[podHardeningLabel] != want.Label {
		return false
	}
	drops := normalizeCaps(insp.HostConfig.CapDrop)
	if len(drops) == 0 || slices.Contains(drops, "ALL") {
		return false
	}
	for _, c := range drops {
		if slices.Contains(want.keptCaps(), c) {
			return false
		}
	}
	if !slices.Equal(normalizeCaps(insp.HostConfig.CapAdd), normalizeCaps(want.CapAdd)) {
		return false
	}
	if want.NoNewPrivileges && !hasNoNewPrivileges(insp.HostConfig.SecurityOpt) {
		return false
	}
	return true
}

// keptCaps returns the capabilities profile h keeps (those it does not drop).
func (h podHardening) keptCaps() []string {
	var kept []string
	for _, c := range podDropCaps {
		if !slices.Contains(h.CapDrop, c) {
			kept = append(kept, c)
		}
	}
	return kept
}

// normalizeCaps upper-cases capability names, strips a "CAP_" prefix and
// sorts them, as engines report them in either form and any order.
func normalizeCaps(caps []string) []string {
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		c = strings.ToUpper(strings.TrimSpace(c))
		if c == "" {
			continue
		}
		out = append(out, strings.TrimPrefix(c, "CAP_"))
	}
	slices.Sort(out)
	return out
}

// hasNoNewPrivileges reports whether a SecurityOpt list (as inspect reports
// it) sets no-new-privileges.
func hasNoNewPrivileges(opts []string) bool {
	for _, o := range opts {
		switch strings.ToLower(strings.TrimSpace(o)) {
		case "no-new-privileges", "no-new-privileges:true", "no-new-privileges=true":
			return true
		}
	}
	return false
}

// warnHardeningMismatchLocked logs a warning, once per Pod, when the
// container just created from hardening fails its own hasPodHardening check.
// Podman reports CapDrop and CapAdd relative to its default capability set,
// so a custom containers.conf default_capabilities can make the check fail
// for every container Ratchet creates: one holding none of the capabilities
// the profile drops reports an empty CapDrop. That fails closed (no weaker container is
// ever reused) but recreates, and so restarts, the Pod on every ensure.
// Caller must hold ps.mu.
func (m *SandboxManager) warnHardeningMismatchLocked(ctx context.Context, ps *podState, pod model.Pod, cid string, hardening podHardening) {
	if ps.hardeningWarned {
		return
	}
	insp, err := m.docker.InspectContainer(ctx, cid)
	if err != nil || hasPodHardening(insp, hardening) {
		return
	}
	ps.hardeningWarned = true
	log.Printf("ratchet [WARN] Pod %q: its new container does not pass Ratchet's capability-hardening check "+
		"(engine reports CapDrop=%v CapAdd=%v SecurityOpt=%v, want %s), so it will be recreated on every ensure; "+
		"the engine's default capability set likely differs from Docker's and Podman's defaults "+
		"(e.g. a custom containers.conf default_capabilities)",
		pod.Slug, insp.HostConfig.CapDrop, insp.HostConfig.CapAdd, insp.HostConfig.SecurityOpt, hardening.Label)
}
