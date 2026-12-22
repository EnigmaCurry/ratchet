package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSecRegression_SSRFIPv6ZonesAndTransitionRangesBlocked(t *testing.T) {
	ctx := context.Background()
	publicLookup := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	nonAdmin := URLPolicy{AllowPrivate: false, LookupIP: publicLookup}
	admin := URLPolicy{AllowPrivate: true, LookupIP: publicLookup}

	// 1. Zoned IPv6 literals MUST be rejected for everyone (including admins).
	for _, raw := range []string{
		"http://[fd00:ec2::254%25eth0]/latest/meta-data",
		"https://[2001:db8::1%25eth0]/v1",
		"http://[fe80::1%25eth0]/v1",
	} {
		if _, err := ValidateEndpointURL(ctx, raw, admin); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("admin must reject zoned IPv6 %q, got %v", raw, err)
		}
		if _, err := ValidateEndpointURL(ctx, raw, nonAdmin); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("non-admin must reject zoned IPv6 %q, got %v", raw, err)
		}
	}
	if err := CheckIP(netip.MustParseAddr("fd00:ec2::254%eth0"), admin); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("CheckIP must reject zoned IPv6 addr for admin, got %v", err)
	}

	// 2. All IPv4-embedding transition / special-use / metadata ranges blocked for BOTH admins and non-admins!
	blockedForEveryone := []string{
		"https://[64:ff9b::169.254.169.254]/v1",
		"https://[64:ff9b::127.0.0.1]/v1",
		"https://[64:ff9b:1::10.0.0.1]/v1",
		"http://[64:ff9b::169.254.169.254]/latest/meta-data",
		"https://[2002:a9fe:a9fe::1]/v1",
		"https://[2002:7f00:0001::1]/v1",
		"https://[::169.254.169.254]/v1",
		"https://[::127.0.0.1]/v1",
		"https://[::ffff:0:127.0.0.1]/v1",
		"https://[2001:0000:4136:e378:8000:63bf:3fff:fdd2]/v1",
		"https://0.0.0.1/v1",
		"http://0.0.0.1/v1",
		"http://192.0.0.192/opc/v2/instance",
		"https://192.0.0.192/v1",
	}
	for _, raw := range blockedForEveryone {
		if _, err := ValidateEndpointURL(ctx, raw, admin); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("admin MUST block %q, got %v", raw, err)
		}
		if _, err := ValidateEndpointURL(ctx, raw, nonAdmin); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("non-admin MUST block %q, got %v", raw, err)
		}
	}

	// Admin still allowed IPv6 loopback ::1!
	if _, err := ValidateEndpointURL(ctx, "http://[::1]:11434/v1", admin); err != nil {
		t.Errorf("admin must still be allowed IPv6 loopback [::1], got %v", err)
	}
	if _, err := ValidateEndpointURL(ctx, "https://[::1]:11434/v1", nonAdmin); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("non-admin must still block [::1], got %v", err)
	}
}

func TestSecRegression_NonCanonicalIPsQueryFragmentsAndBackslashesRejected(t *testing.T) {
	ctx := context.Background()
	nxLookup := func(context.Context, string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	nonAdmin := URLPolicy{AllowPrivate: false, LookupIP: nxLookup}
	admin := URLPolicy{AllowPrivate: true, LookupIP: nxLookup}

	mustReject := []struct {
		name string
		raw  string
		pol  URLPolicy
	}{
		{"decimal 127.0.0.1 (non-admin)", "https://2130706433/v1", nonAdmin},
		{"decimal 169.254.169.254 (admin)", "http://2852039166/latest/meta-data", admin},
		{"octal 0177.0.0.1 (non-admin)", "https://0177.0.0.1/v1", nonAdmin},
		{"octal 0251.0376.0251.0376 (admin)", "http://0251.0376.0251.0376/latest/meta-data", admin},
		{"hex 0x7f.0.0.1 (non-admin)", "https://0x7f.0.0.1/v1", nonAdmin},
		{"short 127.1 (non-admin)", "https://127.1/v1", nonAdmin},
		{"short 169.254.43518 (admin)", "http://169.254.43518/latest/meta-data", admin},
		{"trailing dot 127.0.0.1. (non-admin)", "https://127.0.0.1./v1", nonAdmin},
		{"trailing dot 169.254.169.254. (admin)", "http://169.254.169.254./v1", admin},
		{"backslash confusion (non-admin)", `https://127.0.0.1\@api.openai.com/v1`, nonAdmin},
		{"percent-encoded IP (non-admin)", "https://%31%32%37%2e%30%2e%30%2e%31/v1", nonAdmin},
		{"unix scheme (admin)", "unix:///var/run/docker.sock", admin},
		{"query string key (non-admin)", "https://api.openai.com/v1?api_key=sk-query-secret-123456", nonAdmin},
		{"query string (admin)", "http://127.0.0.1:8080/v1?foo=bar", admin},
		{"fragment (non-admin)", "https://api.openai.com/v1#@127.0.0.1", nonAdmin},
		{"fragment (admin)", "http://127.0.0.1:8080/v1#frag", admin},
	}
	for _, tc := range mustReject {
		if got, err := ValidateEndpointURL(ctx, tc.raw, tc.pol); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected ErrSSRFBlocked for %s (%q), got url=%q err=%v", tc.name, tc.raw, got, err)
		}
	}
}

func TestSecRegression_ProxyDisabledUnconditionally(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"from-proxy"}]}`))
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	// Even with AllowPrivate=true, HTTP_PROXY MUST be ignored!
	res := TestEndpoint(context.Background(), ProbeEndpointConfig{
		BaseURL: "http://rebind-to-imds.invalid/v1",
		Policy:  URLPolicy{AllowPrivate: true},
	})
	if proxyHits.Load() != 0 || res.OK {
		t.Fatalf("AllowPrivate=true must NOT honor HTTP_PROXY: hits=%d res=%+v", proxyHits.Load(), res)
	}

	// Non-private client also ignores proxy.
	c := NewHTTPClient(URLPolicy{AllowPrivate: false}, 2*time.Second)
	defer c.CloseIdleConnections()
	_, err := c.Get("https://127.0.0.1:1/v1")
	if proxyHits.Load() != 0 || !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("AllowPrivate=false proxy check failed: hits=%d err=%v", proxyHits.Load(), err)
	}
}

func TestSecRegression_NonAdminSSRFGenericErrorNoIPOracleAndRedirects(t *testing.T) {
	ctx := context.Background()

	// Non-admin SSRF error MUST NOT leak resolved internal IP 10.42.99.7!
	privLookup := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.42.99.7")}, nil
	}
	_, err := ValidateEndpointURL(ctx, "https://secret-internal-db.corp.example/v1", URLPolicy{
		AllowPrivate: false,
		LookupIP:     privLookup,
	})
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked, got %v", err)
	}
	if strings.Contains(err.Error(), "10.42.99.7") {
		t.Fatalf("non-admin SSRF error leaked resolved internal IP: %q", err.Error())
	}

	// Open vs closed loopback port produce identical generic error and 0 hits.
	var hits atomic.Int32
	openSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer openSrv.Close()
	uOpen, _ := url.Parse(openSrv.URL)

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	resOpen := TestEndpoint(ctx, ProbeEndpointConfig{BaseURL: "https://" + uOpen.Host + "/v1", Policy: URLPolicy{AllowPrivate: false}})
	resClosed := TestEndpoint(ctx, ProbeEndpointConfig{BaseURL: "https://" + closedAddr + "/v1", Policy: URLPolicy{AllowPrivate: false}})
	if hits.Load() != 0 {
		t.Fatalf("non-admin reached open loopback server (%d hits)", hits.Load())
	}
	if resOpen.Error != resClosed.Error {
		t.Fatalf("open vs closed error differed: open=%q closed=%q", resOpen.Error, resClosed.Error)
	}
	if strings.Contains(resOpen.Error, "127.0.0.1") {
		t.Fatalf("non-admin error leaked IP: %q", resOpen.Error)
	}
}

func TestSecRegression_BoundedResponsesToolSecretScrubNoGoroutineLeakAndModelCap(t *testing.T) {
	const secretKey = "sk-tool-echo-secret-abcdef123456"

	// 1. Tool probe echoing secret in function.name MUST be scrubbed!
	toolEchoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Path == "/v1/chat/completions" {
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			if strings.Contains(string(buf[:n]), `"tools"`) {
				leaked := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", leaked)
				return
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		}
	}))
	defer toolEchoSrv.Close()

	res := TestModel(context.Background(), ProbeEndpointConfig{
		BaseURL: toolEchoSrv.URL + "/v1",
		APIKey:  secretKey,
		Policy:  URLPolicy{AllowPrivate: true},
	}, "test-model", false)
	if strings.Contains(res.Checks.Tools.Error, secretKey) || strings.Contains(res.Error, secretKey) {
		t.Fatalf("secret leaked in TestModel tool probe error: tools=%q top=%q", res.Checks.Tools.Error, res.Error)
	}
	if !strings.Contains(res.Checks.Tools.Error, "[redacted]") {
		t.Fatalf("expected [redacted] in scrubbed tool probe error, got %q", res.Checks.Tools.Error)
	}

	// 2. Hostile 6 MiB HTTP 200 JSON error body MUST be rejected by size cap (not read into memory).
	bigMsg := strings.Repeat("A", 6*1024*1024)
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"%s"}}`, bigMsg)
	}))
	defer bigSrv.Close()

	bigRes := TestModel(context.Background(), ProbeEndpointConfig{
		BaseURL: bigSrv.URL + "/v1",
		Policy:  URLPolicy{AllowPrivate: true},
	}, "test-model", false)
	if bigRes.Status != model.LLMTestStatusError || len(bigRes.Error) > maxErrorMsgChars+64 {
		t.Fatalf("expected bounded error on 6 MiB JSON body, got status=%q len=%d err=%q", bigRes.Status, len(bigRes.Error), bigRes.Error)
	}

	// 3. Hostile SSE flood > maxProbeContentBytes MUST be rejected.
	floodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", strings.Repeat("x", 4096))
		for i := 0; i < 400; i++ {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer floodSrv.Close()
	floodRes := TestModel(context.Background(), ProbeEndpointConfig{
		BaseURL: floodSrv.URL + "/v1",
		Policy:  URLPolicy{AllowPrivate: true},
	}, "test-model", false)
	if floodRes.Status != model.LLMTestStatusError || !strings.Contains(floodRes.Error, "exceeded maximum size") {
		t.Fatalf("expected bounded size error on SSE flood, got %+v", floodRes)
	}

	// 4. Probe calls MUST NOT leak idle HTTP transport goroutines.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer okSrv.Close()

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeG := runtime.NumGoroutine()
	for i := 0; i < 15; i++ {
		_ = TestEndpoint(context.Background(), ProbeEndpointConfig{
			BaseURL: okSrv.URL + "/v1",
			Policy:  URLPolicy{AllowPrivate: true},
		})
	}
	runtime.GC()
	time.Sleep(80 * time.Millisecond)
	afterG := runtime.NumGoroutine()
	if afterG-beforeG >= 10 {
		t.Fatalf("TestEndpoint leaked goroutines: before=%d after=%d delta=+%d", beforeG, afterG, afterG-beforeG)
	}

	// 5. DiscoverModels caps /models list at maxDiscoveredModels (2000).
	many := make([]map[string]string, 2500)
	for i := range many {
		many[i] = map[string]string{"id": fmt.Sprintf("model-%04d", i)}
	}
	manyBody, _ := json.Marshal(map[string]any{"data": many})
	manySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(manyBody)
	}))
	defer manySrv.Close()

	disc, err := DiscoverModels(context.Background(), ProbeEndpointConfig{
		BaseURL: manySrv.URL + "/v1",
		Policy:  URLPolicy{AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("DiscoverModels many: %v", err)
	}
	if len(disc.Models) != maxDiscoveredModels || !strings.Contains(disc.Note, "first 2000") {
		t.Fatalf("expected capped %d models with note, got len=%d note=%q", maxDiscoveredModels, len(disc.Models), disc.Note)
	}
}

func TestSecRegression_RouterEvictsIdlePools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	router := NewRouter(nil, nil, config.Config{})
	defer router.Close()
	router.idleTTL = 10 * time.Millisecond

	target := &model.LLMTarget{
		EndpointID:       "ep-idle",
		APIType:          model.LLMAPITypeOpenAIChat,
		BaseURL:          srv.URL + "/v1",
		ModelID:          "m1",
		AllowPrivateURLs: true,
	}
	if _, err := router.CompleteStream(context.Background(), model.ChatRequest{Target: target, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	router.mu.Lock()
	if len(router.pools) != 1 {
		router.mu.Unlock()
		t.Fatalf("expected 1 active pool, got %d", len(router.pools))
	}
	router.mu.Unlock()

	evicted := router.evictIdlePools(time.Now().Add(time.Second))
	if evicted != 1 {
		t.Fatalf("expected 1 evicted idle pool, got %d", evicted)
	}
	router.mu.Lock()
	remaining := len(router.pools)
	router.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 pools after eviction, got %d", remaining)
	}
}
