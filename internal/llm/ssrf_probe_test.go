package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSSRFPolicyRules(t *testing.T) {
	ctx := context.Background()

	// Helper lookup stub returning a fixed IP.
	lookup := func(ip string) func(context.Context, string) ([]netip.Addr, error) {
		a := netip.MustParseAddr(ip)
		return func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{a}, nil
		}
	}

	adminPolicy := URLPolicy{AllowPrivate: true, LookupIP: lookup("192.168.1.50")}
	publicPolicy := URLPolicy{AllowPrivate: false, LookupIP: lookup("93.184.216.34")}

	// 1. Scheme allowlist: reject ssh, file, ftp, empty.
	for _, bad := range []string{"", "ssh://bifrost/v1", "file:///etc/passwd", "ftp://example.com/v1", "gopher://127.0.0.1/"} {
		if _, err := ValidateEndpointURL(ctx, bad, adminPolicy); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("admin should reject bad scheme %q, got %v", bad, err)
		}
		if _, err := ValidateEndpointURL(ctx, bad, publicPolicy); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("non-admin should reject bad scheme %q, got %v", bad, err)
		}
	}

	// 2. Cloud metadata blocked for EVERYONE (including admins / AllowPrivate).
	for _, meta := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://169.254.169.254/v1",
		"http://169.254.170.2/v1",
		"http://[::ffff:169.254.169.254]/v1",
		"http://[fd00:ec2::254]/v1",
		"http://100.100.100.200/v1",
		"http://metadata.google.internal/computeMetadata/v1",
		"http://metadata.goog/v1",
		"http://[fe80::1]/v1",
		"http://0.0.0.0:8080/v1",
	} {
		if _, err := ValidateEndpointURL(ctx, meta, adminPolicy); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("admin MUST block metadata/link-local %q, got %v", meta, err)
		}
		if _, err := ValidateEndpointURL(ctx, meta, publicPolicy); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("non-admin MUST block metadata/link-local %q, got %v", meta, err)
		}
	}

	// DNS resolving to cloud metadata blocked even for admin.
	metaDNSAdmin := URLPolicy{AllowPrivate: true, LookupIP: lookup("169.254.169.254")}
	if _, err := ValidateEndpointURL(ctx, "http://evil-meta.example.com/v1", metaDNSAdmin); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("admin must block DNS resolving to metadata IP, got %v", err)
	}

	// 3. Admin (or AllowPrivate flag) MAY use loopback, RFC1918, ULA, CGNAT/Tailscale, http://, Docker hostnames.
	for _, okURL := range []string{
		"http://127.0.0.1:8080/v1",
		"http://[::1]:11434/v1",
		"http://192.168.1.50:8080/v1",
		"http://10.0.0.5:8080/v1",
		"http://100.64.0.12:8080/v1",
		"http://bifrost:8080/v1",
		"http://host.containers.internal:8080/v1",
		"https://api.openai.com/v1",
	} {
		if _, err := ValidateEndpointURL(ctx, okURL, adminPolicy); err != nil {
			t.Errorf("admin/AllowPrivate should allow %q, got %v", okURL, err)
		}
	}

	// 4. Non-admin without AllowPrivate: public HTTPS only!
	if _, err := ValidateEndpointURL(ctx, "https://api.openai.com/v1/", publicPolicy); err != nil {
		t.Errorf("non-admin should allow public HTTPS, got %v", err)
	}
	for _, blocked := range []string{
		"http://api.openai.com/v1",
		"https://127.0.0.1:8443/v1",
		"https://[::1]:8443/v1",
		"https://[::ffff:127.0.0.1]:8443/v1",
		"https://10.0.0.1/v1",
		"https://192.168.1.1/v1",
		"https://172.16.0.1/v1",
		"https://100.64.0.1/v1",
		"https://localhost/v1",
		"https://bifrost/v1",
		"https://llm.local/v1",
		"https://api.internal/v1",
		"https://user:pass@api.openai.com/v1",
	} {
		if _, err := ValidateEndpointURL(ctx, blocked, publicPolicy); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("non-admin should block %q, got %v", blocked, err)
		}
	}

	// DNS resolving to private IP at save time blocked for non-admin.
	rebindSavePolicy := URLPolicy{AllowPrivate: false, LookupIP: lookup("10.0.0.8")}
	if _, err := ValidateEndpointURL(ctx, "https://rebind.example.com/v1", rebindSavePolicy); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("non-admin must block hostname resolving to private IP at save time, got %v", err)
	}

	// 5. Dial-time enforcement (DNS rebinding): dialing 127.0.0.1 with AllowPrivate=false must fail in Dialer.Control.
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	c := NewHTTPClient(URLPolicy{AllowPrivate: false}, 5*time.Second)
	_, err := c.Get(ts.URL + "/models")
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("dialer must block loopback connect for AllowPrivate=false, got %v", err)
	}
}

func TestSSRFBlocksCrossHostRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[{"id":"stolen"}]}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/models", http.StatusFound)
	}))
	defer redirector.Close()

	// Different port = different host:port -> blocked even for AllowPrivate=true!
	res := TestEndpoint(context.Background(), ProbeEndpointConfig{
		BaseURL: redirector.URL,
		APIKey:  "sk-secret-redirect-key-9999",
		Policy:  URLPolicy{AllowPrivate: true},
	})
	if res.OK {
		t.Fatalf("expected cross-host redirect to be blocked, got %+v", res)
	}
	if !strings.Contains(strings.ToLower(res.Error), "redirect") {
		t.Fatalf("expected redirect error, got %q", res.Error)
	}
	if strings.Contains(res.Error, "sk-secret-redirect-key-9999") {
		t.Fatalf("API key leaked in redirect error: %q", res.Error)
	}
}

func TestDiscoverAndTestEndpointAndModelFakeOpenAIServer(t *testing.T) {
	const testKey = "sk-probe-secret-key-123456"
	const customHeaderVal = "hdr-secret-token-abcdef"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			// Deliberately echo the received key in upstream error to verify scrubbing!
			_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid bearer token %s and header %s"}}`, r.Header.Get("Authorization"), r.Header.Get("X-Custom-Auth"))
			return
		}
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-35b","context_length":131072},{"id":"qwen-vl","meta":{"n_ctx_train":65536}}]}`))
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			bodyBytes, _ := io.ReadAll(r.Body)
			var req struct {
				Model    string            `json:"model"`
				Messages []json.RawMessage `json:"messages"`
				Tools    []any             `json:"tools"`
			}
			_ = json.Unmarshal(bodyBytes, &req)

			if req.Model == "slow-model" {
				time.Sleep(200 * time.Millisecond)
			}
			if req.Model == "no-tools-model" && len(req.Tools) > 0 {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"I refuse tools\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				return
			}

			// Detect vision image_url
			if strings.Contains(string(bodyBytes), "image_url") {
				if req.Model == "no-vision-model" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"image_url input is not supported without mmproj"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"red\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				return
			}

			// Detect 2-turn tool round trip
			if len(req.Tools) > 0 {
				if strings.Contains(string(bodyBytes), `"role":"tool"`) {
					// Turn 2: tool result received -> final confirmation
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Confirmed pong\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				// Turn 1: emit tool call
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ratchet_test_ping\",\"arguments\":\"{\\\"value\\\":\\\"pong\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
				return
			}

			// Normal streaming completion with reasoning + usage
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cfg := ProbeEndpointConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  testKey,
		Headers: map[string]string{"X-Custom-Auth": customHeaderVal},
		Policy:  URLPolicy{AllowPrivate: true},
	}

	// 1. Discover models
	disc, err := DiscoverModels(context.Background(), cfg)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if !disc.Supported || len(disc.Models) != 2 {
		t.Fatalf("unexpected discover result: %+v", disc)
	}
	if disc.Models[0].ID != "qwen-35b" || disc.Models[0].ContextWindow != 131072 {
		t.Fatalf("unexpected first discovered model: %+v", disc.Models[0])
	}
	if disc.Models[1].ID != "qwen-vl" || disc.Models[1].ContextWindow != 65536 {
		t.Fatalf("unexpected second discovered model: %+v", disc.Models[1])
	}

	// 2. Endpoint test OK
	epRes := TestEndpoint(context.Background(), cfg)
	if !epRes.OK || !epRes.Reachable || epRes.ModelCount != 2 {
		t.Fatalf("TestEndpoint ok failed: %+v", epRes)
	}

	// 3. Endpoint test 401 + secret scrubbing
	badCfg := cfg
	badCfg.APIKey = "sk-wrong-secret-key-999999"
	epBad := TestEndpoint(context.Background(), badCfg)
	if epBad.OK || !epBad.Reachable || epBad.StatusCode != 401 {
		t.Fatalf("expected 401 failure, got %+v", epBad)
	}
	if strings.Contains(epBad.Error, "sk-wrong-secret-key-999999") || strings.Contains(epBad.Error, customHeaderVal) {
		t.Fatalf("secrets leaked in 401 error: %q", epBad.Error)
	}

	// 4. Full model test (completion + 2-turn tools + vision)
	mRes := TestModel(context.Background(), cfg, "qwen-vl", true)
	if mRes.Status != model.LLMTestStatusOK {
		t.Fatalf("expected status ok, got %+v", mRes)
	}
	if !mRes.Checks.Completion.OK || !mRes.Checks.Completion.Streaming || !mRes.Checks.Completion.UsageReported || !mRes.Checks.Completion.ReasoningSeen {
		t.Fatalf("unexpected completion check: %+v", mRes.Checks.Completion)
	}
	if !mRes.Checks.Tools.OK || mRes.Checks.Tools.Skipped {
		t.Fatalf("unexpected tools check: %+v", mRes.Checks.Tools)
	}
	if !mRes.Checks.Vision.OK || mRes.Checks.Vision.Skipped {
		t.Fatalf("unexpected vision check: %+v", mRes.Checks.Vision)
	}

	// 5. Partial test when tools fail
	noToolsRes := TestModel(context.Background(), cfg, "no-tools-model", false)
	if noToolsRes.Status != model.LLMTestStatusPartial || !noToolsRes.Checks.Completion.OK || noToolsRes.Checks.Tools.OK || !noToolsRes.Checks.Vision.Skipped {
		t.Fatalf("expected partial for no-tools-model, got %+v", noToolsRes)
	}

	// 6. Partial test when vision fails
	noVisRes := TestModel(context.Background(), cfg, "no-vision-model", true)
	if noVisRes.Status != model.LLMTestStatusPartial || !noVisRes.Checks.Completion.OK || !noVisRes.Checks.Tools.OK || noVisRes.Checks.Vision.OK {
		t.Fatalf("expected partial for no-vision-model, got %+v", noVisRes)
	}

	// 7. Slow response respects parent context cancellation / timeout
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	slowRes := TestModel(shortCtx, cfg, "slow-model", false)
	if slowRes.Status != model.LLMTestStatusError || slowRes.Checks.Completion.OK {
		t.Fatalf("expected timeout error for slow-model, got %+v", slowRes)
	}
}

func TestDiscoverModelsHandles404Gracefully(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cfg := ProbeEndpointConfig{BaseURL: srv.URL + "/v1", Policy: URLPolicy{AllowPrivate: true}}
	disc, err := DiscoverModels(context.Background(), cfg)
	if err != nil {
		t.Fatalf("expected graceful 404 discover, got err=%v", err)
	}
	if disc.Supported || disc.Note == "" {
		t.Fatalf("expected Supported=false with note, got %+v", disc)
	}
	epRes := TestEndpoint(context.Background(), cfg)
	if !epRes.OK || !epRes.Reachable || epRes.Note == "" {
		t.Fatalf("expected TestEndpoint 404 to report reachable+ok with note, got %+v", epRes)
	}
}

func TestModelProbeSendsReasoningEffortAndCombinesPartialErrors(t *testing.T) {
	var seenEfforts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReasoningEffort string           `json:"reasoning_effort"`
			Tools           []map[string]any `json:"tools"`
			Messages        []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenEfforts = append(seenEfforts, body.ReasoningEffort)
		if len(body.Tools) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"tools unsupported"}}`))
			return
		}
		for _, m := range body.Messages {
			if _, isArr := m["content"].([]any); isArr {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"vision unsupported"}}`))
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	res := TestModel(context.Background(), ProbeEndpointConfig{
		BaseURL:         srv.URL + "/v1",
		Policy:          URLPolicy{AllowPrivate: true},
		ReasoningEffort: "high",
	}, "m-test", true)

	if res.Status != model.LLMTestStatusPartial {
		t.Fatalf("expected partial status, got %+v", res)
	}
	if !strings.Contains(res.Error, "tool calling failed") || !strings.Contains(res.Error, "vision failed") {
		t.Fatalf("expected top-level error to report both tools and vision failures, got %q", res.Error)
	}
	if len(seenEfforts) < 3 {
		t.Fatalf("expected 3 probe requests, got %d", len(seenEfforts))
	}
	for i, eff := range seenEfforts {
		if eff != "high" {
			t.Fatalf("probe request %d sent reasoning_effort=%q, want high", i, eff)
		}
	}
}
