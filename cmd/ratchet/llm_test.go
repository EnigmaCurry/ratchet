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

func TestLLMCLIGrantRevokeAndGrants(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", filepath.Join(dir, "ratchet.db"))
	t.Setenv("RATCHET_SECRETS_KEY_FILE", filepath.Join(dir, "auth", "secrets.key"))

	ctx := context.Background()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	admin, _ := st.CreateUser(ctx, model.User{ID: "adm1", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob1", Username: "bob", Role: model.UserRoleUser})
	carol, _ := st.CreateUser(ctx, model.User{ID: "carol1", Username: "carol", Role: model.UserRoleUser})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "qwen-35b", DisplayName: "Qwen 35B", Enabled: true})
	bobEp, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: bob.ID, Name: "Bob Cloud", BaseURL: "https://api.example.com/v1", Enabled: true})
	bobM, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: bobEp.ID, OwnerUserID: bob.ID, ModelID: "bob-m", Enabled: true})
	_ = st.Close()

	var out, errOut bytes.Buffer

	// Non-admin cannot grant.
	if code := executeLLM([]string{"grant", "--user", "bob", "--model", bobM.ID, "--to", "carol"}, strings.NewReader(""), &out, &errOut); code == 0 {
		t.Fatalf("non-admin CLI grant must fail, got 0")
	}

	// Admin grants to bob with --set-default.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grant", "--user", "admin", "--model", "qwen-35b", "--to", "bob", "--set-default"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("grant to bob failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "to 1 new user(s); defaults set: 1; total grants: 1") {
		t.Fatalf("unexpected CLI grant bob output: %s", out.String())
	}

	// Admin grants to --all-users --set-default (bob already granted+default, adds carol -> granted_count=1, defaults_set=1).
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grant", "--user", "admin", "--model", m.ID, "--all-users", "--set-default", "--json"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("grant --all-users failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"granted_count": 1`) || !strings.Contains(out.String(), `"defaults_set": 1`) {
		t.Fatalf("unexpected CLI grant --all-users JSON counts: %s", out.String())
	}

	// List grants in JSON.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grants", "--user", "admin", "--json"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("grants --json failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"grantee_username": "bob"`) || !strings.Contains(out.String(), `"grantee_username": "carol"`) {
		t.Fatalf("grants output missing bob/carol: %s", out.String())
	}

	// Revoke from bob clears both grant and bob's default.
	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"revoke", "--user", "admin", "--model", m.ID, "--from", "bob"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("revoke bob failed (%d): %s", code, errOut.String())
	}

	st, _ = store.Open(filepath.Join(dir, "ratchet.db"))
	defer st.Close()
	if _, err := st.GetAccessibleLLMModel(ctx, bob.ID, m.ID); err == nil {
		t.Fatalf("bob should no longer have access after revoke")
	}
	if us, _ := st.GetUserSettings(ctx, bob.ID); us != nil && us.DefaultLLMModelID != "" {
		t.Fatalf("bob default_llm_model_id should be cleared after revoke, got %q", us.DefaultLLMModelID)
	}
	if _, err := st.GetAccessibleLLMModel(ctx, carol.ID, m.ID); err != nil {
		t.Fatalf("carol grant should remain active: %v", err)
	}

	// Demote admin -> operator CLI can still inspect (dormant) and revoke grants,
	// while creating new grants remains blocked for non-admins.
	admin.Role = model.UserRoleUser
	if _, err := st.UpdateUserAdmin(ctx, admin); err != nil {
		t.Fatalf("demote admin: %v", err)
	}
	_ = st.Close()

	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grant", "--user", "admin", "--model", m.ID, "--to", "bob"}, strings.NewReader(""), &out, &errOut); code == 0 {
		t.Fatalf("expected demoted admin grant to fail, got 0: %s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"grants", "--user", "admin", "--json"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("grants on demoted admin failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"grantor_active_admin": false`) || !strings.Contains(out.String(), `"dormant": true`) || !strings.Contains(out.String(), `"grantee_username": "carol"`) {
		t.Fatalf("demoted admin grants JSON missing dormant/carol fields: %s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := executeLLM([]string{"revoke", "--user", "admin", "--model", m.ID, "--from", "carol"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("revoke carol on demoted admin failed (%d): %s", code, errOut.String())
	}

	st, _ = store.Open(filepath.Join(dir, "ratchet.db"))
	defer st.Close()
	if gs, _ := st.ListLLMGrantsForGrantee(ctx, carol.ID); len(gs) != 0 {
		t.Fatalf("expected carol grant deleted after CLI revoke on demoted admin, got %d", len(gs))
	}
}
