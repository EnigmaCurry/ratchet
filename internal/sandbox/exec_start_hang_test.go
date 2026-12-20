package sandbox

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// silentEngine listens on a unix socket, accepts connections and reads
// whatever is sent, but never answers: an engine stuck at /exec/start.
func silentEngine(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "e.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					if _, err := r.ReadByte(); err != nil {
						return
					}
				}
			}()
		}
	}()
	return sock
}

// TestExecStartHeaderHangHonoursCtx (backlog #111, review F2): an engine that
// accepts /exec/start and never sends its response headers no longer holds
// the caller (readProcFile under a Pod's ps.mu) past its ctx.
func TestExecStartHeaderHangHonoursCtx(t *testing.T) {
	c, err := NewDockerClient("unix://" + silentEngine(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.transport.CloseIdleConnections)
	starts := map[string]func(ctx context.Context) error{
		"StartExecStream": func(ctx context.Context) error {
			_, err := c.StartExecStream(ctx, "x", nil, nil, nil)
			return err
		},
		"StartExecTTY": func(ctx context.Context) error {
			_, err := c.StartExecTTY(ctx, "x", nil, nil, nil)
			return err
		},
		"startExecInteractive": func(ctx context.Context) error {
			es, err := c.startExecInteractive(ctx, "x", nil)
			if es != nil {
				_ = es.conn.Close()
			}
			return err
		},
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			begin := time.Now()
			go func() { done <- start(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want the ctx deadline", err)
				}
				if d := time.Since(begin); d > 2*time.Second {
					t.Fatalf("returned after %s", d)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still blocked 5s after a 300ms ctx: the header phase ignores ctx")
			}
		})
	}
}
