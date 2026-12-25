package sshclient

// Workstation configuration (`~/.config/ratchet/ssh.json`), `ssh-login`
// registration, and `ssh-config` generation.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/origin"
)

// Config is the paired-workstation credential file.
type Config struct {
	ServerURL    string `json:"server_url"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	User         string `json:"user"`
	RPID         string `json:"rp_id"`
	Origin       string `json:"origin"`
}

// DefaultConfigPath returns ~/.config/ratchet/ssh.json, honouring XDG_CONFIG_HOME.
func DefaultConfigPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ratchet", "ssh.json")
}

// LoadConfig reads and parses the SSH client config file.
func LoadConfig(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("sshclient: parse config %s: %w", path, err)
	}
	return &c, nil
}

// Save atomically writes the config with 0600 permissions inside a 0700 dir.
func (c *Config) Save(path string) error {
	if path == "" {
		path = DefaultConfigPath()
	}
	if path == "" {
		return fmt.Errorf("sshclient: cannot resolve config path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".ssh.json.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// bearer returns the Layer-1 transport Authorization header value.
func (c *Config) bearer() string {
	return "Bearer " + c.ClientID + "." + c.ClientSecret
}

// wsServerURL returns the wss:// (or ws://) base of the configured server.
func (c *Config) wsServerURL() (string, error) {
	return WSURL(c.ServerURL)
}

// RegisterRequest is the POST /api/ssh/client/register body.
type RegisterRequest struct {
	PairCode     string `json:"pair_code"`
	Name         string `json:"name"`
	SSHPublicKey string `json:"ssh_public_key,omitempty"`
}

// RegisterResponse is the POST /api/ssh/client/register response.
type RegisterResponse struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	User         string `json:"user"`
	ServerURL    string `json:"server_url"`
	RPID         string `json:"rp_id"`
	Origin       string `json:"origin"`
	KeyAdded     bool   `json:"key_added"`
}

// NormalizeServerURL strips trailing slashes from a server URL.
func NormalizeServerURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// RegisterClient exchanges a one-time pair code for workstation credentials.
func RegisterClient(ctx context.Context, serverURL, code, name, pubkey string, hc *http.Client) (*Config, bool, error) {
	serverURL = NormalizeServerURL(serverURL)
	if serverURL == "" {
		return nil, false, fmt.Errorf("sshclient: empty server URL")
	}
	if code == "" {
		return nil, false, fmt.Errorf("sshclient: empty pair code")
	}
	if hc == nil {
		hc = defaultHTTPClient()
	}

	body, err := json.Marshal(RegisterRequest{PairCode: code, Name: name, SSHPublicKey: pubkey})
	if err != nil {
		return nil, false, err
	}

	endpoint := serverURL + "/api/ssh/client/register"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := origin.Stay(hc).Do(req) // the body has the pair code
	if err != nil {
		return nil, false, fmt.Errorf("sshclient: register request: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("sshclient: register failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var rr RegisterResponse
	if err := json.Unmarshal(respBody, &rr); err != nil {
		return nil, false, fmt.Errorf("sshclient: parse register response: %w", err)
	}

	cfg := &Config{
		ServerURL:    NormalizeServerURL(rr.ServerURL),
		ClientID:     rr.ClientID,
		ClientSecret: rr.ClientSecret,
		User:         rr.User,
		RPID:         rr.RPID,
		Origin:       rr.Origin,
	}
	return cfg, rr.KeyAdded, nil
}

// SSHConfigBlock renders the ~/.ssh/config stanza for *.ratchet hosts.
func SSHConfigBlock(suffix, binary string) string {
	if suffix == "" {
		suffix = ".ratchet"
	}
	if !strings.HasPrefix(suffix, ".") {
		suffix = "." + suffix
	}
	if binary == "" {
		binary = "ratchet"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Host *%s\n", suffix)
	fmt.Fprintf(&sb, "  User ratchet\n")
	fmt.Fprintf(&sb, "  ProxyCommand %s ssh-proxy %%h\n", binary)
	fmt.Fprintf(&sb, "  ControlMaster auto\n")
	fmt.Fprintf(&sb, "  ControlPath ~/.ssh/cm-ratchet-%%r@%%h:%%p\n")
	fmt.Fprintf(&sb, "  ControlPersist 5m\n")
	fmt.Fprintf(&sb, "  ServerAliveInterval 30\n")
	return sb.String()
}

func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

// doJSON performs an authenticated JSON request against the SSH self-service API.
func (c *Config) doJSON(ctx context.Context, method, path string, body any, out any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}

	u, err := url.Parse(c.ServerURL)
	if err != nil {
		return 0, nil, err
	}
	u = u.ResolveReference(&url.URL{Path: path})

	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", c.bearer())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := origin.Stay(defaultHTTPClient()).Do(req) // the body can unlock a Pod
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return resp.StatusCode, respBody, err
		}
	}
	return resp.StatusCode, respBody, nil
}
