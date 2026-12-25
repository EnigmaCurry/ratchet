// Package tlsutil provides in-app TLS certificate management (certmagic ACME
// HTTP-01/TLS-ALPN-01, acme-dns DNS-01, and auto-reloading PEM files) for
// running Ratchet as a single proxyless Go binary.
package tlsutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/origin"
	"github.com/libdns/libdns"
)

// ACMEDNSCredentials stores the per-domain account returned by an acme-dns
// server's POST /register endpoint.
type ACMEDNSCredentials struct {
	Username   string   `json:"username"`
	Password   string   `json:"password"`
	FullDomain string   `json:"fulldomain"`
	SubDomain  string   `json:"subdomain"`
	AllowFrom  []string `json:"allowfrom,omitempty"`
	ServerURL  string   `json:"server_url"`
	Domain     string   `json:"domain"`
}

// CNAMERecord returns the human-readable DNS CNAME record the operator must
// publish for DNS-01 validation via acme-dns.
func (c ACMEDNSCredentials) CNAMERecord() string {
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(c.Domain)), ".")
	full := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(c.FullDomain)), ".")
	return fmt.Sprintf("_acme-challenge.%s CNAME %s.", domain, full)
}

// CNAMERecordFor returns the CNAME record that lets this registration answer
// DNS-01 challenges for another name, such as the Pod Preview wildcard. One
// registration can serve any number of names; a wildcard is challenged at its
// base name.
func (c ACMEDNSCredentials) CNAMERecordFor(domain string) string {
	c.Domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), "*.")
	return c.CNAMERecord()
}

// CNAMEResolver abstracts DNS CNAME lookups for unit testing.
type CNAMEResolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
}

// RegisterACMEDNS calls POST <serverURL>/register on an acme-dns server and
// returns the freshly minted credentials bound to domain.
func RegisterACMEDNS(ctx context.Context, httpClient *http.Client, serverURL, domain string, allowFrom []string) (ACMEDNSCredentials, error) {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverURL == "" {
		serverURL = "https://auth.acme-dns.io"
	}
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if domain == "" {
		return ACMEDNSCredentials{}, errors.New("acme-dns: domain is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}

	var body io.Reader = http.NoBody
	if len(allowFrom) > 0 {
		b, err := json.Marshal(map[string]any{"allowfrom": allowFrom})
		if err != nil {
			return ACMEDNSCredentials{}, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/register", body)
	if err != nil {
		return ACMEDNSCredentials{}, err
	}
	if len(allowFrom) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns register: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns register read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns register %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var creds ACMEDNSCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns register decode: %w", err)
	}
	if strings.TrimSpace(creds.Username) == "" || strings.TrimSpace(creds.Password) == "" || strings.TrimSpace(creds.SubDomain) == "" || strings.TrimSpace(creds.FullDomain) == "" {
		return ACMEDNSCredentials{}, errors.New("acme-dns register: incomplete credentials in server response")
	}
	creds.ServerURL = serverURL
	creds.Domain = domain
	return creds, nil
}

// SaveACMEDNSCredentials writes credentials atomically with 0600 permissions
// inside a 0700 parent directory.
func SaveACMEDNSCredentials(path string, creds ACMEDNSCredentials) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("acme-dns: create dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("acme-dns: write %q: %w", tmp, err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("acme-dns: rename %q: %w", path, err)
	}
	return nil
}

// LoadACMEDNSCredentials loads saved acme-dns credentials from disk.
func LoadACMEDNSCredentials(path string) (ACMEDNSCredentials, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ACMEDNSCredentials{}, err
	}
	var creds ACMEDNSCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns: parse %q: %w", path, err)
	}
	if strings.TrimSpace(creds.Username) == "" || strings.TrimSpace(creds.Password) == "" || strings.TrimSpace(creds.SubDomain) == "" {
		return ACMEDNSCredentials{}, fmt.Errorf("acme-dns: credentials file %q is missing required fields", path)
	}
	return creds, nil
}

// UpdateACMEDNS publishes a TXT challenge value via POST <serverURL>/update.
func UpdateACMEDNS(ctx context.Context, httpClient *http.Client, creds ACMEDNSCredentials, txtValue string) error {
	serverURL := strings.TrimRight(strings.TrimSpace(creds.ServerURL), "/")
	if serverURL == "" {
		serverURL = "https://auth.acme-dns.io"
	}
	if strings.TrimSpace(creds.Username) == "" || strings.TrimSpace(creds.Password) == "" || strings.TrimSpace(creds.SubDomain) == "" {
		return errors.New("acme-dns update: incomplete credentials")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	payload, err := json.Marshal(map[string]string{
		"subdomain": creds.SubDomain,
		"txt":       txtValue,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/update", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-User", creds.Username)
	req.Header.Set("X-Api-Key", creds.Password)
	resp, err := origin.KeepSecrets(httpClient).Do(req)
	if err != nil {
		return fmt.Errorf("acme-dns update: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("acme-dns update %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// CheckACMEDNSCNAME verifies that _acme-challenge.<domain> CNAMEs to
// expectedFullDomain (case-insensitive, trailing-dot normalized).
func CheckACMEDNSCNAME(ctx context.Context, resolver CNAMEResolver, domain, expectedFullDomain string) (actual string, ok bool, err error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	expected := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(expectedFullDomain)), ".")
	if domain == "" || expected == "" {
		return "", false, errors.New("acme-dns cname check: domain and expected fulldomain are required")
	}
	host := "_acme-challenge." + domain
	cname, err := resolver.LookupCNAME(ctx, host)
	if err != nil {
		return "", false, err
	}
	actual = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cname)), ".")
	return actual, actual == expected, nil
}

// AcmeDNSProvider implements certmagic.DNSProvider (libdns v1 RecordAppender +
// RecordDeleter) directly against the acme-dns REST API.
type AcmeDNSProvider struct {
	Creds      ACMEDNSCredentials
	HTTPClient *http.Client
}

// AppendRecords publishes each TXT record value via acme-dns POST /update.
func (p *AcmeDNSProvider) AppendRecords(ctx context.Context, _ string, recs []libdns.Record) ([]libdns.Record, error) {
	out := make([]libdns.Record, 0, len(recs))
	for _, rec := range recs {
		var txt string
		switch r := rec.(type) {
		case libdns.TXT:
			txt = r.Text
		case *libdns.TXT:
			if r != nil {
				txt = r.Text
			}
		default:
			rr := rec.RR()
			txt = strings.Trim(rr.Data, `"`)
		}
		if err := UpdateACMEDNS(ctx, p.HTTPClient, p.Creds, txt); err != nil {
			return out, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// DeleteRecords is a no-op because acme-dns maintains a rolling 2-entry TXT
// ring buffer with no delete endpoint.
func (p *AcmeDNSProvider) DeleteRecords(_ context.Context, _ string, recs []libdns.Record) ([]libdns.Record, error) {
	return recs, nil
}
