package sandbox

import (
	"slices"
	"strconv"
	"strings"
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
}

// podKeptCaps returns the capabilities a Pod container keeps in its bounding
// set. The container runs as 1000:1000, which holds no capabilities; these
// exist only for Ratchet's own root setup execs:
//
//   - every Pod: CHOWN and DAC_OVERRIDE, for the one-time ownership fixup
//     (ownershipScript: chown -hR through 0700 directories owned by 1000 and
//     writes into them) and the encrypted mount script's chown;
//   - encrypted Pods also: FOWNER (chmod of the 1000-owned ciphertext
//     directory), SETUID and SETGID (setpriv drops to 1000 for gocryptfs) and
//     SYS_ADMIN (the setuid fusermount3 mounts the FUSE filesystem).
//
// Everything else (NET_RAW above all: with it a setuid or cap_net_raw binary
// in a Pod image could open an AF_PACKET socket and send frames past the
// firewall's nft output hook) is dropped.
func podKeptCaps(encrypted bool) []string {
	if encrypted {
		return []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID", "SYS_ADMIN"}
	}
	return []string{"CHOWN", "DAC_OVERRIDE"}
}

// podContainerHardening returns the capability profile for a Pod container.
//
// Docker: CapDrop ALL and CapAdd the kept capabilities; Docker gives a
// non-root container process no capabilities, only the bounding set, which
// root execs (and setuid binaries) draw from.
//
// Podman: its compatible API grants every CapAdd capability to a non-root
// container's processes as ambient capabilities, so adding the kept set back
// after CapDrop ALL would hand CHOWN and DAC_OVERRIDE to uid 1000. Instead the
// Pod drops every other capability by name and keeps the default ones it
// needs without adding them; only SYS_ADMIN (not in Podman's defaults) is
// added for encrypted Pods, as before.
//
// Unencrypted Pods also get no-new-privileges (where root execs keep their
// capabilities under it: rootExecKeepsCapsUnderNNP), so no setuid binary or
// file capability raises a process above uid 1000's empty set. Encrypted Pods
// cannot have it: gocryptfs runs as uid 1000 and mounts through the setuid
// fusermount3; they keep their runtime-specific MAC options instead.
func podContainerHardening(rt RuntimeInfo, encrypted bool) podHardening {
	kept := podKeptCaps(encrypted)
	var h podHardening
	if rt.IsPodman() {
		for _, c := range podDropCaps {
			if !slices.Contains(kept, c) {
				h.CapDrop = append(h.CapDrop, c)
			}
		}
		if encrypted {
			h.CapAdd = []string{"SYS_ADMIN"}
		}
	} else {
		h.CapDrop = []string{"ALL"}
		h.CapAdd = append([]string(nil), kept...)
	}
	label := podHardeningVersion + ":caps=" + strings.Join(kept, ",")
	if encrypted {
		h.SecurityOpt = rt.EncryptedSecurityOpts()
	} else if rootExecKeepsCapsUnderNNP(rt) {
		h.SecurityOpt = []string{"no-new-privileges"}
		label += ":nnp"
	}
	h.Label = label
	return h
}

// rootExecKeepsCapsUnderNNP reports whether a root exec into a uid-1000
// container keeps its capabilities under no-new-privileges, which the
// ownership fixup needs. A root exec only has the container process's
// permitted set to keep: no-new-privileges stops execve raising root to the
// bounding set. Podman sets the exec's capabilities itself; Docker gives a
// non-root container permitted capabilities only since Engine 25.0 (before,
// only the bounding set, so the fixup's chown would fail). An older or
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
// created with the hardening profile labelled want.
func hasPodHardening(insp *ContainerInspect, want string) bool {
	return insp != nil && want != "" && insp.Config.Labels[podHardeningLabel] == want
}
