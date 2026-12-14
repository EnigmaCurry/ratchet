package tlsutil

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

func TestEnsureSelfSignedCertAndServe(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "selfsigned.crt")
	keyPath := filepath.Join(dir, "selfsigned.key")

	c1, err := EnsureSelfSignedCert(certPath, keyPath, []string{"dev.example.com"})
	if err != nil {
		t.Fatalf("EnsureSelfSignedCert: %v", err)
	}
	if err := c1.Leaf.VerifyHostname("dev.example.com"); err != nil {
		t.Fatalf("missing SAN dev.example.com: %v", err)
	}
	if err := c1.Leaf.VerifyHostname("localhost"); err != nil {
		t.Fatalf("missing SAN localhost: %v", err)
	}
	st, err := os.Stat(keyPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key perm = %v err=%v, want 0600", st, err)
	}

	c2, err := EnsureSelfSignedCert(certPath, keyPath, []string{"dev.example.com"})
	if err != nil || c1.Leaf.SerialNumber.Cmp(c2.Leaf.SerialNumber) != 0 {
		t.Fatalf("expected persisted self-signed cert reuse, err=%v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(config.Config{
		DataDir:       dir,
		TLSMode:       "selfsigned",
		TLSStorageDir: filepath.Join(dir, "tls", "certmagic"),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("dev-tls-ok")) })
	done := make(chan error, 1)
	go func() { done <- mgr.ServeListeners(ctx, ln, nil, mux) }()

	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := c.Get("https://" + ln.Addr().String() + "/ok")
	if err != nil {
		t.Fatalf("selfsigned GET: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "dev-tls-ok" {
		t.Fatalf("body = %q, want dev-tls-ok", string(b))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
