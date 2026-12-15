package server

import (
	"errors"
	"net"
	"net/http"
	"strings"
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
		{"3000-" + key + "." + domain + ".", true, true, 3000},
		{"1-" + key + "." + domain, true, true, 1},
		{"65535-" + key + "." + domain, true, true, 65535},
		// On the preview domain, but not a target: always handled by the
		// preview handler (as a 404), never by the main app.
		{domain, true, false, 0},
		{domain + ".", true, false, 0},
		{"www." + domain, true, false, 0},
		{"www." + domain + ".", true, false, 0},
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
	// Raw Host headers with trailing FQDN dots (with or without :port) normalize
	// into the preview domain rather than falling through to the main mux.
	for _, tc := range []struct {
		rawHost   string
		isPreview bool
		ok        bool
		port      int
	}{
		{domain + ".", true, false, 0},
		{domain + ".:443", true, false, 0},
		{"3000-" + key + "." + domain + ".", true, true, 3000},
		{"3000-" + key + "." + domain + ".:443", true, true, 3000},
		{"3000-" + strings.ToUpper(key) + "." + strings.ToUpper(domain) + ".:443", true, true, 3000},
	} {
		target, isPreview, ok := parsePreviewHost(normalizeHost(tc.rawHost), domain)
		if isPreview != tc.isPreview || ok != tc.ok {
			t.Errorf("parsePreviewHost(normalizeHost(%q)) isPreview, ok = %v, %v; want %v, %v", tc.rawHost, isPreview, ok, tc.isPreview, tc.ok)
			continue
		}
		if ok && (target.port != tc.port || target.key != key) {
			t.Errorf("parsePreviewHost(normalizeHost(%q)) = %+v, want port %d key %s", tc.rawHost, target, tc.port, key)
		}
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
		gen, release, err := tunnels.reserve(podID)
		if err != nil {
			return nil, nil, err
		}
		_ = release
		near, far := net.Pipe()
		tracked, err := tunnels.track(podID, gen, near)
		if err != nil {
			_ = far.Close()
			return nil, nil, err
		}
		return tracked, far, nil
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
	_, release, err := tunnels.reserve("pod-a")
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

func TestPreviewTunnelsClosePodDuringInFlightDial(t *testing.T) {
	tunnels := newPreviewTunnels()

	// Single in-flight dial revoked by closePod before track() runs.
	gen, _, err := tunnels.reserve("pod-a")
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if got := tunnels.count("pod-a"); got != 1 {
		t.Fatalf("count while reserved = %d, want 1", got)
	}

	tunnels.closePod("pod-a")

	near, far := net.Pipe()
	defer far.Close()
	tracked, err := tunnels.track("pod-a", gen, near)
	if !errors.Is(err, errPreviewTunnelClosed) || tracked != nil {
		t.Fatalf("track after closePod = (%v, %v), want (nil, errPreviewTunnelClosed)", tracked, err)
	}
	if _, err := far.Write([]byte("x")); err == nil {
		t.Fatal("expected newly dialed net.Conn to be closed when track rejected stale gen")
	}
	if got := tunnels.count("pod-a"); got != 0 {
		t.Fatalf("count after stale track = %d, want 0 (reservation released)", got)
	}
	tunnels.mu.Lock()
	_, exists := tunnels.byPod["pod-a"]
	tunnels.mu.Unlock()
	if exists {
		t.Fatal("expected empty pod tunnel entry to be dropped after stale track")
	}

	// Overlapping stale dial + post-closePod fresh dial: only the stale one fails.
	staleGen, _, err := tunnels.reserve("pod-a")
	if err != nil {
		t.Fatalf("reserve stale: %v", err)
	}
	tunnels.closePod("pod-a")
	freshGen, _, err := tunnels.reserve("pod-a")
	if err != nil {
		t.Fatalf("reserve fresh: %v", err)
	}
	staleNear, staleFar := net.Pipe()
	defer staleFar.Close()
	if c, err := tunnels.track("pod-a", staleGen, staleNear); !errors.Is(err, errPreviewTunnelClosed) || c != nil {
		t.Fatalf("stale track = (%v, %v), want (nil, errPreviewTunnelClosed)", c, err)
	}
	if _, err := staleFar.Write([]byte("x")); err == nil {
		t.Fatal("expected stale conn to be closed")
	}
	freshNear, freshFar := net.Pipe()
	defer freshFar.Close()
	freshTracked, err := tunnels.track("pod-a", freshGen, freshNear)
	if err != nil || freshTracked == nil {
		t.Fatalf("fresh track = (%v, %v), want non-nil conn", freshTracked, err)
	}
	defer freshTracked.Close()
	go func() { _, _ = freshFar.Read(make([]byte, 1)) }()
	if _, err := freshTracked.Write([]byte("x")); err != nil {
		t.Fatalf("write on fresh conn failed: %v", err)
	}
	if got := tunnels.count("pod-a"); got != 1 {
		t.Fatalf("count with fresh conn = %d, want 1", got)
	}
}

func TestRewritePreviewFramingWhitespace(t *testing.T) {
	h := http.Header{}
	h.Add("Content-Security-Policy", "default-src 'self'; frame-ancestors\t'none'")
	h.Add("Content-Security-Policy", "Frame-Ancestors\t'self'\thttps://x.example, script-src\t'self'; frame-ancestors")
	rewritePreviewFraming(h, "https://ratchet.example.com")

	want := []string{
		"default-src 'self'",
		"script-src\t'self'",
		"frame-ancestors https://ratchet.example.com",
	}
	if got := h.Values("Content-Security-Policy"); strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("CSP = %q, want %q", got, want)
	}
}
