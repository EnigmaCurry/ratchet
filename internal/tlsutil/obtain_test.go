package tlsutil

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

// flipResolver returns a wrong CNAME for the first n lookups, then the right one.
type flipResolver struct {
	mu      sync.Mutex
	calls   int
	wrongN  int
	correct string
}

func (r *flipResolver) LookupCNAME(_ context.Context, _ string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls <= r.wrongN {
		return "", errors.New("no such host")
	}
	return r.correct, nil
}

func TestObtainLoopWaitsForACMEDNSCNAME(t *testing.T) {
	res := &flipResolver{wrongN: 3, correct: "abc.auth.acme-dns.io."}
	var manageCalls atomic.Int32
	var callsAtManage int
	m := &Manager{
		cfg:             config.Config{},
		acmeDNSCreds:    &ACMEDNSCredentials{FullDomain: "abc.auth.acme-dns.io", Domain: "ratchet.example.com"},
		resolver:        res,
		dnsPollInterval: time.Millisecond,
		manage: func(context.Context, string) error {
			manageCalls.Add(1)
			res.mu.Lock()
			callsAtManage = res.calls
			res.mu.Unlock()
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.obtainLoop(ctx, "ratchet.example.com")

	if got := manageCalls.Load(); got != 1 {
		t.Fatalf("manage calls = %d, want 1", got)
	}
	if callsAtManage != 4 {
		t.Fatalf("manage ran after %d DNS lookups, want 4 (3 misses + 1 hit)", callsAtManage)
	}
}

func TestObtainLoopNeverOrdersWithoutCNAME(t *testing.T) {
	var manageCalls atomic.Int32
	m := &Manager{
		acmeDNSCreds:    &ACMEDNSCredentials{FullDomain: "abc.auth.acme-dns.io", Domain: "ratchet.example.com"},
		resolver:        stubCNAMEResolver{cname: "wrong.example.net."},
		dnsPollInterval: time.Millisecond,
		manage: func(context.Context, string) error {
			manageCalls.Add(1)
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	m.obtainLoop(ctx, "ratchet.example.com")
	if got := manageCalls.Load(); got != 0 {
		t.Fatalf("manage called %d times without a valid CNAME", got)
	}
}

func TestObtainLoopRetriesWithBackoff(t *testing.T) {
	var attempts []int
	var calls int
	m := &Manager{
		retryBackoff: func(attempt int) time.Duration {
			attempts = append(attempts, attempt)
			return time.Millisecond
		},
		manage: func(context.Context, string) error {
			calls++
			if calls < 3 {
				return errors.New("HTTP 429 rateLimited")
			}
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.obtainLoop(ctx, "ratchet.example.com")
	if calls != 3 {
		t.Fatalf("manage calls = %d, want 3", calls)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Fatalf("backoff attempts = %v, want [1 2]", attempts)
	}
}

func TestObtainRetryBackoff(t *testing.T) {
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if got := obtainRetryBackoff(i + 1); got != w {
			t.Errorf("obtainRetryBackoff(%d) = %s, want %s", i+1, got, w)
		}
	}
}
