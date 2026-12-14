package tlsutil

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

// encodeProxyV2IPv4 builds a HAProxy PROXY Protocol v2 header for IPv4 TCP
// (optionally with trailing TLV bytes).
func encodeProxyV2IPv4(srcIP, dstIP net.IP, srcPort, dstPort uint16, extraTLV []byte) []byte {
	var buf bytes.Buffer
	buf.Write(proxyV2Sig)
	buf.WriteByte(0x21) // version 2, command PROXY
	buf.WriteByte(0x11) // AF_INET, STREAM (TCP)
	addrLen := uint16(12 + len(extraTLV))
	_ = binary.Write(&buf, binary.BigEndian, addrLen)
	buf.Write(srcIP.To4())
	buf.Write(dstIP.To4())
	_ = binary.Write(&buf, binary.BigEndian, srcPort)
	_ = binary.Write(&buf, binary.BigEndian, dstPort)
	buf.Write(extraTLV)
	return buf.Bytes()
}

func encodeProxyV2IPv6(srcIP, dstIP net.IP, srcPort, dstPort uint16) []byte {
	var buf bytes.Buffer
	buf.Write(proxyV2Sig)
	buf.WriteByte(0x21) // version 2, command PROXY
	buf.WriteByte(0x21) // AF_INET6, STREAM (TCP)
	_ = binary.Write(&buf, binary.BigEndian, uint16(36))
	buf.Write(srcIP.To16())
	buf.Write(dstIP.To16())
	_ = binary.Write(&buf, binary.BigEndian, srcPort)
	_ = binary.Write(&buf, binary.BigEndian, dstPort)
	return buf.Bytes()
}

func TestProxyProtocolV2AndV1OverRealTLS(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	leaf := writeSelfSignedPair(t, certPath, keyPath, "localhost", time.Now().Add(24*time.Hour))
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.RemoteAddr))
	})

	cfg := config.Config{
		TLSMode:                   "files",
		TLSCertFile:               certPath,
		TLSKeyFile:                keyPath,
		ProxyProtocolTrustedCIDRs: []string{"127.0.0.1/32"},
	}
	mgr := NewManager(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- mgr.ServeListeners(ctx, ln, mux)
	}()

	doWithPrefix := func(prefix []byte) (string, error) {
		c := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
				DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(dctx, network, addr)
					if err != nil {
						return nil, err
					}
					if len(prefix) > 0 {
						if _, werr := conn.Write(prefix); werr != nil {
							_ = conn.Close()
							return nil, werr
						}
					}
					return conn, nil
				},
			},
		}
		resp, err := c.Get("https://" + ln.Addr().String() + "/whoami")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}

	// 1. PROXY Protocol v2 IPv4 (+ trailing TLV) from trusted peer -> real client IP!
	v2v4 := encodeProxyV2IPv4(net.ParseIP("203.0.113.42"), net.ParseIP("198.51.100.1"), 54321, 443, []byte{0x01, 0x00, 0x02, 'h', '2'})
	got, err := doWithPrefix(v2v4)
	if err != nil {
		t.Fatalf("v2 IPv4 over TLS failed: %v", err)
	}
	if got != "203.0.113.42:54321" {
		t.Fatalf("v2 IPv4 RemoteAddr = %q, want 203.0.113.42:54321", got)
	}

	// 2. PROXY Protocol v2 IPv6 from trusted peer.
	v2v6 := encodeProxyV2IPv6(net.ParseIP("2001:db8::99"), net.ParseIP("2001:db8::1"), 44444, 443)
	got, err = doWithPrefix(v2v6)
	if err != nil {
		t.Fatalf("v2 IPv6 over TLS failed: %v", err)
	}
	if got != "[2001:db8::99]:44444" {
		t.Fatalf("v2 IPv6 RemoteAddr = %q, want [2001:db8::99]:44444", got)
	}

	// 3. PROXY Protocol v1 TCP4 from trusted peer.
	got, err = doWithPrefix([]byte("PROXY TCP4 198.51.100.77 10.0.0.1 12345 443\r\n"))
	if err != nil {
		t.Fatalf("v1 TCP4 over TLS failed: %v", err)
	}
	if got != "198.51.100.77:12345" {
		t.Fatalf("v1 TCP4 RemoteAddr = %q, want 198.51.100.77:12345", got)
	}

	// 4. Direct TLS connection from trusted loopback WITHOUT PROXY header (e.g. local healthcheck) succeeds!
	got, err = doWithPrefix(nil)
	if err != nil {
		t.Fatalf("direct TLS fallback failed: %v", err)
	}
	if !strings.HasPrefix(got, "127.0.0.1:") {
		t.Fatalf("direct TLS RemoteAddr = %q, want 127.0.0.1:*", got)
	}

	// 5. Malformed PROXY v2 header from trusted peer is rejected cleanly.
	badV2 := append(append([]byte{}, proxyV2Sig...), 0x21, 0x11, 0x00, 0x04, 1, 2, 3, 4) // truncated IPv4 block
	if _, err := doWithPrefix(badV2); err == nil {
		t.Fatalf("expected error on truncated PROXY v2 header")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ServeListeners shutdown: %v", err)
	}
}

func TestProxyProtocolUntrustedPeerCannotSpoofIP(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	leaf := writeSelfSignedPair(t, certPath, keyPath, "localhost", time.Now().Add(24*time.Hour))
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// Trust ONLY 10.99.0.0/24 — NOT 127.0.0.1!
	cfg := config.Config{
		TLSMode:                   "files",
		TLSCertFile:               certPath,
		TLSKeyFile:                keyPath,
		ProxyProtocolTrustedCIDRs: []string{"10.99.0.0/24"},
	}
	mgr := NewManager(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mux := http.NewServeMux()
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.RemoteAddr))
	})
	done := make(chan error, 1)
	go func() {
		done <- mgr.ServeListeners(ctx, ln, mux)
	}()

	// Attacker on 127.0.0.1 prepends a forged PROXY v2 header -> NOT parsed, so
	// TLS sees garbage bytes and rejects the handshake!
	forged := encodeProxyV2IPv4(net.ParseIP("1.2.3.4"), net.ParseIP("10.0.0.1"), 9999, 443, nil)
	c := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
			DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(dctx, network, addr)
				if err != nil {
					return nil, err
				}
				_, _ = conn.Write(forged)
				return conn, nil
			},
		},
	}
	if resp, err := c.Get("https://" + ln.Addr().String() + "/whoami"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("untrusted peer's forged PROXY v2 header must NOT be parsed!")
	}

	// Meanwhile a normal TLS request from 127.0.0.1 still works normally with real IP.
	cNormal := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
		},
	}
	resp, err := cNormal.Get("https://" + ln.Addr().String() + "/whoami")
	if err != nil {
		t.Fatalf("normal TLS request from untrusted peer failed: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.HasPrefix(string(b), "127.0.0.1:") {
		t.Fatalf("normal RemoteAddr = %q, want 127.0.0.1:*", string(b))
	}

	cancel()
	<-done
}

func TestInitTLSConfigALPNAndProxyProtoV2Handshake(t *testing.T) {
	// 1. Verify initTLSConfig configures AltTLSALPNPort & ListenHost from the
	// actual bound listener address without calling ManageSync yet, and keeps
	// acme-tls/1 in NextProtos.
	mgr := NewManager(config.Config{
		TLSMode:       "acme-alpn",
		TLSDomain:     "ratchet.example.com",
		TLSStorageDir: t.TempDir(),
	})
	tlsCfg, domain, err := mgr.initTLSConfig("127.0.0.1:8443")
	if err != nil {
		t.Fatalf("initTLSConfig: %v", err)
	}
	if domain != "ratchet.example.com" {
		t.Fatalf("domain = %q, want ratchet.example.com", domain)
	}
	if mgr.issuer == nil || mgr.issuer.AltTLSALPNPort != 8443 || mgr.issuer.ListenHost != "127.0.0.1" {
		t.Fatalf("issuer ports/host = %+v, want ListenHost=127.0.0.1 AltTLSALPNPort=8443", mgr.issuer)
	}
	hasALPN := false
	for _, p := range tlsCfg.NextProtos {
		if p == "acme-tls/1" {
			hasALPN = true
			break
		}
	}
	if !hasALPN {
		t.Fatalf("tlsCfg.NextProtos = %v, missing acme-tls/1", tlsCfg.NextProtos)
	}
	if len(tlsCfg.NextProtos) < 2 || tlsCfg.NextProtos[0] != "h2" || tlsCfg.NextProtos[1] != "http/1.1" {
		t.Fatalf("tlsCfg.NextProtos = %v, want h2 and http/1.1 first for browsers", tlsCfg.NextProtos)
	}

	// 2. Verify a TLS handshake requesting ALPN "acme-tls/1" arriving behind a
	// HAProxy PROXY Protocol v2 header (Traefik TCP TLS passthrough) succeeds on
	// ProxyProtoListener + tls.NewListener and preserves the proxied client IP.
	dir := t.TempDir()
	certPath := filepath.Join(dir, "alpn.crt")
	keyPath := filepath.Join(dir, "alpn.key")
	leaf := writeSelfSignedPair(t, certPath, keyPath, "localhost", time.Now().Add(time.Hour))
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rawLn.Close()
	ppLn, err := NewProxyProtoListener(rawLn, []string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	alpnSrvTLS := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"acme-tls/1", "h2", "http/1.1"},
		Certificates: []tls.Certificate{pair},
	}
	tlsLn := tls.NewListener(ppLn, alpnSrvTLS)

	gotPeerCh := make(chan string, 1)
	go func() {
		c, err := tlsLn.Accept()
		if err != nil {
			gotPeerCh <- "accept-err:" + err.Error()
			return
		}
		defer c.Close()
		tc := c.(*tls.Conn)
		if err := tc.Handshake(); err != nil {
			gotPeerCh <- "handshake-err:" + err.Error()
			return
		}
		gotPeerCh <- tc.RemoteAddr().String() + "|" + tc.ConnectionState().NegotiatedProtocol
	}()

	rawConn, err := net.DialTimeout("tcp", rawLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	if _, err := rawConn.Write(encodeProxyV2IPv4(net.ParseIP("203.0.113.55"), net.ParseIP("10.0.0.5"), 51234, 443, nil)); err != nil {
		t.Fatal(err)
	}
	clientTLS := tls.Client(rawConn, &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
		NextProtos: []string{"acme-tls/1"},
	})
	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("acme-tls/1 handshake behind PROXY v2 failed: %v", err)
	}
	if got := clientTLS.ConnectionState().NegotiatedProtocol; got != "acme-tls/1" {
		t.Fatalf("client negotiated protocol = %q, want acme-tls/1", got)
	}
	if peer := <-gotPeerCh; peer != "203.0.113.55:51234|acme-tls/1" {
		t.Fatalf("server saw %q, want 203.0.113.55:51234|acme-tls/1", peer)
	}
}
