package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

func sshTestHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type sshTestEnv struct {
	srv *server.Server
	st  *store.SQLiteStore
	sb  *fakeSandbox
}

func newSSHTestEnv(t *testing.T) *sshTestEnv {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.EnsureUser(t.Context(), "ryan@rymcg.tech", "", ""); err != nil { // as the page does first
		t.Fatal(err)
	}
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		DefaultIdleReapS: 120,
		DataDir:          tmp,
	}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	return &sshTestEnv{srv: srv, st: st, sb: sb}
}

func (e *sshTestEnv) addClient(t *testing.T, id, user, secret string) {
	t.Helper()
	if _, err := e.st.CreateSSHClient(context.Background(), model.SSHClient{
		ID:         id,
		UserID:     user,
		Name:       "test workstation",
		SecretHash: sshTestHash(secret),
		Status:     model.SSHClientStatusActive,
	}); err != nil {
		t.Fatalf("CreateSSHClient: %v", err)
	}
}

func (e *sshTestEnv) addPod(t *testing.T, slug string, sshEnabled, encrypted bool) model.Pod {
	t.Helper()
	// Owned by the SSH client's user: unowned Pods are admin-only.
	p, err := e.st.CreatePod(context.Background(), model.Pod{
		OwnerUserID:  "ryan@rymcg.tech",
		Slug:         slug,
		DisplayName:  slug,
		SSHEnabled:   sshEnabled,
		Encrypted:    encrypted,
		EncryptedDEK: "sealed-dek",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return p
}

// sshBlob builds an OpenSSH key blob from its length-prefixed fields.
func sshBlob(parts ...[]byte) []byte {
	var b bytes.Buffer
	for _, p := range parts {
		var lenb [4]byte
		binary.BigEndian.PutUint32(lenb[:], uint32(len(p)))
		b.Write(lenb[:])
		b.Write(p)
	}
	return b.Bytes()
}

func makeTestEd25519PubLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	blob := sshBlob([]byte("ssh-ed25519"), pub)
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob) + " test@example.com"
}

func doJSON(t *testing.T, srv *server.Server, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestSSHPairCodeAndRegister(t *testing.T) {
	e := newSSHTestEnv(t)

	// Mint a pair code (browser-authenticated).
	rec := doJSON(t, e.srv, http.MethodPost, "/api/ssh/pair-code", map[string]any{"label": "MacBook"}, map[string]string{
		"X-Forwarded-User": "ryan@rymcg.tech",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("pair-code status = %d, body %s", rec.Code, rec.Body.String())
	}
	var pc model.SSHPairCodeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pc); err != nil {
		t.Fatalf("pair-code body: %v", err)
	}
	if pc.Code == "" || pc.ExpiresAt == "" || pc.ServerURL == "" {
		t.Fatalf("unexpected pair code response: %+v", pc)
	}

	// Register a workstation with the code.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/client/register", map[string]any{
		"pair_code": pc.Code,
		"name":      "MacBook",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body %s", rec.Code, rec.Body.String())
	}
	var reg model.SSHClientRegisterResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatalf("register body: %v", err)
	}
	if reg.ClientID == "" || reg.ClientSecret == "" || reg.User != "ryan@rymcg.tech" || reg.ServerURL == "" || reg.RPID == "" || reg.Origin == "" {
		t.Fatalf("unexpected register response: %+v", reg)
	}
	if reg.KeyAdded {
		t.Fatal("expected key_added=false without a public key")
	}

	// The code is single-use.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/client/register", map[string]any{
		"pair_code": pc.Code,
		"name":      "MacBook 2",
	}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("second register status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestSSHRegisterValidatesBeforeConsumingCode(t *testing.T) {
	e := newSSHTestEnv(t)
	rec := doJSON(t, e.srv, http.MethodPost, "/api/ssh/pair-code", nil, map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"})
	var pc model.SSHPairCodeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &pc)

	// Malformed public key must NOT burn the code.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/client/register", map[string]any{
		"pair_code":      pc.Code,
		"name":           "MacBook",
		"ssh_public_key": "not-a-real-key",
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid key register status = %d, body %s", rec.Code, rec.Body.String())
	}

	// The same code still works.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/client/register", map[string]any{
		"pair_code": pc.Code,
		"name":      "MacBook",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register after validation status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestSSHKeyEnrollmentAndFingerprint(t *testing.T) {
	e := newSSHTestEnv(t)
	pub := makeTestEd25519PubLine(t)
	authHdr := map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"}

	rec := doJSON(t, e.srv, http.MethodPost, "/api/ssh/keys", map[string]any{
		"name":       "MacBook",
		"public_key": pub,
	}, authHdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll key status = %d, body %s", rec.Code, rec.Body.String())
	}
	var resp model.SSHEnrollKeyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("enroll body: %v", err)
	}
	if !strings.HasPrefix(resp.Key.Fingerprint, "SHA256:") {
		t.Fatalf("unexpected fingerprint %q", resp.Key.Fingerprint)
	}

	// Duplicate fingerprint is rejected.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/keys", map[string]any{
		"name":       "MacBook again",
		"public_key": pub,
	}, authHdr)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate key status = %d, body %s", rec.Code, rec.Body.String())
	}

	// Unsupported key type is rejected.
	rec = doJSON(t, e.srv, http.MethodPost, "/api/ssh/keys", map[string]any{
		"name":       "bad",
		"public_key": "ssh-dss AAAA comment",
	}, authHdr)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad type status = %d, body %s", rec.Code, rec.Body.String())
	}

	// List keys.
	rec = doJSON(t, e.srv, http.MethodGet, "/api/ssh/keys", nil, authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys status = %d", rec.Code)
	}
	var keys model.SSHKeysResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &keys); err != nil {
		t.Fatalf("list keys body: %v", err)
	}
	if len(keys.Keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys.Keys))
	}

	// Delete key.
	rec = doJSON(t, e.srv, http.MethodDelete, "/api/ssh/keys/"+resp.Key.ID, nil, authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete key status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestSSHListAndDeleteClients(t *testing.T) {
	e := newSSHTestEnv(t)
	e.addClient(t, "client-1", "ryan@rymcg.tech", "secret-1")

	rec := doJSON(t, e.srv, http.MethodGet, "/api/ssh/clients", nil, map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"})
	if rec.Code != http.StatusOK {
		t.Fatalf("list clients status = %d", rec.Code)
	}
	var clients model.SSHClientsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &clients); err != nil {
		t.Fatalf("list clients body: %v", err)
	}
	if len(clients.Clients) != 1 || clients.Clients[0].ID != "client-1" {
		t.Fatalf("unexpected clients: %+v", clients)
	}
	if strings.Contains(rec.Body.String(), "secret_hash") {
		t.Fatal("clients response must never include secret_hash")
	}

	rec = doJSON(t, e.srv, http.MethodDelete, "/api/ssh/clients/client-1", nil, map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete client status = %d, body %s", rec.Code, rec.Body.String())
	}
	if _, err := e.st.GetSSHClient(context.Background(), "client-1"); err == nil {
		t.Fatal("expected client to be deleted")
	}
}

func TestSSHPublicAuthAndPodListing(t *testing.T) {
	e := newSSHTestEnv(t)
	e.addClient(t, "client-1", "ryan@rymcg.tech", "secret-1")
	e.addPod(t, "enabled-pod", true, false)
	e.addPod(t, "locked-pod", true, true)

	auth := "Bearer client-1.secret-1"

	// Bad credentials -> 401.
	rec := doJSON(t, e.srv, http.MethodGet, "/api/ssh/pods", nil, map[string]string{"Authorization": "Bearer client-1.wrong"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad auth status = %d, body %s", rec.Code, rec.Body.String())
	}

	// List pods.
	rec = doJSON(t, e.srv, http.MethodGet, "/api/ssh/pods", nil, map[string]string{"Authorization": auth})
	if rec.Code != http.StatusOK {
		t.Fatalf("list pods status = %d, body %s", rec.Code, rec.Body.String())
	}
	var pods model.SSHPodsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("list pods body: %v", err)
	}
	if len(pods.Pods) != 2 {
		t.Fatalf("expected 2 pods, got %d", len(pods.Pods))
	}

	// Status for the locked (encrypted) pod by slug.
	rec = doJSON(t, e.srv, http.MethodGet, "/api/ssh/pods/locked-pod/status", nil, map[string]string{"Authorization": auth})
	if rec.Code != http.StatusOK {
		t.Fatalf("status status = %d, body %s", rec.Code, rec.Body.String())
	}
	var st model.SSHPodStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status body: %v", err)
	}
	if !st.Encrypted || !st.Locked || st.UnlockURL == "" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestSSHPodConnectPreUpgradeErrors(t *testing.T) {
	e := newSSHTestEnv(t)
	e.addClient(t, "client-1", "ryan@rymcg.tech", "secret-1")
	e.addPod(t, "disabled-pod", false, false)
	e.addPod(t, "locked-pod", true, true)

	auth := "Bearer client-1.secret-1"

	// SSH disabled -> 403 ssh_disabled.
	rec := doJSON(t, e.srv, http.MethodGet, "/api/ssh/pods/disabled-pod/connect", nil, map[string]string{"Authorization": auth})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled connect status = %d, body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "ssh_disabled") {
		t.Fatalf("expected ssh_disabled code, got %s", rec.Body.String())
	}

	// Encrypted + locked -> 423 pod_locked.
	rec = doJSON(t, e.srv, http.MethodGet, "/api/ssh/pods/locked-pod/connect", nil, map[string]string{"Authorization": auth})
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked connect status = %d, body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "pod_locked") || !strings.Contains(rec.Body.String(), "unlock_url") {
		t.Fatalf("expected pod_locked + unlock_url, got %s", rec.Body.String())
	}
}

func TestPodSSHEnabledUpdatePreservesWhenOmitted(t *testing.T) {
	e := newSSHTestEnv(t)
	pod := e.addPod(t, "ssh-update", true, false)

	// Update without ssh_enabled must preserve the existing true value.
	rec := doJSON(t, e.srv, http.MethodPut, "/api/pods/"+pod.ID, map[string]any{
		"display_name": "renamed",
	}, map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"})
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, body %s", rec.Code, rec.Body.String())
	}
	got, err := e.st.GetPod(context.Background(), pod.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if !got.SSHEnabled {
		t.Fatal("ssh_enabled must be preserved when omitted from update")
	}
	if got.DisplayName != "renamed" {
		t.Fatalf("display_name = %q, want %q", got.DisplayName, "renamed")
	}

	// Explicitly disabling works.
	rec = doJSON(t, e.srv, http.MethodPut, "/api/pods/"+pod.ID, map[string]any{
		"ssh_enabled": false,
	}, map[string]string{"X-Forwarded-User": "ryan@rymcg.tech"})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable update status = %d, body %s", rec.Code, rec.Body.String())
	}
	got, _ = e.st.GetPod(context.Background(), pod.ID)
	if got.SSHEnabled {
		t.Fatal("ssh_enabled must be false after explicit disable")
	}
}

func sshWSDial(t *testing.T, tsURL, path, authHeader string) (net.Conn, *bufio.Reader) {
	t.Helper()
	u, err := url.Parse(tsURL)
	if err != nil {
		t.Fatalf("parse ts url: %v", err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("ratchet-ssh-test-key-0123456789abcdef"))
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: " + authHeader + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101, got %q", statusLine)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, br
}

func TestSSHPodConnectServeError(t *testing.T) {
	e := newSSHTestEnv(t)
	e.addClient(t, "client-1", "ryan@rymcg.tech", "secret-1")
	pod := e.addPod(t, "enabled-pod", true, false)
	e.sb.mu.Lock()
	e.sb.sshServeErr = errors.New("boom")
	e.sb.mu.Unlock()

	ts := httptest.NewServer(e.srv)
	defer ts.Close()

	conn, br := sshWSDial(t, ts.URL, "/api/ssh/pods/enabled-pod/connect", "Bearer client-1.secret-1")
	_ = conn

	// First server frame is the error text frame, then a close frame.
	msg := wsReadText(t, br)
	if msg["type"] != "error" || !strings.Contains(msg["message"].(string), "boom") {
		t.Fatalf("unexpected error frame: %+v", msg)
	}
	wsReadClose(t, br)

	e.sb.mu.Lock()
	defer e.sb.mu.Unlock()
	if e.sb.sshServeCalls != 1 || len(e.sb.sshServedPods) != 1 || e.sb.sshServedPods[0] != pod.ID {
		t.Fatalf("ServePodSSH not invoked as expected: calls=%d pods=%v", e.sb.sshServeCalls, e.sb.sshServedPods)
	}
}
