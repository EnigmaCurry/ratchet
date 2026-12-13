package sshclient

// `ratchet ssh-proxy`: connect to wss://<server>/api/ssh/pods/<slug>/connect,
// transparently unlocking a locked encrypted Pod (423 Locked -> unlock -> retry),
// then bridging stdin <-> binary WebSocket frames <-> stdout.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// DefaultProxyTimeout bounds the unlock (touch) phase.
const DefaultProxyTimeout = 55 * time.Second

// ProxyOptions configures RunProxy.
type ProxyOptions struct {
	ConfigPath string
	UnlockMode string // auto | hid | fido2-assert | browser | none
	Timeout    time.Duration
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

// RunProxy runs the ssh-proxy data plane for a given host-or-slug.
func RunProxy(ctx context.Context, hostOrSlug string, opts ProxyOptions) error {
	if opts.UnlockMode == "" {
		opts.UnlockMode = "auto"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultProxyTimeout
	}
	if opts.Stdin == nil {
		opts.Stdin = strings.NewReader("")
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}

	cfg, err := LoadConfig(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("ssh-proxy: load config: %w", err)
	}
	slug := PodSlug(hostOrSlug)

	conn, err := cfg.connectPod(ctx, slug)
	if err != nil {
		var he *HTTPError
		if !errors.As(err, &he) {
			return fmt.Errorf("ssh-proxy: connect: %w", err)
		}
		locked, ok := he.PodLockedInfo()
		if !ok {
			return fmt.Errorf("ssh-proxy: connect: %w", err)
		}
		if opts.UnlockMode == "none" {
			return fmt.Errorf("ssh-proxy: Pod %q is locked and --unlock none is set", slug)
		}

		unlockCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		uerr := cfg.unlock(unlockCtx, slug, locked.UnlockURL, opts.UnlockMode, opts.Stderr)
		cancel()
		if uerr != nil {
			return fmt.Errorf("ssh-proxy: unlock Pod %q: %w", slug, uerr)
		}

		conn, err = cfg.connectPod(ctx, slug)
		if err != nil {
			return fmt.Errorf("ssh-proxy: connect after unlock: %w", err)
		}
	}
	defer conn.Close()

	return bridge(conn, opts.Stdin, opts.Stdout, opts.Stderr)
}

// PodSlug normalizes a host-or-slug: strips a trailing .ratchet suffix and any
// `user@` prefix.
func PodSlug(hostOrSlug string) string {
	s := strings.TrimSpace(hostOrSlug)
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(s, ".ratchet")
	s = strings.TrimSpace(s)
	return s
}

func (c *Config) connectPod(ctx context.Context, slug string) (*Conn, error) {
	wsBase, err := c.wsServerURL()
	if err != nil {
		return nil, err
	}
	wsURL := wsBase + "/api/ssh/pods/" + slug + "/connect"
	return Dial(ctx, wsURL, c.bearer())
}

func (c *Config) unlock(ctx context.Context, slug, unlockURL, mode string, stderr io.Writer) error {
	onTouch := touchNotifier(slug, stderr)
	switch mode {
	case "hid":
		return c.hidUnlock(ctx, slug, onTouch, stderr)
	case "fido2-assert":
		return c.fido2AssertUnlock(ctx, slug, stderr)
	case "browser":
		return c.browserUnlock(ctx, slug, unlockURL, stderr)
	case "auto":
		// Tier 1: native Linux /dev/hidraw* CTAP2.
		if err := c.hidUnlock(ctx, slug, onTouch, stderr); err == nil {
			return nil
		}
		// Tier 2: fido2-assert CLI.
		if fido2AssertAvailable() {
			if err := c.fido2AssertUnlock(ctx, slug, stderr); err == nil {
				return nil
			}
		}
		// Tier 3: browser.
		return c.browserUnlock(ctx, slug, unlockURL, stderr)
	default:
		return fmt.Errorf("unknown unlock mode %q", mode)
	}
}

// bridge copies os.Stdin -> WS binary frames and WS binary frames -> os.Stdout
// until either side reaches EOF/close. On stdin EOF it half-closes (sends a
// close frame but keeps reading) so the server's final output is not dropped.
// Only binary frames are written to stdout: JSON text frames (e.g. {"type":
// "locked"} / {"type":"error"} emitted right before close) are parsed and logged
// to stderr, never mixed into the OpenSSH byte stream.
func bridge(conn *Conn, stdin io.Reader, stdout, stderr io.Writer) error {
	errCh := make(chan error, 2)

	go func() {
		buf := make([]byte, WriteChunkSize)
		for {
			n, rerr := stdin.Read(buf)
			if n > 0 {
				if werr := conn.WriteBinary(buf[:n]); werr != nil {
					errCh <- werr
					return
				}
			}
			if rerr == io.EOF {
				_ = conn.CloseFrame()
				return // keep the read side open; wait for the server to close
			}
			if rerr != nil {
				errCh <- rerr
				return
			}
		}
	}()

	go func() {
		for {
			op, data, rerr := conn.ReadMessage()
			if rerr != nil {
				if rerr == io.EOF {
					errCh <- nil
				} else {
					errCh <- rerr
				}
				return
			}
			switch op {
			case opBinary:
				if _, werr := stdout.Write(data); werr != nil {
					errCh <- werr
					return
				}
			case opText:
				logServerTextFrame(stderr, data)
			}
		}
	}()

	err := <-errCh
	conn.Close()
	return err
}

// sshControlFrame is a JSON control/text frame the server may emit before
// closing the SSH WebSocket stream.
type sshControlFrame struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Error   string `json:"error"`
}

// logServerTextFrame parses a server text frame and writes a clean one-line
// diagnostic to stderr. It never writes to stdout.
func logServerTextFrame(stderr io.Writer, data []byte) {
	if stderr == nil {
		return
	}
	msg := strings.TrimSpace(string(data))
	var f sshControlFrame
	if err := json.Unmarshal(data, &f); err == nil {
		switch {
		case f.Message != "":
			msg = f.Message
		case f.Error != "":
			msg = f.Error
		}
	}
	if msg != "" {
		fmt.Fprintf(stderr, "ratchet ssh-proxy: %s\n", msg)
	}
}
