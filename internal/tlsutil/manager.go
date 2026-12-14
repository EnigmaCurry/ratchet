package tlsutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/caddyserver/certmagic"
)

// Manager owns Ratchet's HTTP/HTTPS listeners and certificate lifecycle across
// all TLS modes (off, files, acme, acme-dns).
type Manager struct {
	cfg      config.Config
	reloader *FileCertReloader
	issuer   *certmagic.ACMEIssuer
	magic    *certmagic.Config
}

// NewManager creates a TLS Manager from cfg.
func NewManager(cfg config.Config) *Manager {
	return &Manager{cfg: cfg}
}

// BuildTLSConfig initializes the active TLS strategy and returns the
// *tls.Config to attach to the HTTPS server (or nil when TLSMode == "off").
func (m *Manager) BuildTLSConfig(ctx context.Context) (*tls.Config, error) {
	mode := m.cfg.EffectiveTLSMode()
	switch mode {
	case "off":
		return nil, nil

	case "selfsigned":
		baseDir := filepath.Dir(strings.TrimSpace(m.cfg.TLSStorageDir))
		if baseDir == "" || baseDir == "." {
			baseDir = filepath.Join(m.cfg.DataDir, "tls")
		}
		var hosts []string
		if d := m.cfg.EffectiveTLSDomain(); d != "" {
			hosts = append(hosts, d)
		}
		cert, err := EnsureSelfSignedCert(filepath.Join(baseDir, "selfsigned.crt"), filepath.Join(baseDir, "selfsigned.key"), hosts)
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{*cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}, nil

	case "files":
		rel, err := NewFileCertReloader(m.cfg.TLSCertFile, m.cfg.TLSKeyFile)
		if err != nil {
			return nil, err
		}
		m.reloader = rel
		return &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: rel.GetCertificate,
			NextProtos:     []string{"h2", "http/1.1"},
		}, nil

	case "acme", "acme-alpn", "acme-dns":
		domain := m.cfg.EffectiveTLSDomain()
		if domain == "" {
			return nil, fmt.Errorf("tls %s: no valid public domain configured", mode)
		}
		storageDir := strings.TrimSpace(m.cfg.TLSStorageDir)
		if storageDir == "" {
			return nil, fmt.Errorf("tls %s: TLS storage directory is empty", mode)
		}
		if err := os.MkdirAll(storageDir, 0o700); err != nil {
			return nil, fmt.Errorf("tls %s: create storage dir %q: %w", mode, storageDir, err)
		}

		storage := &certmagic.FileStorage{Path: storageDir}
		cache := certmagic.NewCache(certmagic.CacheOptions{
			GetConfigForCert: func(_ certmagic.Certificate) (*certmagic.Config, error) {
				return m.magic, nil
			},
		})
		cmCfg := certmagic.New(cache, certmagic.Config{
			Storage: storage,
		})

		ca := certmagic.LetsEncryptProductionCA
		if m.cfg.ACMEStaging {
			ca = certmagic.LetsEncryptStagingCA
		}
		tmpl := certmagic.ACMEIssuer{
			CA:     ca,
			Email:  strings.TrimSpace(m.cfg.ACMEEmail),
			Agreed: true,
		}
		if _, portStr, perr := net.SplitHostPort(m.cfg.EffectiveListenAddr()); perr == nil {
			if p, nerr := strconv.Atoi(portStr); nerr == nil && p > 0 && p != 443 {
				tmpl.AltTLSALPNPort = p
			}
		}
		switch mode {
		case "acme-alpn":
			// TLS-ALPN-01 only: works directly through Traefik TCP TLS passthrough
			// on :443 without needing port :80 or DNS API credentials.
			tmpl.DisableHTTPChallenge = true
		case "acme-dns":
			creds, err := LoadACMEDNSCredentials(m.cfg.ACMEDNSCredentialsFile)
			if err != nil {
				return nil, fmt.Errorf("tls acme-dns: load credentials %q (run `ratchet tls acme-dns register` first): %w", m.cfg.ACMEDNSCredentialsFile, err)
			}
			if creds.ServerURL == "" {
				creds.ServerURL = m.cfg.ACMEDNSServer
			}
			tmpl.DisableHTTPChallenge = true
			tmpl.DisableTLSALPNChallenge = true
			tmpl.DNS01Solver = &certmagic.DNS01Solver{
				DNSManager: certmagic.DNSManager{
					DNSProvider:    &AcmeDNSProvider{Creds: creds},
					OverrideDomain: creds.FullDomain,
				},
			}
		}

		issuer := certmagic.NewACMEIssuer(cmCfg, tmpl)
		cmCfg.Issuers = []certmagic.Issuer{issuer}
		m.magic = cmCfg
		m.issuer = issuer

		if err := cmCfg.ManageSync(ctx, []string{domain}); err != nil {
			return nil, fmt.Errorf("tls %s: manage certificate for %q: %w", mode, domain, err)
		}

		tlsCfg := cmCfg.TLSConfig()
		tlsCfg.MinVersion = tls.VersionTLS12
		return tlsCfg, nil

	default:
		return nil, fmt.Errorf("tls: unknown mode %q", mode)
	}
}

// HTTPChallengeHandler serves ACME HTTP-01 challenges (when an ACME issuer is
// active) and redirects all other HTTP requests to HTTPS with 308 Permanent
// Redirect.
func (m *Manager) HTTPChallengeHandler(httpsListenAddr string) http.Handler {
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
			host = h
		}
		if host == "" {
			host = m.cfg.EffectiveTLSDomain()
		}
		targetHost := host
		if _, port, err := net.SplitHostPort(httpsListenAddr); err == nil && port != "" && port != "443" {
			targetHost = net.JoinHostPort(host, port)
		}
		target := "https://" + targetHost + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusPermanentRedirect)
	})
	if m.issuer != nil {
		return m.issuer.HTTPChallengeHandler(redirect)
	}
	return redirect
}

// newHardenedServer builds an *http.Server with internet-facing timeouts and
// header limits (WriteTimeout stays 0 for long-lived SSE/WebSocket streams).
func newHardenedServer(addr string, handler http.Handler, tlsCfg *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// Serve binds the configured listeners and serves handler until ctx is
// cancelled, gracefully shutting down all servers within 10 seconds.
func (m *Manager) Serve(ctx context.Context, handler http.Handler) error {
	tlsCfg, err := m.BuildTLSConfig(ctx)
	if err != nil {
		return err
	}

	mainAddr := m.cfg.EffectiveListenAddr()
	mainLn, err := net.Listen("tcp", mainAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", mainAddr, err)
	}

	var httpLn net.Listener
	if httpAddr := m.cfg.EffectiveHTTPListenAddr(); tlsCfg != nil && httpAddr != "" {
		httpLn, err = net.Listen("tcp", httpAddr)
		if err != nil {
			_ = mainLn.Close()
			return fmt.Errorf("listen http redirect %q: %w", httpAddr, err)
		}
	}

	return m.serveWithTLSConfig(ctx, mainLn, httpLn, handler, tlsCfg)
}

// ServeListeners serves handler on pre-bound listeners (ideal for ephemeral
// :0 port tests). BuildTLSConfig is invoked automatically.
func (m *Manager) ServeListeners(ctx context.Context, mainLn, httpLn net.Listener, handler http.Handler) error {
	tlsCfg, err := m.BuildTLSConfig(ctx)
	if err != nil {
		return err
	}
	return m.serveWithTLSConfig(ctx, mainLn, httpLn, handler, tlsCfg)
}

func (m *Manager) serveWithTLSConfig(ctx context.Context, mainLn, httpLn net.Listener, handler http.Handler, tlsCfg *tls.Config) error {
	// Wrap the raw TCP listener OUTSIDE tls.NewListener so trusted proxies
	// (e.g. Traefik TCP TLS passthrough with proxyProtocol.version=2) can
	// convey real client IPs before the TLS handshake begins.
	if len(m.cfg.ProxyProtocolTrustedCIDRs) > 0 {
		ppLn, err := NewProxyProtoListener(mainLn, m.cfg.ProxyProtocolTrustedCIDRs)
		if err != nil {
			return err
		}
		mainLn = ppLn
	}

	mainSrv := newHardenedServer(mainLn.Addr().String(), handler, tlsCfg)
	var httpSrv *http.Server
	if httpLn != nil && tlsCfg != nil {
		httpSrv = newHardenedServer(httpLn.Addr().String(), m.HTTPChallengeHandler(mainLn.Addr().String()), nil)
	}

	// Reload PEM files on SIGHUP when running in files mode.
	if m.reloader != nil {
		hupCh := make(chan os.Signal, 1)
		signal.Notify(hupCh, syscall.SIGHUP)
		defer signal.Stop(hupCh)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-hupCh:
					if err := m.reloader.Reload(); err != nil {
						log.Printf("ratchet: tls reload on SIGHUP failed (keeping previous cert): %v", err)
					} else {
						log.Printf("ratchet: reloaded TLS certificate files on SIGHUP")
					}
				}
			}
		}()
	}

	errCh := make(chan error, 2)
	if httpSrv != nil {
		go func() {
			if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http redirect server: %w", err)
			}
		}()
	}
	go func() {
		var err error
		if tlsCfg != nil {
			err = mainSrv.Serve(tls.NewListener(mainLn, tlsCfg))
		} else {
			err = mainSrv.Serve(mainLn)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		} else {
			errCh <- nil
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = mainSrv.Shutdown(shutCtx)
	if httpSrv != nil {
		_ = httpSrv.Shutdown(shutCtx)
	}
	return runErr
}
