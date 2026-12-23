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
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/caddyserver/certmagic"
)

// Manager owns Ratchet's HTTPS listener and certificate lifecycle across
// all TLS modes (selfsigned, files, acme-alpn, acme-dns).
type Manager struct {
	cfg    config.Config
	issuer *certmagic.ACMEIssuer
	magic  *certmagic.Config

	// reloader is set in files mode once the certificate files are loaded;
	// HandleSIGHUP reads it from another goroutine.
	reloader atomic.Pointer[FileCertReloader]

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

// HandleSIGHUP acts on every signal received from hup until hup is closed. In
// files mode it always reloads the certificate files. The other modes have
// nothing to reload: there it calls terminalClosed, which is set when the
// server runs in a terminal and should stop with it, or only logs when
// terminalClosed is nil (a service, a container, nohup). The caller registers
// hup with signal.Notify, which is what keeps SIGHUP from ending the process,
// and does so before the slow parts of start-up, so this may run before Serve.
func (m *Manager) HandleSIGHUP(hup <-chan os.Signal, terminalClosed func()) {
	mode := m.cfg.EffectiveTLSMode()
	for range hup {
		if mode != "files" {
			if terminalClosed != nil {
				log.Printf("ratchet: SIGHUP while running in a terminal: shutting down")
				terminalClosed()
				continue
			}
			log.Printf("ratchet: SIGHUP ignored: nothing to reload in TLS mode %s (restart to apply configuration changes)", mode)
			continue
		}
		rel := m.reloader.Load()
		if rel == nil {
			log.Printf("ratchet: SIGHUP during start-up: TLS certificate files are not loaded yet and will be read when the listener starts")
			continue
		}
		if err := rel.Reload(); err != nil {
			log.Printf("ratchet: tls reload on SIGHUP failed (keeping previous cert): %v", err)
		} else {
			log.Printf("ratchet: reloaded TLS certificate files on SIGHUP")
		}
	}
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
		// Pod Preview: every preview hostname is under this wildcard. An
		// existing certificate without it is regenerated.
		if w := m.cfg.PreviewWildcard(); w != "" {
			hosts = append(hosts, w)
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
		m.reloader.Store(rel)
		if w := m.cfg.PreviewWildcard(); w != "" {
			// Not fatal: the files can be replaced and reloaded with SIGHUP.
			if cert, cerr := rel.GetCertificate(nil); cerr != nil || cert == nil || !certCoversHosts(cert.Leaf, []string{w}) {
				log.Printf("ratchet: tls files: WARNING: the certificate in %s does not cover %s, so Pod Preview hostnames will fail TLS; add that name to the certificate and reload (SIGHUP)", m.cfg.TLSCertFile, w)
			}
		}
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
		for _, d := range m.acmeNames(domain) {
			if err := m.magic.ManageSync(ctx, []string{d}); err != nil {
				return nil, fmt.Errorf("tls %s: manage certificate for %q: %w", m.cfg.EffectiveTLSMode(), d, err)
			}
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
	// PROXY protocol support. Issuance runs in the background: a failure is
	// retried with backoff rather than exiting, because a container restart
	// loop would re-hit the CA on every start and trip its rate limits.
	if acmeDomain != "" {
		for _, d := range m.acmeNames(acmeDomain) {
			go m.obtainLoop(ctx, d)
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

// acmeNames returns the names to obtain certificates for: the main domain
// and, when Pod Preview is on, the preview wildcard. They are separate
// certificates with separate obtain loops, so the main certificate is never
// held up by preview DNS that is not published yet.
func (m *Manager) acmeNames(domain string) []string {
	names := []string{domain}
	// Only DNS-01 can issue a wildcard (config.Validate rejects acme-alpn).
	if w := m.cfg.PreviewWildcard(); w != "" && m.cfg.EffectiveTLSMode() == "acme-dns" {
		names = append(names, w)
	}
	return names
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
//
// A wildcard is validated at its base name (*.example.com is challenged at
// _acme-challenge.example.com), and every name shares the one acme-dns
// registration: each just needs its own CNAME to the same fulldomain.
func (m *Manager) waitForACMEDNSCNAME(ctx context.Context, domain string) bool {
	domain = strings.TrimPrefix(domain, "*.")
	poll := m.dnsPollInterval
	if poll <= 0 {
		poll = 30 * time.Second
	}
	logEvery := m.dnsLogInterval
	if logEvery <= 0 {
		logEvery = 5 * time.Minute
	}
	creds := *m.acmeDNSCreds
	creds.Domain = domain // the record to publish is for the name being waited on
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
