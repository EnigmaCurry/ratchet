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

// Manager owns Ratchet's HTTPS listener and certificate lifecycle across
// all TLS modes (selfsigned, files, acme-alpn, acme-dns).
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

// initTLSConfig initializes the active TLS strategy and returns the *tls.Config
// to attach to the HTTPS server plus the ACME domain to manage (empty for
// selfsigned/files). It does NOT invoke ManageSync yet so Serve() can bind and
// start the PROXY-protocol-aware TLS listener before ACME challenges run.
func (m *Manager) initTLSConfig(listenAddr string) (*tls.Config, string, error) {
	mode := m.cfg.EffectiveTLSMode()
	switch mode {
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
			return nil, "", err
		}
		return &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{*cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}, "", nil

	case "files":
		rel, err := NewFileCertReloader(m.cfg.TLSCertFile, m.cfg.TLSKeyFile)
		if err != nil {
			return nil, "", err
		}
		m.reloader = rel
		return &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: rel.GetCertificate,
			NextProtos:     []string{"h2", "http/1.1"},
		}, "", nil

	case "acme-alpn", "acme-dns":
		domain := m.cfg.EffectiveTLSDomain()
		if domain == "" {
			return nil, "", fmt.Errorf("tls %s: no valid public domain configured", mode)
		}
		storageDir := strings.TrimSpace(m.cfg.TLSStorageDir)
		if storageDir == "" {
			return nil, "", fmt.Errorf("tls %s: TLS storage directory is empty", mode)
		}
		if err := os.MkdirAll(storageDir, 0o700); err != nil {
			return nil, "", fmt.Errorf("tls %s: create storage dir %q: %w", mode, storageDir, err)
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
			CA:                   ca,
			Email:                strings.TrimSpace(m.cfg.ACMEEmail),
			Agreed:               true,
			DisableHTTPChallenge: true, // Ratchet never serves plain HTTP (no port 80).
		}
		if listenAddr == "" {
			listenAddr = m.cfg.EffectiveListenAddr()
		}
		if host, portStr, perr := net.SplitHostPort(listenAddr); perr == nil {
			if host != "" && host != "0.0.0.0" && host != "::" {
				tmpl.ListenHost = host
			}
			if p, nerr := strconv.Atoi(portStr); nerr == nil && p > 0 && p != 443 {
				tmpl.AltTLSALPNPort = p
			}
		}
		if mode == "acme-dns" {
			creds, err := LoadACMEDNSCredentials(m.cfg.ACMEDNSCredentialsFile)
			if err != nil {
				return nil, "", fmt.Errorf("tls acme-dns: load credentials %q (run `ratchet tls acme-dns register` first): %w", m.cfg.ACMEDNSCredentialsFile, err)
			}
			if creds.ServerURL == "" {
				creds.ServerURL = m.cfg.ACMEDNSServer
			}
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

		tlsCfg := cmCfg.TLSConfig()
		tlsCfg.MinVersion = tls.VersionTLS12
		return tlsCfg, domain, nil

	default:
		return nil, "", fmt.Errorf("tls: unknown mode %q", mode)
	}
}

// BuildTLSConfig initializes the active TLS strategy (including synchronous
// ACME issuance when configured) and returns the *tls.Config to attach to the
// HTTPS server. Ratchet is always HTTPS-only.
func (m *Manager) BuildTLSConfig(ctx context.Context) (*tls.Config, error) {
	tlsCfg, domain, err := m.initTLSConfig(m.cfg.EffectiveListenAddr())
	if err != nil {
		return nil, err
	}
	if domain != "" {
		if err := m.magic.ManageSync(ctx, []string{domain}); err != nil {
			return nil, fmt.Errorf("tls %s: manage certificate for %q: %w", m.cfg.EffectiveTLSMode(), domain, err)
		}
	}
	return tlsCfg, nil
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

// Serve binds the configured HTTPS listener and serves handler until ctx is
// cancelled, gracefully shutting down within 10 seconds.
// For ACME modes (acme-alpn / acme-dns), the HTTPS listener (including
// ProxyProtoListener when configured) is bound and serving BEFORE ManageSync
// runs so TLS-ALPN-01 challenges arriving through Traefik TCP TLS passthrough
// with PROXY protocol v2 are decoded and answered on first boot as well as
// renewal.
func (m *Manager) Serve(ctx context.Context, handler http.Handler) error {
	mainAddr := m.cfg.EffectiveListenAddr()
	mainLn, err := net.Listen("tcp", mainAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", mainAddr, err)
	}

	err = m.ServeListeners(ctx, mainLn, handler)
	if err != nil {
		_ = mainLn.Close()
	}
	return err
}

// ServeListeners serves handler on a pre-bound TCP listener (ideal for
// ephemeral :0 port tests).
func (m *Manager) ServeListeners(ctx context.Context, mainLn net.Listener, handler http.Handler) error {
	tlsCfg, acmeDomain, err := m.initTLSConfig(mainLn.Addr().String())
	if err != nil {
		return err
	}
	return m.serveWithTLSConfig(ctx, mainLn, handler, tlsCfg, acmeDomain)
}

func (m *Manager) serveWithTLSConfig(ctx context.Context, mainLn net.Listener, handler http.Handler, tlsCfg *tls.Config, acmeDomain string) error {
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

	errCh := make(chan error, 1)
	go func() {
		err := mainSrv.Serve(tls.NewListener(mainLn, tlsCfg))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		} else {
			errCh <- nil
		}
	}()

	shutdownAll := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mainSrv.Shutdown(shutCtx)
	}

	// Obtain/manage ACME certificates AFTER the live listener is serving so
	// certmagic delegates TLS-ALPN-01 challenges directly to our
	// PROXY-protocol-aware listener instead of binding a raw socket without
	// PROXY protocol support.
	if acmeDomain != "" {
		manageErrCh := make(chan error, 1)
		go func() {
			manageErrCh <- m.magic.ManageSync(ctx, []string{acmeDomain})
		}()
		select {
		case <-ctx.Done():
			shutdownAll()
			return nil
		case runErr := <-errCh:
			shutdownAll()
			return runErr
		case manageErr := <-manageErrCh:
			if manageErr != nil {
				shutdownAll()
				return fmt.Errorf("tls %s: manage certificate for %q: %w", m.cfg.EffectiveTLSMode(), acmeDomain, manageErr)
			}
			log.Printf("ratchet: TLS certificate ready for %s (%s)", acmeDomain, m.cfg.EffectiveTLSMode())
		}
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}

	shutdownAll()
	return runErr
}
