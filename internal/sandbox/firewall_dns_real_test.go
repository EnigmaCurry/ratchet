package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestPodmanFirewallDNSReal boots real Pods on a private Podman system service
// and proves, from inside the unprivileged Pod container, that the nftables
// egress firewall lets the Podman network DNS resolver through while still
// dropping everything else. It is skipped under -short or without a working
// podman.
func TestPodmanFirewallDNSReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real podman DNS test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman is not available")
	}
	if err := exec.Command("podman", "info").Run(); err != nil {
		t.Skipf("podman is not usable: %v", err)
	}

	sock := startTestPodmanService(t)
	img := fwTestImage(t)

	newManager := func() *SandboxManager {
		m, err := NewManager(config.Config{
			DockerHost:   "unix://" + sock,
			SandboxImage: strings.TrimPrefix(img, "localhost/"),
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	cleanup := func(m *SandboxManager, pod model.Pod) {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodFirewallContainerName(pod)).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	}
	slug := func(tag string) string {
		return "dns" + tag + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("standard-then-strict", func(t *testing.T) {
		m := newManager()
		s := slug("std")
		pod := model.Pod{
			ID:           "pod-" + s,
			Slug:         s,
			EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeStandard},
		}
		t.Cleanup(func() { cleanup(m, pod) })
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("boot standard Pod: %v", err)
		}
		podCtr, fwCtr := PodContainerName(pod), PodFirewallContainerName(pod)
		ns := podResolvConfNameserver(t, "podman", fwCtr)
		if ns == "" {
			t.Fatal("no nameserver in firewall sidecar /etc/resolv.conf")
		}
		t.Logf("standard nameserver = %s", ns)

		// DNS to the network gateway resolver succeeds (both raw UDP query and
		// libc getent resolution via the container's /etc/resolv.conf)...
		if ok, why := dnsQueryOK("podman", podCtr, ns, fwCtr); !ok {
			t.Fatalf("standard mode DNS query to %s failed: %s", ns, why)
		}
		if out, code := podSh("podman", podCtr, "getent hosts "+fwCtr); code != 0 || strings.TrimSpace(out) == "" {
			t.Fatalf("standard mode getent hosts %s failed (code=%d out=%q)", fwCtr, code, out)
		}
		// ...while non-DNS traffic to that same gateway IP is dropped.
		if tcpConnect("podman", podCtr, ns, "8123") {
			t.Fatalf("standard mode must block non-DNS traffic to the gateway %s", ns)
		}

		// Live-update to Strict with AllowDNS=true: DNS still works, but
		// ordinary outbound traffic (e.g. 1.1.1.1:443) is dropped.
		allow := true
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowDNS: &allow}
		if live, reset, err := m.ApplyPodFirewall(ctx, pod); err != nil || !live || reset {
			t.Fatalf("ApplyPodFirewall strict allow = (%v, %v, %v), want (true, false, nil)", live, reset, err)
		}
		if ok, why := dnsQueryOK("podman", podCtr, ns, fwCtr); !ok {
			t.Fatalf("strict AllowDNS=true DNS query to %s failed: %s", ns, why)
		}
		if tcpConnect("podman", podCtr, "1.1.1.1", "443") {
			t.Fatal("strict mode must block non-DNS outbound traffic")
		}

		// Live-update to Strict with AllowDNS=false: DNS is dropped too.
		deny := false
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowDNS: &deny}
		if live, reset, err := m.ApplyPodFirewall(ctx, pod); err != nil || !live || reset {
			t.Fatalf("ApplyPodFirewall strict deny = (%v, %v, %v), want (true, false, nil)", live, reset, err)
		}
		if ok, why := dnsQueryOK("podman", podCtr, ns, fwCtr); ok {
			t.Fatalf("strict AllowDNS=false must block DNS to %s (got %s)", ns, why)
		}
	})

	t.Run("offline", func(t *testing.T) {
		m := newManager()
		s := slug("off")
		pod := model.Pod{
			ID:           "pod-" + s,
			Slug:         s,
			EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline},
		}
		t.Cleanup(func() { cleanup(m, pod) })
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("boot offline Pod: %v", err)
		}
		podCtr := PodContainerName(pod)
		ns := podResolvConfNameserver(t, "podman", podCtr)
		if ns == "" {
			t.Logf("offline Pod has no nameserver; DNS is trivially blocked")
			return
		}
		// No external egress: even the network resolver cannot resolve an
		// external name (the internal network has no upstream route).
		if ok, why := dnsQueryOK("podman", podCtr, ns, "example.com"); ok {
			t.Fatalf("offline mode must block DNS to %s (got %s)", ns, why)
		}
	})
}

// podSh runs a bash script inside a container and returns its stdout and exit
// code (keeping podman's own stderr warnings out of stdout). A command killed
// by its own `timeout` reports 124.
func podSh(rt, ctr, script string) (string, int) {
	out, err := exec.Command(rt, "exec", ctr, "bash", "-c", script).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		return string(out), -1
	}
	return string(out), 0
}

// podResolvConfNameserver returns the first `nameserver <ip>` line of a
// container's /etc/resolv.conf, or "" when there is none.
func podResolvConfNameserver(t *testing.T, rt, ctr string) string {
	t.Helper()
	out, _ := podSh(rt, ctr, "cat /etc/resolv.conf")
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip := net.ParseIP(fields[1]); ip != nil {
				return fields[1]
			}
		}
	}
	return ""
}

// dnsQueryPacket builds a DNS A-record query (RD) for name.
func dnsQueryPacket(name string) []byte {
	b := []byte{0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	for _, label := range strings.Split(name, ".") {
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0x00, 0x00, 0x01, 0x00, 0x01)
	return b
}

// dnsQueryOK sends a raw A-record DNS query for name to ns:53 from inside ctr
// and reports whether a NOERROR response with at least one answer came back.
// It never depends on the container's own /etc/resolv.conf: the query is
// addressed to ns directly, and a dropped query (firewall block) yields no
// response bytes, which reads as a failure.
func dnsQueryOK(rt, ctr, ns, name string) (bool, string) {
	packet := dnsQueryPacket(name)
	b64 := base64.StdEncoding.EncodeToString(packet)
	script := `timeout 3 bash -c 'exec 3<>/dev/udp/"$1"/53; printf "%s" "$2" | base64 -d >&3; dd bs=512 count=1 <&3 2>/dev/null | base64 -w0' _ '` + ns + `' '` + b64 + `'`
	out, code := podSh(rt, ctr, script)
	resp, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil || len(resp) < 12 {
		return false, fmt.Sprintf("no response (code=%d out=%q err=%v)", code, out, err)
	}
	qr := resp[2]&0x80 != 0
	rcode := resp[3] & 0x0f
	ancount := int(resp[6])<<8 | int(resp[7])
	if !qr || rcode != 0 || ancount == 0 {
		return false, fmt.Sprintf("qr=%v rcode=%d ancount=%d", qr, rcode, ancount)
	}
	return true, ""
}

// tcpConnect reports whether a TCP connect to host:port succeeds from inside
// ctr. A dropped SYN (nftables block) keeps connect(2) blocked until the
// command's own `timeout` kills it, so success is exactly an exit code of 0.
func tcpConnect(rt, ctr, host, port string) bool {
	script := `timeout 3 bash -c 'exec 3<>/dev/tcp/"$1"/"$2"' _ '` + host + `' '` + port + `'`
	_, code := podSh(rt, ctr, script)
	return code == 0
}
