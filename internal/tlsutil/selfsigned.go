package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EnsureSelfSignedCert loads an existing unexpired self-signed PEM pair from
// certPath/keyPath (when valid for >7 days and covering hosts), or generates
// and persists a fresh ECDSA P-256 certificate for dev/LAN HTTPS use without ACME.
func EnsureSelfSignedCert(certPath, keyPath string, hosts []string) (*tls.Certificate, error) {
	if pair, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && len(pair.Certificate) > 0 {
		if leaf, perr := x509.ParseCertificate(pair.Certificate[0]); perr == nil {
			pair.Leaf = leaf
			if time.Until(leaf.NotAfter) > 7*24*time.Hour && certCoversHosts(leaf, hosts) {
				return &pair, nil
			}
		}
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("selfsigned: generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("selfsigned: serial: %w", err)
	}

	dnsSet := map[string]bool{"localhost": true}
	ipList := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	ipSeen := map[string]bool{"127.0.0.1": true, "::1": true}
	cn := "localhost"
	for _, h := range hosts {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		if h == "" {
			continue
		}
		if ip := net.ParseIP(strings.Trim(h, "[]")); ip != nil {
			if !ipSeen[ip.String()] {
				ipSeen[ip.String()] = true
				ipList = append(ipList, ip)
			}
			continue
		}
		if cn == "localhost" {
			cn = h
		}
		dnsSet[h] = true
	}
	var dnsNames []string
	for d := range dnsSet {
		dnsNames = append(dnsNames, d)
	}

	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"Ratchet Self-Signed"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipList,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("selfsigned: create cert: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("selfsigned: marshal key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if certPath != "" && keyPath != "" {
		if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
			return nil, fmt.Errorf("selfsigned: mkdir: %w", err)
		}
		if err := writeAtomic(certPath, certPEM, 0o644); err != nil {
			return nil, fmt.Errorf("selfsigned: write cert: %w", err)
		}
		if err := writeAtomic(keyPath, keyPEM, 0o600); err != nil {
			return nil, fmt.Errorf("selfsigned: write key: %w", err)
		}
	}

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	if leaf, perr := x509.ParseCertificate(der); perr == nil {
		pair.Leaf = leaf
	}
	return &pair, nil
}

func certCoversHosts(leaf *x509.Certificate, hosts []string) bool {
	if leaf == nil {
		return false
	}
	for _, h := range hosts {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		if h == "" {
			continue
		}
		// A wildcard is covered when a name under it verifies.
		if rest, ok := strings.CutPrefix(h, "*."); ok {
			h = "probe." + rest
		}
		if err := leaf.VerifyHostname(h); err != nil {
			return false
		}
	}
	return true
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
