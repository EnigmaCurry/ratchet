package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// FileCertReloader loads a PEM certificate and key pair from disk, caches the
// parsed tls.Certificate, and transparently reloads whenever file metadata
// changes or Reload() is called (e.g., on SIGHUP). If a reload encounters a
// transient mid-write read error, the last valid certificate remains active.
type FileCertReloader struct {
	certFile string
	keyFile  string

	mu            sync.RWMutex
	cert          *tls.Certificate
	certMtime     time.Time
	certSize      int64
	keyMtime      time.Time
	keySize       int64
	lastStatCheck time.Time
	statInterval  time.Duration
}

// NewFileCertReloader eagerly loads certFile and keyFile, failing fast if they
// cannot be parsed.
func NewFileCertReloader(certFile, keyFile string) (*FileCertReloader, error) {
	if certFile == "" || keyFile == "" {
		return nil, errors.New("tls files: certFile and keyFile are required")
	}
	r := &FileCertReloader{
		certFile:     certFile,
		keyFile:      keyFile,
		statInterval: 5 * time.Second,
	}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// Reload unconditionally reads and parses certFile and keyFile from disk. If
// loading fails, the previously cached certificate (if any) is preserved.
func (r *FileCertReloader) Reload() error {
	cst, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("tls files: stat cert %q: %w", r.certFile, err)
	}
	kst, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("tls files: stat key %q: %w", r.keyFile, err)
	}
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("tls files: load keypair: %w", err)
	}
	if len(pair.Certificate) > 0 {
		if leaf, perr := x509.ParseCertificate(pair.Certificate[0]); perr == nil {
			pair.Leaf = leaf
		}
	}
	r.mu.Lock()
	r.cert = &pair
	r.certMtime = cst.ModTime()
	r.certSize = cst.Size()
	r.keyMtime = kst.ModTime()
	r.keySize = kst.Size()
	r.lastStatCheck = time.Now()
	r.mu.Unlock()
	return nil
}

// GetCertificate satisfies tls.Config.GetCertificate, checking file mtimes at
// most once per statInterval and reloading when changed.
func (r *FileCertReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	now := time.Now()
	r.mu.RLock()
	cert := r.cert
	needStat := now.Sub(r.lastStatCheck) >= r.statInterval
	certMtime, certSize := r.certMtime, r.certSize
	keyMtime, keySize := r.keyMtime, r.keySize
	r.mu.RUnlock()

	if needStat {
		cst, cerr := os.Stat(r.certFile)
		kst, kerr := os.Stat(r.keyFile)
		if cerr == nil && kerr == nil {
			changed := !cst.ModTime().Equal(certMtime) || cst.Size() != certSize ||
				!kst.ModTime().Equal(keyMtime) || kst.Size() != keySize
			if changed {
				if err := r.Reload(); err == nil {
					r.mu.RLock()
					cert = r.cert
					r.mu.RUnlock()
				}
			} else {
				r.mu.Lock()
				r.lastStatCheck = now
				r.mu.Unlock()
			}
		}
	}
	if cert == nil {
		return nil, errors.New("tls files: no certificate loaded")
	}
	return cert, nil
}

// CertExpiry returns the leaf certificate's NotAfter timestamp.
func (r *FileCertReloader) CertExpiry() (time.Time, error) {
	r.mu.RLock()
	cert := r.cert
	r.mu.RUnlock()
	if cert == nil || len(cert.Certificate) == 0 {
		return time.Time{}, errors.New("tls files: no certificate loaded")
	}
	if cert.Leaf != nil {
		return cert.Leaf.NotAfter, nil
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return time.Time{}, err
	}
	return leaf.NotAfter, nil
}

// CoversHosts reports whether the currently loaded leaf certificate is valid
// for all of the given DNS hostnames or wildcard patterns (e.g. "*.preview.example.com").
func (r *FileCertReloader) CoversHosts(hosts ...string) bool {
	r.mu.RLock()
	cert := r.cert
	r.mu.RUnlock()
	if cert == nil || len(cert.Certificate) == 0 {
		return false
	}
	leaf := cert.Leaf
	if leaf == nil {
		var err error
		leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return false
		}
	}
	return certCoversHosts(leaf, hosts)
}
