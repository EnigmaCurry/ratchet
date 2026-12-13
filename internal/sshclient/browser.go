package sshclient

// Browser unlock fallback: open the unlock URL via xdg-open/open, print the URL
// to stderr, fire a desktop notification, and poll pod status until unlocked.
// Also provides the best-effort touch/unlock desktop notification helper.

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// browserPollInterval is how often the browser fallback re-checks lock state.
// It is a var so tests can shorten it.
var browserPollInterval = 1500 * time.Millisecond

// touchNotifier returns an idempotent callback that prints a prompt to stderr and
// fires a best-effort desktop notification asking the user to touch their key.
func touchNotifier(slug string, stderr io.Writer) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			fmt.Fprintf(stderr, "Touch your FIDO2 security key to unlock Pod %s...\n", slug)
			notifyTouch(slug)
		})
	}
}

// notifyTouch sends a best-effort desktop notification (non-blocking, silently
// ignored when notify-send is absent).
func notifyTouch(slug string) {
	notifySend("Ratchet SSH", fmt.Sprintf("Touch your FIDO key to unlock Pod %s", slug))
}

func notifySend(summary, body string) {
	if _, err := exec.LookPath("notify-send"); err != nil {
		return
	}
	cmd := exec.Command("notify-send", "-a", "Ratchet", "-i", "dialog-password", summary, body)
	_ = cmd.Start()
}

func openBrowser(rawURL string) {
	for _, c := range [][]string{{"xdg-open", rawURL}, {"open", rawURL}} {
		if _, err := exec.LookPath(c[0]); err == nil {
			_ = exec.Command(c[0], c[1]).Start()
			return
		}
	}
}

// browserUnlock opens the browser unlock flow and polls until the Pod unlocks.
func (c *Config) browserUnlock(ctx context.Context, podRef, unlockURL string, stderr io.Writer) error {
	if unlockURL == "" {
		if c.Origin == "" {
			return fmt.Errorf("browser unlock: no unlock URL and no origin configured")
		}
		unlockURL = strings.TrimRight(c.Origin, "/") + "/?unlock=" + url.QueryEscape(podRef)
	}

	fmt.Fprintf(stderr, "Unlock your Pod in the browser: %s\n", unlockURL)
	notifySend("Ratchet SSH", "Unlock your Pod in the browser: "+unlockURL)
	openBrowser(unlockURL)

	ticker := time.NewTicker(browserPollInterval)
	defer ticker.Stop()

	for {
		st, err := c.podStatus(ctx, podRef)
		if err == nil && !st.Locked {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
