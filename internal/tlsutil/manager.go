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

	// acmeDNSCreds is set in acme-dns mode; used to gate issuance on the
	// _acme-challenge CNAME being published.
	acmeDNSCreds *ACMEDNSCredentials

	// Overridable for tests.
	resolver        CNAMEResolver
	dnsPollInterval time.Duration
	dnsLogInterval  time.Duration
	retryBackoff    func(attempt int) time.Duration
	manage          func(ctx context.Context, domain string) error
}

// obtainRetryBackoff returns the wait before retry number attempt (1-based)
// after a failed certificate obtain: 5m, 10m, 20m, ... capped at 6h. This keeps
// Ratchet well inside Let's Encrypt's "5 failed authorizations per identifier
// per hour" limit instead of hammering the CA from a restart loop.
func obtainRetryBackoff(attempt int) time.Duration {
	d := 5 * time.Minute
	for i := 1; i < attempt && d < 6*time.Hour; i++ {
		d *= 2
	}
	if d > 6*time.Hour {
		d = 6 * time.Hour
	}
	return d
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
			m.acmeDNSCreds = &creds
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
		// certmagic only advertises acme-tls/1 (for TLS-ALPN-01); browsers need
		// h2/http1.1 or the handshake fails with "no application protocol".
		tlsCfg.NextProtos = append([]string{"h2", "http/1.1"}, tlsCfg.NextProtos...)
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

// H2BounceHandler returns an http.Handler that answers every request with
// HTTP 421 Misdirected Request and Connection: close. Mounted behind a
// companion Traefik HTTP router for a TCP TLS-passthrough hostname, it tells
// HTTP/2 clients (RFC 9113 §9.1.2) that reused or coalesced a
// Traefik-terminated connection to transparently retry on a fresh TLS
// connection so Traefik's HostSNI passthrough router can take over.
func H2BounceHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte("Misdirected Request: reconnect over TLS passthrough\n"))
	})
}

// Serve binds the configured HTTPS listener (plus the optional H2 421 bounce
// listener when H2BounceAddr is configured) and serves handler until ctx is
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

	var bounceLn net.Listener
	if bounceAddr := strings.TrimSpace(m.cfg.H2BounceAddr); bounceAddr != "" {
		bounceLn, err = net.Listen("tcp", bounceAddr)
		if err != nil {
			_ = mainLn.Close()
			return fmt.Errorf("listen h2 bounce %q: %w", bounceAddr, err)
		}
	}

	err = m.ServeListenersWithBounce(ctx, mainLn, bounceLn, handler)
	if err != nil {
		_ = mainLn.Close()
		if bounceLn != nil {
			_ = bounceLn.Close()
		}
	}
	return err
}

// ServeListeners serves handler on a pre-bound TCP listener (ideal for
// ephemeral :0 port tests).
func (m *Manager) ServeListeners(ctx context.Context, mainLn net.Listener, handler http.Handler) error {
	return m.ServeListenersWithBounce(ctx, mainLn, nil, handler)
}

// ServeListenersWithBounce serves handler on mainLn and optionally serves
// H2BounceHandler on bounceLn when non-nil.
func (m *Manager) ServeListenersWithBounce(ctx context.Context, mainLn, bounceLn net.Listener, handler http.Handler) error {
	tlsCfg, acmeDomain, err := m.initTLSConfig(mainLn.Addr().String())
	if err != nil {
		return err
	}
	return m.serveWithTLSConfig(ctx, mainLn, bounceLn, handler, tlsCfg, acmeDomain)
}

func (m *Manager) serveWithTLSConfig(ctx context.Context, mainLn, bounceLn net.Listener, handler http.Handler, tlsCfg *tls.Config, acmeDomain string) error {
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

	var bounceSrv *http.Server
	if bounceLn != nil {
		bounceSrv = &http.Server{
			Addr:              bounceLn.Addr().String(),
			Handler:           H2BounceHandler(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       5 * time.Second,
			MaxHeaderBytes:    16 << 10,
		}
		bounceSrv.SetKeepAlivesEnabled(false)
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
	go func() {
		err := mainSrv.Serve(tls.NewListener(mainLn, tlsCfg))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		} else {
			errCh <- nil
		}
	}()
	if bounceSrv != nil {
		go func() {
			err := bounceSrv.Serve(bounceLn)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("h2 bounce server: %w", err)
			}
		}()
	}

	shutdownAll := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mainSrv.Shutdown(shutCtx)
		if bounceSrv != nil {
			_ = bounceSrv.Shutdown(shutCtx)
		}
	}

	// Obtain/manage ACME certificates AFTER the live listener is serving so
	// certmagic delegates TLS-ALPN-01 challenges directly to our
	// PROXY-protocol-aware listener instead of binding a raw socket without
	// PROXY protocol support. Issuance runs in the background: a failure is
	// retried with backoff rather than exiting, because a container restart
	// loop would re-hit the CA on every start and trip its rate limits.
	if acmeDomain != "" {
		go m.obtainLoop(ctx, acmeDomain)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}

	shutdownAll()
	return runErr
}

// obtainLoop waits until issuance can plausibly succeed, then obtains/manages
// the certificate for domain, retrying failures with obtainRetryBackoff until
// it succeeds or ctx is cancelled.
func (m *Manager) obtainLoop(ctx context.Context, domain string) {
	mode := m.cfg.EffectiveTLSMode()
	if m.acmeDNSCreds != nil && !m.hasStoredCert(ctx, domain) {
		if !m.waitForACMEDNSCNAME(ctx, domain) {
			return
		}
	}
	manage := m.manage
	if manage == nil {
		manage = func(ctx context.Context, d string) error { return m.magic.ManageSync(ctx, []string{d}) }
	}
	backoff := m.retryBackoff
	if backoff == nil {
		backoff = obtainRetryBackoff
	}
	for attempt := 1; ; attempt++ {
		err := manage(ctx, domain)
		if err == nil {
			log.Printf("ratchet: TLS certificate ready for %s (%s)", domain, mode)
			return
		}
		if ctx.Err() != nil {
			return
		}
		wait := backoff(attempt)
		log.Printf("ratchet: tls %s: obtaining certificate for %q failed (attempt %d), retrying in %s: %v", mode, domain, attempt, wait, err)
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// hasStoredCert reports whether a certificate for domain is already in
// certmagic storage (in which case startup must not block on DNS checks).
func (m *Manager) hasStoredCert(ctx context.Context, domain string) bool {
	if m.magic == nil || m.issuer == nil {
		return false
	}
	return m.magic.Storage.Exists(ctx, certmagic.StorageKeys.SiteCert(m.issuer.IssuerKey(), domain))
}

// waitForACMEDNSCNAME blocks until _acme-challenge.<domain> CNAMEs to the
// registered acme-dns fulldomain, so no ACME order is placed (and no failed
// authorization is counted against the rate limit) before DNS is ready.
// Returns false if ctx is cancelled first.
func (m *Manager) waitForACMEDNSCNAME(ctx context.Context, domain string) bool {
	poll := m.dnsPollInterval
	if poll <= 0 {
		poll = 30 * time.Second
	}
	logEvery := m.dnsLogInterval
	if logEvery <= 0 {
		logEvery = 5 * time.Minute
	}
	creds := *m.acmeDNSCreds
	if creds.Domain == "" {
		creds.Domain = domain
	}
	var lastLog time.Time
	for {
		lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		actual, ok, err := CheckACMEDNSCNAME(lookupCtx, m.resolver, domain, creds.FullDomain)
		cancel()
		if ok {
			log.Printf("ratchet: tls acme-dns: found _acme-challenge.%s -> %s; requesting certificate", domain, actual)
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if lastLog.IsZero() || time.Since(lastLog) >= logEvery {
			lastLog = time.Now()
			found := "no CNAME found"
			if err == nil && actual != "" {
				found = fmt.Sprintf("found %q", actual)
			}
			log.Printf("ratchet: tls acme-dns: waiting for DNS (%s) before requesting a certificate; publish this record:\n    %s", found, creds.CNAMERecord())
		}
		if !sleepCtx(ctx, poll) {
			return false
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
