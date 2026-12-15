package tlsutil

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

const previewHostName = "3000-abcdefghijklmnop.preview.example.com"

func TestSelfSignedCertCoversPreviewHostnames(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{TLSMode: "selfsigned", TLSDomain: "ratchet.example.com", DataDir: dir, TLSStorageDir: filepath.Join(dir, "tls", "certmagic")}

	// Without Preview the certificate has no wildcard.
	tlsCfg, _, err := NewManager(cfg).initTLSConfig("127.0.0.1:0")
	if err != nil {
		t.Fatalf("initTLSConfig: %v", err)
	}
	before := tlsCfg.Certificates[0].Leaf
	if err := before.VerifyHostname(previewHostName); err == nil {
		t.Fatal("certificate covers a preview hostname with Preview off")
	}

	// Turning Preview on regenerates the stored certificate with it...
	cfg.PreviewDomain = "preview.example.com"
	tlsCfg, _, err = NewManager(cfg).initTLSConfig("127.0.0.1:0")
	if err != nil {
		t.Fatalf("initTLSConfig with preview: %v", err)
	}
	after := tlsCfg.Certificates[0].Leaf
	if after.SerialNumber.Cmp(before.SerialNumber) == 0 {
		t.Fatal("certificate was not regenerated when the preview wildcard was added")
	}
	for _, host := range []string{previewHostName, "ratchet.example.com", "localhost"} {
		if err := after.VerifyHostname(host); err != nil {
			t.Errorf("certificate does not cover %s: %v", host, err)
		}
	}
	// A wildcard covers one label only, and not the bare preview domain.
	for _, host := range []string{"a.b.preview.example.com", "preview.example.com", "evil.example.com"} {
		if err := after.VerifyHostname(host); err == nil {
			t.Errorf("certificate unexpectedly covers %s", host)
		}
	}

	// ...and it is then kept, not regenerated on every start.
	tlsCfg, _, err = NewManager(cfg).initTLSConfig("127.0.0.1:0")
	if err != nil {
		t.Fatalf("initTLSConfig again: %v", err)
	}
	if tlsCfg.Certificates[0].Leaf.SerialNumber.Cmp(after.SerialNumber) != 0 {
		t.Fatal("a certificate that already covers the wildcard was regenerated")
	}
}

func TestFilesModeWarnsWhenCertLacksPreviewWildcard(t *testing.T) {
	dir := t.TempDir()
	plainCert, plainKey := filepath.Join(dir, "plain.crt"), filepath.Join(dir, "plain.key")
	wildCert, wildKey := filepath.Join(dir, "wild.crt"), filepath.Join(dir, "wild.key")
	if _, err := EnsureSelfSignedCert(plainCert, plainKey, []string{"ratchet.example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSelfSignedCert(wildCert, wildKey, []string{"ratchet.example.com", "*.preview.example.com"}); err != nil {
		t.Fatal(err)
	}

	initLogs := func(certFile, keyFile, previewDomain string) string {
		var buf bytes.Buffer
		log.SetOutput(&buf)
		defer log.SetOutput(os.Stderr)
		cfg := config.Config{TLSMode: "files", TLSCertFile: certFile, TLSKeyFile: keyFile, PreviewDomain: previewDomain}
		if _, _, err := NewManager(cfg).initTLSConfig("127.0.0.1:0"); err != nil {
			t.Fatalf("initTLSConfig: %v", err)
		}
		return buf.String()
	}

	if out := initLogs(plainCert, plainKey, "preview.example.com"); !strings.Contains(out, "does not cover *.preview.example.com") {
		t.Errorf("no warning for a certificate without the preview wildcard; log: %q", out)
	}
	if out := initLogs(wildCert, wildKey, "preview.example.com"); strings.Contains(out, "WARNING") {
		t.Errorf("warning for a certificate that covers the wildcard: %q", out)
	}
	if out := initLogs(plainCert, plainKey, ""); strings.Contains(out, "WARNING") {
		t.Errorf("warning with Preview off: %q", out)
	}
}

func TestACMENamesIncludeThePreviewWildcardOnlyForDNS01(t *testing.T) {
	for _, tc := range []struct {
		mode, preview string
		want          []string
	}{
		{"acme-dns", "", []string{"ratchet.example.com"}},
		{"acme-dns", "preview.example.com", []string{"ratchet.example.com", "*.preview.example.com"}},
		// config.Validate refuses this combination; even so, no wildcard is
		// ever requested over TLS-ALPN-01, which cannot issue one.
		{"acme-alpn", "preview.example.com", []string{"ratchet.example.com"}},
	} {
		m := NewManager(config.Config{TLSMode: tc.mode, PreviewDomain: tc.preview})
		if got := m.acmeNames("ratchet.example.com"); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s preview=%q: names = %v, want %v", tc.mode, tc.preview, got, tc.want)
		}
	}
}

// recordingResolver answers every lookup with cname and remembers the hosts.
type recordingResolver struct {
	mu    sync.Mutex
	cname string
	hosts []string
}

func (r *recordingResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts = append(r.hosts, host)
	return r.cname, nil
}

// The wildcard is validated at the preview domain's own _acme-challenge name,
// through the same acme-dns registration as the main certificate.
func TestObtainLoopChecksTheWildcardAtItsBaseName(t *testing.T) {
	res := &recordingResolver{cname: "abc.auth.acme-dns.io."}
	var managed []string
	m := &Manager{
		acmeDNSCreds:    &ACMEDNSCredentials{FullDomain: "abc.auth.acme-dns.io", Domain: "ratchet.example.com"},
		resolver:        res,
		dnsPollInterval: time.Millisecond,
		manage: func(_ context.Context, d string) error {
			managed = append(managed, d)
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.obtainLoop(ctx, "*.preview.example.com")

	if len(res.hosts) != 1 || res.hosts[0] != "_acme-challenge.preview.example.com" {
		t.Fatalf("CNAME lookups = %v, want [_acme-challenge.preview.example.com]", res.hosts)
	}
	if len(managed) != 1 || managed[0] != "*.preview.example.com" {
		t.Fatalf("managed = %v, want [*.preview.example.com]", managed)
	}
}

func TestCNAMERecordFor(t *testing.T) {
	creds := ACMEDNSCredentials{FullDomain: "abc.auth.acme-dns.io", Domain: "ratchet.example.com"}
	for _, domain := range []string{"preview.example.com", "*.preview.example.com", " Preview.Example.com "} {
		if got, want := creds.CNAMERecordFor(domain), "_acme-challenge.preview.example.com CNAME abc.auth.acme-dns.io."; got != want {
			t.Errorf("CNAMERecordFor(%q) = %q, want %q", domain, got, want)
		}
	}
	if got := creds.CNAMERecord(); got != "_acme-challenge.ratchet.example.com CNAME abc.auth.acme-dns.io." {
		t.Errorf("CNAMERecordFor changed the registration's own record: %q", got)
	}
}

// In ACME mode certificates are picked per handshake by certmagic. This checks
// the part that needs no CA: once the wildcard certificate is in certmagic's
// cache, a handshake for any preview hostname is served with it.
func TestACMEModeServesTheWildcardForPreviewHostnames(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "acme-dns.json")
	if err := SaveACMEDNSCredentials(credsPath, ACMEDNSCredentials{
		Username: "u", Password: "p", SubDomain: "abc", FullDomain: "abc.auth.acme-dns.io", Domain: "ratchet.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(config.Config{
		TLSMode:                "acme-dns",
		TLSDomain:              "ratchet.example.com",
		PreviewDomain:          "preview.example.com",
		TLSStorageDir:          filepath.Join(dir, "certmagic"),
		ACMEDNSCredentialsFile: credsPath,
	})
	tlsCfg, domain, err := m.initTLSConfig("127.0.0.1:0")
	if err != nil {
		t.Fatalf("initTLSConfig: %v", err)
	}
	if domain != "ratchet.example.com" {
		t.Fatalf("acme domain = %q", domain)
	}

	wildcard, err := EnsureSelfSignedCert("", "", []string{"*.preview.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.magic.CacheUnmanagedTLSCertificate(context.Background(), *wildcard, nil); err != nil {
		t.Fatalf("cache wildcard: %v", err)
	}

	// handshake runs a real TLS handshake against tlsCfg for a server name
	// and returns the certificate the server presented.
	handshake := func(name string) (*x509.Certificate, error) {
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()
		go func() { _ = tls.Server(serverConn, tlsCfg).Handshake() }()
		client := tls.Client(clientConn, &tls.Config{ServerName: name, InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
		_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := client.Handshake(); err != nil {
			return nil, err
		}
		return client.ConnectionState().PeerCertificates[0], nil
	}

	leaf, err := handshake(previewHostName)
	if err != nil {
		t.Fatalf("handshake for %s: %v", previewHostName, err)
	}
	if err := leaf.VerifyHostname(previewHostName); err != nil {
		t.Fatalf("served certificate does not cover %s: %v", previewHostName, err)
	}
	// A name outside the wildcard is not served with it.
	if leaf, err := handshake("other.example.org"); err == nil && leaf.VerifyHostname("other.example.org") == nil {
		t.Fatal("a certificate was served for a name outside the preview wildcard")
	}
}
