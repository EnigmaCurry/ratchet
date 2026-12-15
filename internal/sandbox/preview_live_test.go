package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"
)

// TestDialContainerPortLive exercises the exec tunnel against a real container
// runtime, which the fake daemon cannot stand in for: stdin framing, relay
// start-up, and the cost of one exec per connection. It is skipped unless
// pointed at a running container that serves HTTP on a loopback port:
//
//	docker run -d --rm --name preview-probe --user 1000:1000 ratchet-sandbox:latest \
//	    python3 -m http.server 8000 --bind 127.0.0.1
//	RATCHET_TEST_DOCKER_HOST=unix:///var/run/docker.sock \
//	RATCHET_TEST_PREVIEW_CONTAINER=preview-probe RATCHET_TEST_PREVIEW_PORT=8000 \
//	    go test ./internal/sandbox/ -run TestDialContainerPortLive -v
func TestDialContainerPortLive(t *testing.T) {
	host := os.Getenv("RATCHET_TEST_DOCKER_HOST")
	container := os.Getenv("RATCHET_TEST_PREVIEW_CONTAINER")
	if host == "" || container == "" {
		t.Skip("set RATCHET_TEST_DOCKER_HOST and RATCHET_TEST_PREVIEW_CONTAINER to run")
	}
	port, err := strconv.Atoi(os.Getenv("RATCHET_TEST_PREVIEW_PORT"))
	if err != nil {
		t.Fatalf("RATCHET_TEST_PREVIEW_PORT: %v", err)
	}
	client, err := NewDockerClient(host)
	if err != nil {
		t.Fatalf("NewDockerClient: %v", err)
	}
	m := &SandboxManager{docker: client}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	get := func(t *testing.T) (dial, firstByte time.Duration) {
		t.Helper()
		start := time.Now()
		conn, err := m.dialContainerPort(ctx, container, container, port)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		dial = time.Since(start)
		// Two requests on one tunnel: the second proves keep-alive reuse
		// works, which is what keeps the exec cost per page rather than per
		// asset.
		br := bufio.NewReader(conn)
		for i := 0; i < 2; i++ {
			reqStart := time.Now()
			if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost:%d\r\n\r\n", port); err != nil {
				t.Fatalf("write request %d: %v", i, err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read response %d: %v", i, err)
			}
			if i == 0 {
				firstByte = time.Since(reqStart)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("request %d status = %d", i, resp.StatusCode)
			}
		}
		return dial, firstByte
	}

	const rounds = 10
	var dials, requests []time.Duration
	for i := 0; i < rounds; i++ {
		d, r := get(t)
		dials = append(dials, d)
		requests = append(requests, r)
	}
	sort.Slice(dials, func(i, j int) bool { return dials[i] < dials[j] })
	sort.Slice(requests, func(i, j int) bool { return requests[i] < requests[j] })
	t.Logf("dial (create exec + start + relay connect): min %v  median %v  max %v",
		dials[0].Round(time.Millisecond), dials[rounds/2].Round(time.Millisecond), dials[rounds-1].Round(time.Millisecond))
	t.Logf("request on an open tunnel:                 min %v  median %v  max %v",
		requests[0].Round(time.Millisecond), requests[rounds/2].Round(time.Millisecond), requests[rounds-1].Round(time.Millisecond))

	// A port nothing listens on is reported as refused, not as a dead tunnel.
	if _, err := m.dialContainerPort(ctx, container, container, 1); !errors.Is(err, ErrPodPortRefused) {
		t.Fatalf("dial closed port err = %v, want ErrPodPortRefused", err)
	}
}
