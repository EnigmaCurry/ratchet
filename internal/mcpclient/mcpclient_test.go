package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestMain intercepts RATCHET_MCP_STUB=1 so the compiled test binary doubles as
// a zero-dependency Go stdio MCP stub server with configurable modes.
func TestMain(m *testing.M) {
	if os.Getenv("RATCHET_MCP_STUB") == "1" {
		runStubStdioServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runStubStdioServer implements a configurable JSON-RPC 2.0 MCP stdio stub for tests.
func runStubStdioServer() {
	mode := os.Getenv("STUB_MODE")
	if pidFile := os.Getenv("STUB_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if mode == "crash_secret" {
		fmt.Fprintf(os.Stderr, "fatal startup error using token=%s\n", os.Getenv("SECRET_TOKEN"))
		os.Exit(1)
	}
	if mode == "hang_with_grandchild" {
		gc := exec.Command("sh", "-c", "sleep 300")
		if err := gc.Start(); err == nil {
			if gcFile := os.Getenv("STUB_GRANDCHILD_PID_FILE"); gcFile != "" {
				_ = os.WriteFile(gcFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
			}
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	writeResp := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		if len(req.ID) == 0 {
			// notification (e.g. notifications/initialized)
			continue
		}

		switch req.Method {
		case "initialize":
			if mode == "malformed" {
				_, _ = os.Stdout.WriteString("not-valid-json-at-all\n")
				continue
			}
			if mode == "oversized" {
				big := strings.Repeat("A", 32*1024)
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": ProtocolVersion,
						"serverInfo":      map[string]any{"name": big},
					},
				})
				continue
			}
			// Send an unsolicited notification before the real response to test framing.
			writeResp(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/message",
				"params":  map[string]any{"data": "hello"},
			})
			writeResp(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "stub-stdio", "version": "1.0.0"},
				},
			})

		case "tools/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Cursor == "" {
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "echo",
								"description": "Echo text back.\nSecond line of description.",
								"inputSchema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"message": map[string]any{"type": "string"},
										"count":   map[string]any{"type": "integer", "minimum": 1},
									},
									"required":             []string{"message"},
									"additionalProperties": false,
								},
							},
							{
								"name":        "slow",
								"description": "Hangs until killed.",
								"inputSchema": map[string]any{"type": "object"},
							},
						},
						"nextCursor": "page-2",
					},
				})
			} else {
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "make_image",
								"description": "Returns a tiny PNG image and audio clip.",
								"inputSchema": map[string]any{"type": "object"},
							},
							{
								"name":        "big_text",
								"description": "Returns a long text output.",
								"inputSchema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"size": map[string]any{"type": "integer"},
									},
								},
							},
							{
								"name":        "fail_tool",
								"description": "Returns isError: true.",
								"inputSchema": map[string]any{"type": "object"},
							},
							{
								"name":        "secret_echo",
								"description": "Reports whether SECRET_TOKEN env var arrived.",
								"inputSchema": map[string]any{"type": "object"},
							},
						},
					},
				})
			}

		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if callMarker := os.Getenv("STUB_CALL_MARKER"); callMarker != "" {
				_ = os.WriteFile(callMarker, []byte(p.Name), 0o600)
			}
			switch p.Name {
			case "echo":
				msg, _ := p.Arguments["message"].(string)
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content":           []map[string]any{{"type": "text", "text": "echo: " + msg}},
						"structuredContent": map[string]any{"echoed": msg},
					},
				})
			case "slow":
				time.Sleep(60 * time.Second)
			case "make_image":
				// Minimal valid 1x1 PNG header bytes for testing binary write.
				pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
				wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "Generated preview"},
							{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(pngBytes)},
							{"type": "audio", "mimeType": "audio/wav", "data": base64.StdEncoding.EncodeToString(wavBytes)},
						},
					},
				})
			case "big_text":
				sz := 5000
				if n, ok := p.Arguments["size"].(float64); ok && int(n) > 0 {
					sz = int(n)
				}
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": strings.Repeat("x", sz)}},
					},
				})
			case "fail_tool":
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]any{{"type": "text", "text": "upstream quota exceeded"}},
					},
				})
			case "secret_echo":
				got := os.Getenv("SECRET_TOKEN")
				status := "missing"
				if got == "super-secret-xyz-9876" {
					status = "matched"
				}
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "secret_status=" + status}},
					},
				})
			default:
				writeResp(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "unknown tool"},
				})
			}
		}
	}
}

// --- Stub Streamable HTTP MCP server ----------------------------------------

type stubHTTPServer struct {
	server *httptest.Server

	mu              sync.Mutex
	useSSE          bool
	oauth401        bool
	malformed       bool
	oversized       bool
	echoAuthError   bool
	requireAuth     string
	sessionID       string
	deleteReceived  atomic.Bool
	initializedSeen atomic.Bool
	callCount       atomic.Int32
	lastProtoHeader string
}

func newStubHTTPServer(t *testing.T) *stubHTTPServer {
	t.Helper()
	st := &stubHTTPServer{sessionID: "sess-abc-123"}
	st.server = httptest.NewServer(http.HandlerFunc(st.handle))
	t.Cleanup(st.server.Close)
	return st
}

func (s *stubHTTPServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		if r.Header.Get("Mcp-Session-Id") == s.sessionID {
			s.deleteReceived.Store(true)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.mu.Lock()
	oauth401 := s.oauth401
	useSSE := s.useSSE
	malformed := s.malformed
	oversized := s.oversized
	echoAuthError := s.echoAuthError
	requireAuth := s.requireAuth
	s.lastProtoHeader = r.Header.Get("MCP-Protocol-Version")
	s.mu.Unlock()

	if oauth401 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp", resource_metadata="https://example.com/.well-known/oauth-protected-resource"`)
		http.Error(w, "OAuth required", http.StatusUnauthorized)
		return
	}
	if echoAuthError {
		http.Error(w, "invalid header: "+r.Header.Get("Authorization"), http.StatusInternalServerError)
		return
	}
	if requireAuth != "" && r.Header.Get("Authorization") != requireAuth {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	if req.Method == "notifications/initialized" {
		s.initializedSeen.Store(true)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if malformed {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{broken json"))
		return
	}

	writePayload := func(resp any) {
		b, _ := json.Marshal(resp)
		w.Header().Set("Mcp-Session-Id", s.sessionID)
		if useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": keepalive\n\n"))
			_, _ = w.Write([]byte(`data: {"jsonrpc":"2.0","method":"notifications/progress","params":{"p":1}}` + "\n\n"))
			_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}

	if oversized {
		writePayload(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  map[string]any{"blob": strings.Repeat("Z", 32*1024)},
		})
		return
	}

	switch req.Method {
	case "initialize":
		writePayload(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "stub-http", "version": "1.0.0"},
			},
		})
	case "tools/list":
		var p struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.Cursor == "" {
			writePayload(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "lookup",
							"description": "Look up an item by query or id.",
							"inputSchema": map[string]any{
								"$schema": "https://json-schema.org/draft/2020-12/schema",
								"$defs": map[string]any{
									"idFilter": map[string]any{
										"type":       "object",
										"properties": map[string]any{"id": map[string]any{"type": "integer", "minimum": 1}},
										"required":   []string{"id"},
									},
								},
								"type": "object",
								"properties": map[string]any{
									"mode":   map[string]any{"type": "string", "enum": []string{"fast", "deep"}},
									"filter": map[string]any{"$ref": "#/$defs/idFilter"},
								},
								"required": []string{"mode"},
							},
						},
					},
					"nextCursor": "p2",
				},
			})
		} else {
			writePayload(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "ping",
							"description": "Simple health ping.",
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				},
			})
		}
	case "tools/call":
		s.callCount.Add(1)
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.Name == "ping" {
			writePayload(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pong"}},
				},
			})
			return
		}
		writePayload(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content":           []map[string]any{{"type": "text", "text": fmt.Sprintf("mode=%v", p.Arguments["mode"])}},
				"structuredContent": map[string]any{"ok": true, "mode": p.Arguments["mode"]},
			},
		})
	}
}

// --- Helper to write config files -------------------------------------------

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stubStdioServerConfig(extraEnv map[string]string) map[string]any {
	env := map[string]string{"RATCHET_MCP_STUB": "1"}
	for k, v := range extraEnv {
		env[k] = v
	}
	return map[string]any{
		"description": "Stub stdio MCP server",
		"command":     os.Args[0],
		"args":        []string{"-test.run=^$"},
		"env":         env,
	}
}

// --- Tests ------------------------------------------------------------------

func TestConfigLayeringAndServersNeverContactsServers(t *testing.T) {
	dir := t.TempDir()
	podCfg := filepath.Join(dir, "mcp.json")
	botsDir := filepath.Join(dir, "bots")
	botCfg := filepath.Join(botsDir, "coder", "mcp.json")

	// Point pod server at a non-existent binary to prove `servers` never spawns anything.
	writeTestJSON(t, podCfg, map[string]any{
		"mcpServers": map[string]any{
			"shared": map[string]any{
				"description": "Pod shared server",
				"command":     "/nonexistent/does-not-run",
				"args":        []string{"pod-arg"},
			},
			"disabled_by_obj": map[string]any{
				"description": "Will be disabled by object",
				"url":         "http://127.0.0.1:1/never-called",
			},
			"disabled_by_null": map[string]any{
				"description": "Will be disabled by null",
				"url":         "http://127.0.0.1:1/never-called-2",
			},
		},
	})
	writeTestJSON(t, botCfg, map[string]any{
		"mcpServers": map[string]any{
			"shared": map[string]any{
				"description": "Bot replacement server",
				"url":         "https://bot-only.example/mcp",
			},
			"disabled_by_obj":  map[string]any{"disabled": true},
			"disabled_by_null": nil,
			"bot_only": map[string]any{
				"description": "Extra bot server",
				"command":     "/nonexistent/bot-cmd",
			},
		},
	})

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"servers"}, RunOptions{
		Stdout:            &stdout,
		Stderr:            &stderr,
		DefaultConfigPath: podCfg,
		DefaultBotsDir:    botsDir,
		EnvLookup: func(k string) (string, bool) {
			if k == "RATCHET_BOT" {
				return "coder", true
			}
			return "", false
		},
	})
	if code != ExitOK {
		t.Fatalf("servers exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "shared\t[http, bot]\tBot replacement server") {
		t.Errorf("shared not replaced by bot:\n%s", out)
	}
	if !strings.Contains(out, "bot_only\t[stdio, bot]\tExtra bot server") {
		t.Errorf("bot_only missing:\n%s", out)
	}
	if strings.Contains(out, "disabled_by_obj") || strings.Contains(out, "disabled_by_null") {
		t.Errorf("disabled servers should be omitted by default:\n%s", out)
	}

	// Verify --all shows disabled entries, and calling a disabled server fails with ExitUsageConfig.
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"servers", "--all", "--bot", "coder"}, RunOptions{
		Stdout:            &stdout,
		Stderr:            &stderr,
		DefaultConfigPath: podCfg,
		DefaultBotsDir:    botsDir,
	})
	if code != ExitOK || !strings.Contains(stdout.String(), "disabled_by_obj\t[disabled, bot]") || !strings.Contains(stdout.String(), "disabled_by_null\t[disabled, bot]") {
		t.Fatalf("servers --all exit=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	stderr.Reset()
	code = Run(context.Background(), []string{"tools", "disabled_by_obj", "--bot", "coder"}, RunOptions{
		Stdout:            &stdout,
		Stderr:            &stderr,
		DefaultConfigPath: podCfg,
		DefaultBotsDir:    botsDir,
	})
	if code != ExitUsageConfig || !strings.Contains(stderr.String(), "disabled") {
		t.Fatalf("disabled server call exit=%d stderr=%s", code, stderr.String())
	}

	// Bot name path traversal must be rejected.
	stderr.Reset()
	code = Run(context.Background(), []string{"servers", "--bot", "../evil"}, RunOptions{
		Stdout:            &stdout,
		Stderr:            &stderr,
		DefaultConfigPath: podCfg,
		DefaultBotsDir:    botsDir,
	})
	if code != ExitUsageConfig {
		t.Fatalf("path traversal bot name exit=%d, want %d", code, ExitUsageConfig)
	}
}

func TestStdioLifecyclePaginationCallAndOutputs(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	outDir := filepath.Join(dir, "mcp-output")
	callMarker := filepath.Join(dir, "called.txt")

	// Write a Pod .env file to verify automatic .env loading + ${VAR} expansion.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET_TOKEN=super-secret-xyz-9876\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"stub": stubStdioServerConfig(map[string]string{
				"SECRET_TOKEN":     "${SECRET_TOKEN}",
				"STUB_CALL_MARKER": callMarker,
			}),
		},
	})

	run := func(args []string, stdin string) (int, string, string) {
		var out, errBuf bytes.Buffer
		var in *strings.Reader
		if stdin != "" {
			in = strings.NewReader(stdin)
		} else {
			in = strings.NewReader("")
		}
		code := Run(context.Background(), args, RunOptions{
			Stdin:             in,
			Stdout:            &out,
			Stderr:            &errBuf,
			DefaultConfigPath: cfgPath,
			DefaultOutputDir:  outDir,
			EnvLookup:         func(string) (string, bool) { return "", false },
		})
		return code, out.String(), errBuf.String()
	}

	// 1. tools (paginated summary: tools from page 1 and page 2).
	code, out, errOut := run([]string{"tools", "stub"}, "")
	if code != ExitOK {
		t.Fatalf("tools exit=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"echo\tEcho text back. Second line of description.", "make_image", "big_text", "fail_tool", "secret_echo"} {
		if !strings.Contains(out, want) {
			t.Errorf("tools summary missing %q:\n%s", want, out)
		}
	}

	// 2. tools <server> <tool> shows full inputSchema.
	code, out, errOut = run([]string{"tools", "stub", "echo"}, "")
	if code != ExitOK || !strings.Contains(out, `"additionalProperties": false`) || !strings.Contains(out, `"message"`) {
		t.Fatalf("tool detail exit=%d out=%s err=%s", code, out, errOut)
	}

	// 3. Invalid arguments rejected locally BEFORE calling server (exit 3).
	code, _, errOut = run([]string{"call", "stub", "echo", `{"count":"not-an-int","extra":1}`}, "")
	if code != ExitValidation {
		t.Fatalf("bad args exit=%d, want %d; stderr=%s", code, ExitValidation, errOut)
	}
	if !strings.Contains(errOut, "message") || !strings.Contains(errOut, "count") {
		t.Errorf("validation error should name failing paths/fields: %s", errOut)
	}
	if _, err := os.Stat(callMarker); !os.IsNotExist(err) {
		t.Fatal("server tools/call was invoked despite local schema validation failure")
	}

	// 4. Successful call via inline JSON, @file, and stdin "-".
	code, out, errOut = run([]string{"call", "stub", "echo", `{"message":"hello","count":2}`}, "")
	if code != ExitOK {
		t.Fatalf("call inline exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "BEGIN EXTERNAL MCP OUTPUT (nonce: ") ||
		!strings.Contains(out, "server: stub, tool: echo)") ||
		!strings.Contains(out, "END EXTERNAL MCP OUTPUT (nonce: ") ||
		!strings.Contains(out, "UNTRUSTED EXTERNAL DATA") ||
		!strings.Contains(out, "echo: hello") ||
		!strings.Contains(out, `"echoed": "hello"`) {
		t.Errorf("unexpected call output:\n%s", out)
	}

	argsFile := filepath.Join(dir, "args.json")
	if err := os.WriteFile(argsFile, []byte(`{"message":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run([]string{"call", "stub", "echo", "@" + argsFile}, "")
	if code != ExitOK || !strings.Contains(out, "echo: from-file") {
		t.Fatalf("call @file exit=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = run([]string{"call", "stub", "echo", "-"}, `{"message":"from-stdin"}`)
	if code != ExitOK || !strings.Contains(out, "echo: from-stdin") {
		t.Fatalf("call stdin exit=%d out=%s err=%s", code, out, errOut)
	}

	// 5. ${VAR} expanded from .env reached server, and --debug never prints secret value.
	code, out, errOut = run([]string{"call", "stub", "secret_echo", "--debug"}, "")
	if code != ExitOK || !strings.Contains(out, "secret_status=matched") {
		t.Fatalf("secret_echo exit=%d out=%s err=%s", code, out, errOut)
	}
	if strings.Contains(out, "super-secret-xyz-9876") || strings.Contains(errOut, "super-secret-xyz-9876") {
		t.Fatalf("secret leaked in stdout/debug!\nout=%s\nerr=%s", out, errOut)
	}

	// 6. isError: true returns ExitToolError (4) and still prints wrapped output.
	code, out, errOut = run([]string{"call", "stub", "fail_tool"}, "")
	if code != ExitToolError || !strings.Contains(out, "upstream quota exceeded") || !strings.Contains(out, "isError: true") {
		t.Fatalf("fail_tool exit=%d out=%s err=%s", code, out, errOut)
	}

	// 7. Image and audio content saved to files (no base64 dumped to stdout).
	code, out, errOut = run([]string{"call", "stub", "make_image"}, "")
	if code != ExitOK {
		t.Fatalf("make_image exit=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "[image saved:") || !strings.Contains(out, "view_image") || !strings.Contains(out, "[audio saved:") {
		t.Fatalf("expected image & audio saved notices:\n%s", out)
	}
	if strings.Contains(out, "iVBOR") {
		t.Fatalf("base64 image data leaked to stdout:\n%s", out)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) < 2 {
		t.Fatalf("expected saved image+audio files in %s: entries=%v err=%v", outDir, entries, err)
	}
	var foundPNG bool
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".png") {
			data, _ := os.ReadFile(filepath.Join(outDir, e.Name()))
			if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}) {
				foundPNG = true
			}
		}
	}
	if !foundPNG {
		t.Fatalf("saved PNG file did not contain decoded PNG header")
	}

	// 8. Stdout cap spills full output to a file and prints its path.
	code, out, errOut = run([]string{"call", "stub", "big_text", `{"size":4000}`, "--max-output", "256"}, "")
	if code != ExitOK {
		t.Fatalf("big_text exit=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "output truncated: showing 256 of ") || !strings.Contains(out, "full output written to ") {
		t.Fatalf("expected truncation + spill path:\n%s", out)
	}
	if len(out) > 1024 {
		t.Fatalf("stdout was not capped: len=%d", len(out))
	}
	var foundSpill bool
	entries, _ = os.ReadDir(outDir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "-output.txt") {
			data, _ := os.ReadFile(filepath.Join(outDir, e.Name()))
			if strings.Count(string(data), "x") == 4000 {
				foundSpill = true
			}
		}
	}
	if !foundSpill {
		t.Fatalf("spill file did not contain full 4000-byte output")
	}
}

func TestStdioSecretRedactedOnCrash(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"crash": stubStdioServerConfig(map[string]string{
				"STUB_MODE":    "crash_secret",
				"SECRET_TOKEN": "${MY_SECRET}",
			}),
		},
	})
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), []string{"tools", "crash", "--debug"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
		EnvLookup: func(k string) (string, bool) {
			if k == "MY_SECRET" {
				return "tok-never-print-me-777", true
			}
			return "", false
		},
	})
	if code != ExitTransport {
		t.Fatalf("crash exit=%d, want %d; stderr=%s", code, ExitTransport, errBuf.String())
	}
	if strings.Contains(errBuf.String(), "tok-never-print-me-777") {
		t.Fatalf("secret leaked in stderr error: %s", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in crash stderr: %s", errBuf.String())
	}
}

func TestStdioTimeoutKillsProcessGroupAndGrandchild(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	pidFile := filepath.Join(dir, "server.pid")
	gcFile := filepath.Join(dir, "grandchild.pid")

	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"hang": stubStdioServerConfig(map[string]string{
				"STUB_MODE":                "hang_with_grandchild",
				"STUB_PID_FILE":            pidFile,
				"STUB_GRANDCHILD_PID_FILE": gcFile,
			}),
		},
	})

	var out, errBuf bytes.Buffer
	start := time.Now()
	code := Run(context.Background(), []string{"call", "hang", "slow", "--timeout", "500ms"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
	})
	elapsed := time.Since(start)
	if code != ExitTransport {
		t.Fatalf("timeout exit=%d, want %d; stderr=%s", code, ExitTransport, errBuf.String())
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}

	readPID := func(p string) int {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read pid file %s: %v", p, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			t.Fatalf("bad pid in %s: %q", p, string(b))
		}
		return pid
	}
	srvPID := readPID(pidFile)
	gcPID := readPID(gcFile)

	// Both the stdio server and its grandchild must be dead (ESRCH).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srvDead := !pidAlive(srvPID)
		gcDead := !pidAlive(gcPID)
		if srvDead && gcDead {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process leaked after timeout: server(%d) alive=%v, grandchild(%d) alive=%v",
		srvPID, pidAlive(srvPID), gcPID, pidAlive(gcPID))
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	if err == nil {
		// Check /proc/<pid>/stat for zombie state just in case.
		if b, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); rerr == nil {
			if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
				return false
			}
		}
		return true
	}
	return err != syscall.ESRCH
}

func TestStreamableHTTPJSONAndSSEAndValidationAndOAuth401(t *testing.T) {
	srv := newStubHTTPServer(t)
	srv.requireAuth = "Bearer http-secret-token-999"

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"description": "Stub Streamable HTTP server",
				"url":         srv.server.URL,
				"headers": map[string]string{
					"Authorization": "Bearer ${HTTP_TOKEN}",
				},
			},
		},
	})

	env := func(k string) (string, bool) {
		if k == "HTTP_TOKEN" {
			return "http-secret-token-999", true
		}
		return "", false
	}

	// 1. JSON mode: pagination, $ref/$defs validation, successful call, DELETE on close.
	for _, sse := range []bool{false, true} {
		srv.mu.Lock()
		srv.useSSE = sse
		srv.mu.Unlock()
		srv.deleteReceived.Store(false)
		srv.initializedSeen.Store(false)
		srv.callCount.Store(0)

		var out, errBuf bytes.Buffer
		code := Run(context.Background(), []string{"tools", "remote"}, RunOptions{
			Stdout:            &out,
			Stderr:            &errBuf,
			DefaultConfigPath: cfgPath,
			EnvLookup:         env,
		})
		if code != ExitOK || !strings.Contains(out.String(), "lookup") || !strings.Contains(out.String(), "ping") {
			t.Fatalf("sse=%v tools exit=%d out=%s err=%s", sse, code, out.String(), errBuf.String())
		}
		if !srv.initializedSeen.Load() {
			t.Fatalf("sse=%v: notifications/initialized was not sent", sse)
		}
		if !srv.deleteReceived.Load() {
			t.Fatalf("sse=%v: DELETE session cleanup was not sent", sse)
		}

		// Local validation rejects invalid $ref nested property BEFORE HTTP tools/call.
		out.Reset()
		errBuf.Reset()
		code = Run(context.Background(), []string{"call", "remote", "lookup", `{"mode":"fast","filter":{"id":0}}`}, RunOptions{
			Stdout:            &out,
			Stderr:            &errBuf,
			DefaultConfigPath: cfgPath,
			EnvLookup:         env,
		})
		if code != ExitValidation {
			t.Fatalf("sse=%v bad $ref args exit=%d, want %d; err=%s", sse, code, ExitValidation, errBuf.String())
		}
		if srv.callCount.Load() != 0 {
			t.Fatalf("sse=%v: server received tools/call despite validation failure", sse)
		}
		if !strings.Contains(errBuf.String(), "filter.id") {
			t.Errorf("sse=%v: validation error missing nested path filter.id: %s", sse, errBuf.String())
		}

		// Valid call succeeds.
		out.Reset()
		errBuf.Reset()
		code = Run(context.Background(), []string{"call", "remote", "lookup", `{"mode":"deep","filter":{"id":7}}`}, RunOptions{
			Stdout:            &out,
			Stderr:            &errBuf,
			DefaultConfigPath: cfgPath,
			EnvLookup:         env,
		})
		if code != ExitOK || !strings.Contains(out.String(), "mode=deep") || !strings.Contains(out.String(), `"ok": true`) {
			t.Fatalf("sse=%v valid call exit=%d out=%s err=%s", sse, code, out.String(), errBuf.String())
		}
	}

	// 2. OAuth-only 401 challenge produces exact clear error message.
	srv.mu.Lock()
	srv.oauth401 = true
	srv.mu.Unlock()
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), []string{"tools", "remote"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
		EnvLookup:         env,
	})
	if code != ExitTransport || !strings.Contains(errBuf.String(), OAuthUnsupportedMsg) {
		t.Fatalf("oauth 401 exit=%d stderr=%q, want %q", code, errBuf.String(), OAuthUnsupportedMsg)
	}

	// 3. Server error echoing Authorization header is redacted.
	srv.mu.Lock()
	srv.oauth401 = false
	srv.echoAuthError = true
	srv.mu.Unlock()
	errBuf.Reset()
	code = Run(context.Background(), []string{"tools", "remote", "--debug"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
		EnvLookup:         env,
	})
	if code != ExitTransport {
		t.Fatalf("echoAuthError exit=%d", code)
	}
	if strings.Contains(errBuf.String(), "http-secret-token-999") {
		t.Fatalf("HTTP token leaked in error/debug output: %s", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in error output: %s", errBuf.String())
	}
}

func TestMalformedAndOversizedResponses(t *testing.T) {
	// 1. Malformed stdio response.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"bad_stdio": stubStdioServerConfig(map[string]string{"STUB_MODE": "malformed"}),
		},
	})
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), []string{"tools", "bad_stdio"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
	})
	if code != ExitTransport || !strings.Contains(errBuf.String(), "malformed") {
		t.Fatalf("malformed stdio exit=%d stderr=%s", code, errBuf.String())
	}

	// 2. Oversized stdio response (tested with tight maxBytes on StdioTransport).
	tr, err := StartStdio(ExpandedServer{
		ResolvedServer: ResolvedServer{
			Name:    "over_stdio",
			Command: os.Args[0],
			Args:    []string{"-test.run=^$"},
		},
		Env: map[string]string{"RATCHET_MCP_STUB": "1", "STUB_MODE": "oversized"},
	}, NewRedactor(), nil)
	if err != nil {
		t.Fatalf("StartStdio: %v", err)
	}
	defer tr.Close()
	tr.maxBytes = 4096
	c := NewClient(tr, NewRedactor())
	_, err = c.Initialize(context.Background())
	if err == nil || ExitCodeForError(err) != ExitTransport || !strings.Contains(err.Error(), "oversized") {
		t.Fatalf("oversized stdio err=%v, want TransportError(oversized)", err)
	}

	// 3. Malformed HTTP response.
	hs := newStubHTTPServer(t)
	hs.malformed = true
	ht, err := NewHTTPTransport(ExpandedServer{
		ResolvedServer: ResolvedServer{Name: "bad_http", URL: hs.server.URL},
	}, nil, NewRedactor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hc := NewClient(ht, NewRedactor())
	_, err = hc.Initialize(context.Background())
	if err == nil || ExitCodeForError(err) != ExitTransport || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed http err=%v", err)
	}

	// 4. Oversized HTTP JSON and SSE responses.
	for _, sse := range []bool{false, true} {
		hs.mu.Lock()
		hs.malformed = false
		hs.oversized = true
		hs.useSSE = sse
		hs.mu.Unlock()
		ht2, err := NewHTTPTransport(ExpandedServer{
			ResolvedServer: ResolvedServer{Name: "over_http", URL: hs.server.URL},
		}, nil, NewRedactor(), nil)
		if err != nil {
			t.Fatal(err)
		}
		ht2.maxBytes = 4096
		hc2 := NewClient(ht2, NewRedactor())
		_, err = hc2.Initialize(context.Background())
		if err == nil || ExitCodeForError(err) != ExitTransport || (!strings.Contains(err.Error(), "oversized") && !strings.Contains(err.Error(), "exceeded")) {
			t.Fatalf("sse=%v oversized http err=%v", sse, err)
		}
	}
}

func TestMissingEnvVarAndConfigErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	writeTestJSON(t, cfgPath, map[string]any{
		"mcpServers": map[string]any{
			"needs_tok": map[string]any{
				"url":     "https://mcp.example.com/mcp",
				"headers": map[string]string{"Authorization": "Bearer ${MISSING_SECRET_XYZ}"},
			},
		},
	})
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), []string{"tools", "needs_tok"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
		EnvLookup:         func(string) (string, bool) { return "", false },
	})
	if code != ExitUsageConfig || !strings.Contains(errBuf.String(), "MISSING_SECRET_XYZ") || !strings.Contains(errBuf.String(), "request_secret_env") {
		t.Fatalf("missing var exit=%d stderr=%s", code, errBuf.String())
	}

	// Malformed mcp.json returns ExitUsageConfig.
	if err := os.WriteFile(cfgPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	code = Run(context.Background(), []string{"servers"}, RunOptions{
		Stdout:            &out,
		Stderr:            &errBuf,
		DefaultConfigPath: cfgPath,
	})
	if code != ExitUsageConfig {
		t.Fatalf("bad mcp.json exit=%d, want %d", code, ExitUsageConfig)
	}
}
