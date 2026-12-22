package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func newFakeCLIOpenAIServer(t *testing.T, expectedKey string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedKey != "" && r.Header.Get("Authorization") != "Bearer "+expectedKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(string(raw), `"tools"`) {
				if strings.Contains(string(raw), `"role":"tool"`) {
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"pong confirmed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ratchet_test_ping\",\"arguments\":\"{\\\"value\\\":\\\"pong\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestRatchetLLMCLIRejectsAPIKeyInArgv(t *testing.T) {
	var out, errOut bytes.Buffer
	code := executeLLM([]string{"add-endpoint", "--name", "Bad", "--base-url", "https://api.example.com/v1", "--api-key", "sk-secret"}, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2 for --api-key in argv, got %d", code)
	}
	if !strings.Contains(errOut.String(), "forbidden") {
		t.Fatalf("expected clear refusal message, got %q", errOut.String())
	}

	errOut.Reset()
	code = executeLLM([]string{"add-endpoint", "--name", "Bad", "--base-url", "https://api.example.com/v1", "--api-key=sk-secret"}, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("expected exit 2 for --api-key=... in argv, got %d", code)
	}
}

func TestRatchetLLMCLIHeadlessSeedingFlowAndSSRF(t *testing.T) {
	const secretKey = "sk-cli-supersecret-424242"
	srv := newFakeCLIOpenAIServer(t, secretKey)
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", filepath.Join(dir, "ratchet.db"))
	t.Setenv("RATCHET_AUTH_MODE", "fido")

	// 1. Seed admin + endpoint via --api-key-stdin and --ensure-admin.
	var out, errOut bytes.Buffer
	code := executeLLM([]string{
		"add-endpoint",
		"--user", "admin@example.com",
		"--ensure-admin",
		"--name", "Local Bifrost",
		"--base-url", srv.URL + "/v1",
		"--api-key-stdin",
		"--max-concurrent", "2",
		"--json",
	}, strings.NewReader("Bearer "+secretKey+"\n"), &out, &errOut)
	if code != 0 {
		t.Fatalf("add-endpoint failed (%d): stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), secretKey) || strings.Contains(errOut.String(), secretKey) {
		t.Fatalf("CLI output leaked API key!")
	}
	var ep model.LLMEndpoint
	if err := json.Unmarshal(out.Bytes(), &ep); err != nil {
		t.Fatalf("decode endpoint json: %v (%s)", err, out.String())
	}
	if !ep.HasAPIKey || ep.APIKeyHint == "" || ep.MaxConcurrent != 2 {
		t.Fatalf("unexpected endpoint metadata: %+v", ep)
	}

	// 2. Also test --api-key-file for a second endpoint.
	keyFile := filepath.Join(dir, "key.txt")
	if err := os.WriteFile(keyFile, []byte(secretKey+"\n"), 0o600); err != nil {
		t.Fatalf("write keyFile: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-endpoint",
		"--user", "admin@example.com",
		"--name", "Second EP",
		"--base-url", srv.URL + "/v1",
		"--api-key-file", keyFile,
	}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("add-endpoint --api-key-file failed (%d): %s", code, errOut.String())
	}
	if strings.Contains(out.String(), secretKey) {
		t.Fatalf("CLI output leaked API key from file!")
	}

	// 3. Add model under endpoint by name and set as default.
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-model",
		"--user", "admin@example.com",
		"--endpoint", "Local Bifrost",
		"--model-id", "qwen-35b",
		"--display-name", "Qwen 35B",
		"--context-window", "131072",
		"--max-tokens", "8192",
		"--set-default",
		"--json",
	}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("add-model failed (%d): %s", code, errOut.String())
	}
	var addModelResp struct {
		Model      model.LLMModel `json:"model"`
		DefaultSet bool           `json:"default_set"`
	}
	if err := json.Unmarshal(out.Bytes(), &addModelResp); err != nil {
		t.Fatalf("decode add-model json: %v", err)
	}
	if !addModelResp.DefaultSet || addModelResp.Model.ModelID != "qwen-35b" || addModelResp.Model.ContextWindow != 131072 {
		t.Fatalf("unexpected add-model response: %+v", addModelResp)
	}

	// 4. Test default model via `ratchet llm test --json` (uses sealed key!).
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"test",
		"--user", "admin@example.com",
		"--json",
	}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("llm test failed (%d): stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), secretKey) {
		t.Fatalf("llm test leaked API key!")
	}
	if !strings.Contains(out.String(), `"status": "ok"`) {
		t.Fatalf("expected status ok in llm test output: %s", out.String())
	}

	// 5. Add a second model and switch default via `set-default`.
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-model",
		"--user", "admin@example.com",
		"--endpoint", ep.ID,
		"--model-id", "qwen-small",
	}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("add-model #2 failed (%d): %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"set-default",
		"--user", "admin@example.com",
		"--model", "qwen-small",
	}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("set-default failed (%d): %s", code, errOut.String())
	}

	// 6. Verify `list --json` shows updated default and never prints raw key.
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{"list", "--user", "admin@example.com", "--json"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("list failed (%d): %s", code, errOut.String())
	}
	if strings.Contains(out.String(), secretKey) {
		t.Fatalf("list leaked API key!")
	}
	var listResp struct {
		DefaultLLMModelID string              `json:"default_llm_model_id"`
		Endpoints         []model.LLMEndpoint `json:"endpoints"`
		Models            []model.LLMModel    `json:"models"`
	}
	if err := json.Unmarshal(out.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list json: %v", err)
	}
	if len(listResp.Endpoints) != 2 || len(listResp.Models) != 2 || listResp.DefaultLLMModelID == "" || listResp.DefaultLLMModelID == addModelResp.Model.ID {
		t.Fatalf("unexpected list result: %+v", listResp)
	}

	// 7. SSRF check: regular user without allow_private_llm_endpoints cannot add loopback endpoint via CLI.
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, err = st.CreateUser(context.Background(), model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})
	_ = st.Close()
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-endpoint",
		"--user", "bob",
		"--name", "Private",
		"--base-url", srv.URL + "/v1",
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatalf("expected non-zero exit when non-admin adds private endpoint, got 0: %s", out.String())
	}

	// 8. D1 CLI: grantee cannot run `ratchet llm test` on a granted model (owner-only).
	st, _ = store.Open(filepath.Join(dir, "ratchet.db"))
	admUser, _ := st.GetUserByUsername(context.Background(), "admin@example.com")
	_, _ = st.GrantLLMModel(context.Background(), "bob", admUser.ID, addModelResp.Model.ID)
	_ = st.SetUserDefaultLLMModel(context.Background(), "bob", addModelResp.Model.ID)
	_ = st.Close()

	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{"test", "--user", "bob", "--model", addModelResp.Model.ID}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatalf("D1 CLI: grantee must NOT be allowed to test grantor's model, stdout=%s", out.String())
	}

	// 9. H2 CLI: --api-key-file rejects directories (non-regular) and oversized files (>64 KiB).
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-endpoint", "--user", "admin@example.com", "--name", "DirKey",
		"--base-url", srv.URL + "/v1", "--api-key-file", dir,
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "regular file") {
		t.Fatalf("H2: expected non-regular file refusal, code=%d stderr=%s", code, errOut.String())
	}
	hugeFile := filepath.Join(dir, "huge.key")
	_ = os.WriteFile(hugeFile, bytes.Repeat([]byte("a"), 70*1024), 0o600)
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-endpoint", "--user", "admin@example.com", "--name", "HugeKey",
		"--base-url", srv.URL + "/v1", "--api-key-file", hugeFile,
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "exceeds maximum size") {
		t.Fatalf("H2: expected oversized key file refusal, code=%d stderr=%s", code, errOut.String())
	}

	// 10. H3 CLI: `add-model --set-default` on a disabled endpoint is refused.
	st, _ = store.Open(filepath.Join(dir, "ratchet.db"))
	epDis := ep
	epDis.Enabled = false
	_, _ = st.UpdateLLMEndpoint(context.Background(), epDis)
	_ = st.Close()
	out.Reset()
	errOut.Reset()
	code = executeLLM([]string{
		"add-model", "--user", "admin@example.com", "--endpoint", ep.ID,
		"--model-id", "disabled-ep-model", "--set-default",
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "disabled endpoint") {
		t.Fatalf("H3: expected refusal for --set-default on disabled endpoint, code=%d stderr=%s", code, errOut.String())
	}
}
