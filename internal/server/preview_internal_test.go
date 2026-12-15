package server

import (
	"errors"
	"net"
	"testing"
)

func TestParsePreviewHost(t *testing.T) {
	const domain = "preview.example.com"
	const key = "abcdefghijklmnop"
	for _, tc := range []struct {
		host      string
		isPreview bool
		ok        bool
		port      int
	}{
		{"3000-" + key + "." + domain, true, true, 3000},
		{"1-" + key + "." + domain, true, true, 1},
		{"65535-" + key + "." + domain, true, true, 65535},
		// On the preview domain, but not a target: always handled by the
		// preview handler (as a 404), never by the main app.
		{domain, true, false, 0},
		{"www." + domain, true, false, 0},
		{key + "." + domain, true, false, 0},
		{"0-" + key + "." + domain, true, false, 0},
		{"65536-" + key + "." + domain, true, false, 0},
		{"03000-" + key + "." + domain, true, false, 0},
		{"-3000-" + key + "." + domain, true, false, 0},
		{"3000-abcdefghijklmno." + domain, true, false, 0},   // key too short
		{"3000-abcdefghijklmnopq." + domain, true, false, 0}, // key too long
		{"3000-abcdefghijklmno1." + domain, true, false, 0},  // 1 is not base32
		{"3000-ABCDEFGHIJKLMNOP." + domain, true, false, 0},  // hosts arrive lowercased
		{"3000-" + key + ".evil." + domain, true, false, 0},
		// Not on the preview domain at all.
		{"ratchet.example.com", false, false, 0},
		{"example.com", false, false, 0},
		{"3000-" + key + "." + domain + ".evil.com", false, false, 0},
		{"evil" + domain, false, false, 0},
		{"", false, false, 0},
	} {
		target, isPreview, ok := parsePreviewHost(tc.host, domain)
		if isPreview != tc.isPreview || ok != tc.ok {
			t.Errorf("parsePreviewHost(%q) isPreview, ok = %v, %v; want %v, %v", tc.host, isPreview, ok, tc.isPreview, tc.ok)
			continue
		}
		if ok && (target.port != tc.port || target.key != key) {
			t.Errorf("parsePreviewHost(%q) = %+v, want port %d key %s", tc.host, target, tc.port, key)
		}
	}
	if _, isPreview, _ := parsePreviewHost("anything.example.com", ""); isPreview {
		t.Error("with no preview domain configured, no host may be a preview host")
	}
}

// The transport pools idle connections by tunnelAuthority, so two Pods
// previewing the same port must never produce the same value.
func TestTunnelAuthorityIsPerPod(t *testing.T) {
	a := previewTarget{key: "aaaaaaaaaaaaaaaa", port: 3000}
	b := previewTarget{key: "bbbbbbbbbbbbbbbb", port: 3000}
	if a.tunnelAuthority() == b.tunnelAuthority() {
		t.Fatalf("two Pods share tunnel authority %q", a.tunnelAuthority())
	}
	if a.upstreamHost() != "localhost:3000" || b.upstreamHost() != "localhost:3000" {
		t.Fatalf("upstream hosts = %q, %q; want localhost:3000", a.upstreamHost(), b.upstreamHost())
	}
}

func TestPreviewTunnelsCapAndClosePod(t *testing.T) {
	tunnels := newPreviewTunnels()
	open := func(podID string) (net.Conn, net.Conn, error) {
		release, err := tunnels.reserve(podID)
		if err != nil {
			return nil, nil, err
		}
		_ = release
		near, far := net.Pipe()
		return tunnels.track(podID, near), far, nil
	}

	var conns []net.Conn
	for i := 0; i < previewMaxTunnelsPerPod; i++ {
		c, _, err := open("pod-a")
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	if _, _, err := open("pod-a"); !errors.Is(err, errPreviewTooManyTunnels) {
		t.Fatalf("open past the cap err = %v, want errPreviewTooManyTunnels", err)
	}
	// The cap is per Pod.
	other, otherFar, err := open("pod-b")
	if err != nil {
		t.Fatalf("open on another pod: %v", err)
	}

	// Closing one frees its slot.
	_ = conns[0].Close()
	_ = conns[0].Close() // a second Close must not free a second slot
	if got := tunnels.count("pod-a"); got != previewMaxTunnelsPerPod-1 {
		t.Fatalf("count after one close = %d, want %d", got, previewMaxTunnelsPerPod-1)
	}

	// A failed dial gives its reservation back.
	release, err := tunnels.reserve("pod-a")
	if err != nil {
		t.Fatalf("reserve after close: %v", err)
	}
	release()
	if got := tunnels.count("pod-a"); got != previewMaxTunnelsPerPod-1 {
		t.Fatalf("count after released reservation = %d, want %d", got, previewMaxTunnelsPerPod-1)
	}

	tunnels.closePod("pod-a")
	if got := tunnels.count("pod-a"); got != 0 {
		t.Fatalf("count after closePod = %d, want 0", got)
	}
	if _, err := conns[1].Write([]byte("x")); err == nil {
		t.Fatal("write on a tunnel closed by closePod succeeded")
	}
	// The other Pod's tunnel is untouched.
	go func() { _, _ = otherFar.Read(make([]byte, 1)) }()
	if _, err := other.Write([]byte("x")); err != nil {
		t.Fatalf("closePod(pod-a) broke pod-b's tunnel: %v", err)
	}
	if got := tunnels.count("pod-b"); got != 1 {
		t.Fatalf("pod-b count = %d, want 1", got)
	}
}
