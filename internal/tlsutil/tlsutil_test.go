package tlsutil

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/libdns/libdns"
)

type stubCNAMEResolver struct {
	cname string
	err   error
}

func (s stubCNAMEResolver) LookupCNAME(_ context.Context, _ string) (string, error) {
	return s.cname, s.err
}

func TestACMEDNSRegisterSaveUpdateAndCNAME(t *testing.T) {
	var mu sync.Mutex
	var gotUser, gotKey, gotSub, gotTXT string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/register":
			if r.Method != http.MethodPost {
				t.Errorf("register method = %s", r.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"username":   "u-1234",
				"password":   "p-secret",
				"fulldomain": "abc-123.auth.acme-dns.io",
				"subdomain":  "abc-123",
			})
		case "/update":
			mu.Lock()
			gotUser = r.Header.Get("X-Api-User")
			gotKey = r.Header.Get("X-Api-Key")
			var body struct {
				Subdomain string `json:"subdomain"`
				TXT       string `json:"txt"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotSub = body.Subdomain
			gotTXT = body.TXT
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"txt":"` + body.TXT + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	creds, err := RegisterACMEDNS(ctx, srv.Client(), srv.URL, "Ratchet.Example.COM.", nil)
	if err != nil {
		t.Fatalf("RegisterACMEDNS: %v", err)
	}
	if creds.Domain != "ratchet.example.com" {
		t.Fatalf("Domain = %q", creds.Domain)
	}
	if want := "_acme-challenge.ratchet.example.com CNAME abc-123.auth.acme-dns.io."; creds.CNAMERecord() != want {
		t.Fatalf("CNAMERecord = %q, want %q", creds.CNAMERecord(), want)
	}

	credPath := filepath.Join(t.TempDir(), "tls", "acme-dns.json")
	if err := SaveACMEDNSCredentials(credPath, creds); err != nil {
		t.Fatalf("SaveACMEDNSCredentials: %v", err)
	}
	st, err := os.Stat(credPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("creds perm = %04o, want 0600", perm)
	}
	loaded, err := LoadACMEDNSCredentials(credPath)
	if err != nil {
		t.Fatalf("LoadACMEDNSCredentials: %v", err)
	}
	if loaded.Password != "p-secret" || loaded.SubDomain != "abc-123" {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	// Verify libdns v1 AcmeDNSProvider AppendRecords + DeleteRecords.
	prov := &AcmeDNSProvider{Creds: loaded, HTTPClient: srv.Client()}
	recs := []libdns.Record{libdns.TXT{Name: "_acme-challenge", Text: "token-xyz-1234567890"}}
	appended, err := prov.AppendRecords(ctx, "ratchet.example.com.", recs)
	if err != nil || len(appended) != 1 {
		t.Fatalf("AppendRecords: err=%v len=%d", err, len(appended))
	}
	mu.Lock()
	if gotUser != "u-1234" || gotKey != "p-secret" || gotSub != "abc-123" || gotTXT != "token-xyz-1234567890" {
		t.Fatalf("update received user=%q key=%q sub=%q txt=%q", gotUser, gotKey, gotSub, gotTXT)
	}
	mu.Unlock()
	if del, err := prov.DeleteRecords(ctx, "ratchet.example.com.", recs); err != nil || len(del) != 1 {
		t.Fatalf("DeleteRecords: err=%v len=%d", err, len(del))
	}

	// Verify CNAME check (match and mismatch).
	actual, ok, err := CheckACMEDNSCNAME(ctx, stubCNAMEResolver{cname: "ABC-123.auth.acme-dns.io."}, "ratchet.example.com", creds.FullDomain)
	if err != nil || !ok || actual != "abc-123.auth.acme-dns.io" {
		t.Fatalf("CheckACMEDNSCNAME match: actual=%q ok=%v err=%v", actual, ok, err)
	}
	_, ok, err = CheckACMEDNSCNAME(ctx, stubCNAMEResolver{cname: "wrong.example.net."}, "ratchet.example.com", creds.FullDomain)
	if err != nil || ok {
		t.Fatalf("CheckACMEDNSCNAME mismatch should be ok=false, got ok=%v err=%v", ok, err)
	}
}

func writeSelfSignedPair(t *testing.T, certPath, keyPath, cn string, notAfter time.Time) *x509.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func TestFileCertReloaderRotationAndFallback(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	exp1 := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	writeSelfSignedPair(t, certPath, keyPath, "v1.localhost", exp1)

	rel, err := NewFileCertReloader(certPath, keyPath)
	if err != nil {
		t.Fatalf("NewFileCertReloader: %v", err)
	}
	rel.statInterval = 0 // check immediately in test

	c1, err := rel.GetCertificate(nil)
	if err != nil || c1.Leaf.Subject.CommonName != "v1.localhost" {
		t.Fatalf("initial cert CN = %v, err = %v", c1, err)
	}
	gotExp, err := rel.CertExpiry()
	if err != nil || !gotExp.UTC().Equal(exp1.UTC()) {
		t.Fatalf("CertExpiry = %v, want %v (err=%v)", gotExp, exp1, err)
	}

	// Corrupt the cert file mid-write: Reload fails, GetCertificate preserves v1.
	if err := os.WriteFile(certPath, []byte("not-a-pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rel.Reload(); err == nil {
		t.Fatalf("expected Reload error on corrupt PEM")
	}
	cStill, err := rel.GetCertificate(nil)
	if err != nil || cStill.Leaf.Subject.CommonName != "v1.localhost" {
		t.Fatalf("expected fallback to v1.localhost, got %v err=%v", cStill, err)
	}

	// Write a fresh rotated v2 cert with bumped mtime -> auto-reloads cleanly.
	exp2 := time.Now().Add(90 * 24 * time.Hour).Truncate(time.Second)
	writeSelfSignedPair(t, certPath, keyPath, "v2.localhost", exp2)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, future, future)
	_ = os.Chtimes(keyPath, future, future)

	c2, err := rel.GetCertificate(nil)
	if err != nil || c2.Leaf.Subject.CommonName != "v2.localhost" {
		t.Fatalf("rotated cert CN = %v, err = %v", c2, err)
	}
}

func TestManagerServeHTTPSAndWSS(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	leaf := writeSelfSignedPair(t, certPath, keyPath, "localhost", time.Now().Add(24*time.Hour))

	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	httpsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// Handler serving both regular HTTPS (HTTP/2 capable) and RFC 6455 hijack WS.
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		rc := http.NewResponseController(w)
		conn, brw, err := rc.Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = brw.Flush()
	})

	cfg := config.Config{
		TLSMode:     "files",
		TLSCertFile: certPath,
		TLSKeyFile:  keyPath,
	}
	mgr := NewManager(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- mgr.ServeListeners(ctx, httpsLn, mux)
	}()

	// 1. HTTPS GET over HTTP/2 succeeds.
	h2Client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: "localhost"},
		},
	}
	resp, err := h2Client.Get("https://" + httpsLn.Addr().String() + "/ping")
	if err != nil {
		t.Fatalf("HTTPS GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "pong" {
		t.Fatalf("HTTPS GET = %d %q", resp.StatusCode, string(body))
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 on normal HTTPS request, got %s", resp.Proto)
	}

	// 2. Real WSS (HTTP/1.1 ALPN) WebSocket hijack succeeds over TLS.
	tlsConn, err := tls.Dial("tcp", httpsLn.Addr().String(), &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
		NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatalf("WSS tls dial: %v", err)
	}
	defer tlsConn.Close()
	reqStr := "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := tlsConn.Write([]byte(reqStr)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(tlsConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("WSS handshake failed: status=%q err=%v", statusLine, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ServeListeners shutdown err: %v", err)
	}
}

func TestServeListenersWithH2Bounce(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	leaf := writeSelfSignedPair(t, certPath, keyPath, "localhost", time.Now().Add(24*time.Hour))

	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	httpsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bounceLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = httpsLn.Close()
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})

	cfg := config.Config{
		TLSMode:     "files",
		TLSCertFile: certPath,
		TLSKeyFile:  keyPath,
	}
	mgr := NewManager(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- mgr.ServeListenersWithBounce(ctx, httpsLn, bounceLn, mux)
	}()

	// Main HTTPS listener serves the real app.
	h2Client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: "localhost"},
		},
	}
	resp, err := h2Client.Get("https://" + httpsLn.Addr().String() + "/ping")
	if err != nil {
		t.Fatalf("HTTPS GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "pong" {
		t.Fatalf("HTTPS GET = %d %q", resp.StatusCode, string(body))
	}

	// Companion H2 bounce listener replies 421 Misdirected Request, no-store,
	// and closes the connection so misdirected/coalesced HTTP/2 clients retry
	// over a fresh TLS passthrough handshake.
	plainClient := &http.Client{Timeout: 5 * time.Second}
	bresp, err := plainClient.Get("http://" + bounceLn.Addr().String() + "/anything")
	if err != nil {
		t.Fatalf("bounce GET: %v", err)
	}
	_, _ = io.ReadAll(bresp.Body)
	_ = bresp.Body.Close()
	if bresp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("bounce status = %d, want %d", bresp.StatusCode, http.StatusMisdirectedRequest)
	}
	if cc := bresp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("bounce Cache-Control = %q, want no-store", cc)
	}
	if !bresp.Close {
		t.Fatalf("bounce response should close connection (Connection: close)")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ServeListenersWithBounce shutdown err: %v", err)
	}
}
