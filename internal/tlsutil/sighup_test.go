package tlsutil

import (
	"bytes"
	"context"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForLog(t *testing.T, logs *syncBuffer, want string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(logs.String(), want) {
			return
		}
	}
	t.Fatalf("log never contained %q; log: %q", want, logs.String())
}

// startSIGHUPManager serves cfg on loopback with real SIGHUPs to this process
// delivered to the manager, as main does. The signal is sent once before the
// server starts and must be survived too.
func startSIGHUPManager(t *testing.T, cfg config.Config, terminalClosed func(), startupLog string) (addr string, logs *syncBuffer, served <-chan error) {
	t.Helper()
	logs = &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	mgr := NewManager(cfg)
	mgr.manage = func(context.Context, string) error { return nil } // no ACME traffic
	mgr.resolver = stubCNAMEResolver{cname: "abc.auth.example.org"}

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		mgr.HandleSIGHUP(hup, terminalClosed)
	}()
	t.Cleanup(func() {
		signal.Stop(hup)
		close(hup)
		<-handled
	})
	sendSIGHUP(t)
	waitForLog(t, logs, startupLog)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- mgr.ServeListeners(ctx, ln, http.NotFoundHandler())
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return ln.Addr().String(), logs, done
}

func sendSIGHUP(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
}

func servedCN(t *testing.T, addr string) string {
	t.Helper()
	d := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].Subject.CommonName
}

func TestSIGHUPIsHarmlessOutsideFilesMode(t *testing.T) {
	for _, mode := range []string{"selfsigned", "acme-alpn", "acme-dns"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.Config{
				DataDir:                dir,
				TLSMode:                mode,
				TLSStorageDir:          filepath.Join(dir, "tls", "certmagic"),
				ACMEDNSCredentialsFile: filepath.Join(dir, "acme-dns.json"),
			}
			if mode != "selfsigned" {
				cfg.TLSDomain = "ratchet.example.com"
			}
			if mode == "acme-dns" {
				creds := ACMEDNSCredentials{ServerURL: "http://127.0.0.1:1", Domain: cfg.TLSDomain, Username: "u", Password: "p", SubDomain: "abc", FullDomain: "abc.auth.example.org"}
				if err := SaveACMEDNSCredentials(cfg.ACMEDNSCredentialsFile, creds); err != nil {
					t.Fatal(err)
				}
			}
			ignored := "SIGHUP ignored: nothing to reload in TLS mode " + mode
			addr, logs, served := startSIGHUPManager(t, cfg, nil, ignored)

			// answers checks that the server still handles TLS. The ACME modes
			// have no certificate here, so they answer with a TLS alert.
			answers := func() {
				t.Helper()
				if mode == "selfsigned" {
					servedCN(t, addr)
					return
				}
				d := &net.Dialer{Timeout: 5 * time.Second}
				_, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: cfg.TLSDomain})
				if err == nil || !strings.Contains(err.Error(), "remote error: tls:") {
					t.Fatalf("want a TLS alert from the server, got %v", err)
				}
			}
			answers()
			for i := 2; i <= 3; i++ {
				sendSIGHUP(t)
				for deadline := time.Now().Add(10 * time.Second); strings.Count(logs.String(), ignored) < i; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("SIGHUP %d not logged; log: %q", i, logs.String())
					}
				}
				answers()
			}
			select {
			case err := <-served:
				t.Fatalf("server stopped after SIGHUP: %v", err)
			default:
			}
		})
	}
}

// In a terminal, SIGHUP stops the server in the modes with nothing to reload.
func TestSIGHUPInTerminalStopsOutsideFilesMode(t *testing.T) {
	for _, mode := range []string{"selfsigned", "acme-alpn", "acme-dns"} {
		t.Run(mode, func(t *testing.T) {
			hup := make(chan os.Signal, 1)
			hup <- syscall.SIGHUP
			close(hup)
			closed := 0
			NewManager(config.Config{TLSMode: mode}).HandleSIGHUP(hup, func() { closed++ })
			if closed != 1 {
				t.Fatalf("terminalClosed called %d times, want 1", closed)
			}
		})
	}
}

func TestSIGHUPReloadsCertificateFiles(t *testing.T) {
	t.Run("service", func(t *testing.T) { testSIGHUPReload(t, nil) })
	t.Run("terminal", func(t *testing.T) {
		testSIGHUPReload(t, func() { t.Error("SIGHUP in files mode stopped the server") })
	})
}

func testSIGHUPReload(t *testing.T, terminalClosed func()) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	exp := time.Now().Add(24 * time.Hour)
	writeSelfSignedPair(t, certPath, keyPath, "v1.localhost", exp)

	cfg := config.Config{TLSMode: "files", TLSCertFile: certPath, TLSKeyFile: keyPath}
	addr, logs, _ := startSIGHUPManager(t, cfg, terminalClosed, "SIGHUP during start-up")
	if cn := servedCN(t, addr); cn != "v1.localhost" {
		t.Fatalf("initial CN = %q", cn)
	}

	// The log line proves the signal did the reload, not the periodic check.
	writeSelfSignedPair(t, certPath, keyPath, "v2.localhost", exp)
	sendSIGHUP(t)
	waitForLog(t, logs, "reloaded TLS certificate files on SIGHUP")
	if cn := servedCN(t, addr); cn != "v2.localhost" {
		t.Fatalf("CN after SIGHUP = %q, want v2.localhost", cn)
	}

	if err := os.WriteFile(certPath, []byte("not-a-pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	sendSIGHUP(t)
	waitForLog(t, logs, "tls reload on SIGHUP failed (keeping previous cert)")
	if cn := servedCN(t, addr); cn != "v2.localhost" {
		t.Fatalf("CN after failed reload = %q, want v2.localhost", cn)
	}
}
