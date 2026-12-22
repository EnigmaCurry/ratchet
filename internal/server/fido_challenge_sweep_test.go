package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

type loginBeginResult struct {
	ChallengeID string
	Challenge   string
}

func doFidoJSONFromIP(t *testing.T, srv http.Handler, remoteAddr, method, path string, body any, headers map[string]string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

func startLoginBegin(t *testing.T, srv http.Handler, remoteAddr string) loginBeginResult {
	t.Helper()
	rr := doFidoJSONFromIP(t, srv, remoteAddr, http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login/begin from %s code=%d body=%s", remoteAddr, rr.Code, rr.Body.String())
	}
	var out struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &out)
	chal, _ := out.PublicKey["challenge"].(string)
	if out.ChallengeID == "" || chal == "" {
		t.Fatalf("login/begin returned empty challenge_id or challenge: %s", rr.Body.String())
	}
	return loginBeginResult{ChallengeID: out.ChallengeID, Challenge: chal}
}

func finishLogin(t *testing.T, srv http.Handler, remoteAddr string, key *fidoKey, begin loginBeginResult, signCount uint32) *httptest.ResponseRecorder {
	t.Helper()
	cdGet, authData, sig := key.buildAssertion(t, begin.Challenge, signCount)
	return doFidoJSONFromIP(t, srv, remoteAddr, http.MethodPost, "/api/auth/login/finish", map[string]any{
		"challenge_id":       begin.ChallengeID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdGet,
		"authenticator_data": authData,
		"signature":          sig,
	}, nil, nil)
}

func newBootstrappedFidoLoginServer(t *testing.T, initVault bool) (*store.SQLiteStore, *server.Server, *fidoKey, *http.Cookie) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	vt := vault.New()
	srv := newFidoServer(t, st, vt)

	ctx := context.Background()
	rawTok, tokHash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: tokHash, User: "owner", Purpose: "bootstrap",
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}
	key := newFidoKey(t)
	rr := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var begin struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &begin)
	chal, _ := begin.PublicKey["challenge"].(string)
	cdJSON, attObj := key.buildRegistration(t, chal)
	finBody := map[string]any{
		"token":              rawTok,
		"challenge_id":       begin.ChallengeID,
		"key_name":           "YubiKey",
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdJSON,
		"attestation_object": attObj,
		"transports":         []string{"usb"},
	}
	if initVault {
		finBody["prf_output"] = base64.RawURLEncoding.EncodeToString([]byte("00000000000000000000000000000001"))
	}
	rr = doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/bootstrap/finish", finBody, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/finish code=%d body=%s", rr.Code, rr.Body.String())
	}
	return st, srv, key, sessionCookie(t, rr)
}

func TestFidoChallengeFloodBoundedAndPrunedOnExpiry(t *testing.T) {
	_, srv, _, _ := newBootstrappedFidoLoginServer(t, true)

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	// Single-IP abandoned login/begin flood stays capped at per-source limit (32).
	for i := 0; i < 120; i++ {
		_ = startLoginBegin(t, srv, "198.51.100.5:40000")
		if got := srv.FidoChallengeCount(); got > 32 {
			t.Fatalf("after %d single-IP begins: live challenges = %d, want <= 32", i+1, got)
		}
	}
	if got := srv.FidoChallengeCount(); got != 32 {
		t.Fatalf("after 120 single-IP begins: live challenges = %d, want 32", got)
	}

	// Advance fake clock past the 3-minute TTL: the next begin sweeps all 32
	// expired challenges before inserting the new one.
	advance(3*time.Minute + time.Second)
	_ = startLoginBegin(t, srv, "198.51.100.6:40001")
	if got := srv.FidoChallengeCount(); got != 1 {
		t.Fatalf("after expiry sweep + 1 begin: live challenges = %d, want 1", got)
	}

	// Multi-IP abandoned flood across simulated hours stays strictly bounded by
	// the global cap (2048) and drains cleanly after expiry.
	for ip := 1; ip <= 100; ip++ {
		addr := fmt.Sprintf("203.0.113.%d:50000", ip)
		for j := 0; j < 25; j++ {
			_ = startLoginBegin(t, srv, addr)
			if got := srv.FidoChallengeCount(); got > 2048 {
				t.Fatalf("global cap exceeded: got %d > 2048", got)
			}
		}
	}
	if got := srv.FidoChallengeCount(); got != 2048 {
		t.Fatalf("after 2500 multi-IP begins: live challenges = %d, want 2048", got)
	}

	advance(4 * time.Minute)
	_ = startLoginBegin(t, srv, "203.0.113.250:50000")
	if got := srv.FidoChallengeCount(); got != 1 {
		t.Fatalf("after global expiry sweep + 1 begin: live challenges = %d, want 1", got)
	}
}

func TestFidoBootstrapBeginFloodBoundedAndPruned(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})

	rawTok, tokHash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBootstrapToken(context.Background(), model.AuthBootstrapToken{
		TokenHash: tokHash, User: "owner", Purpose: "bootstrap",
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}

	// Abandoned bootstrap/begin calls from one IP must also be bounded and swept.
	for i := 0; i < 80; i++ {
		rr := doFidoJSONFromIP(t, srv, "198.51.100.77:1234", http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("bootstrap/begin %d code=%d body=%s", i, rr.Code, rr.Body.String())
		}
		if got := srv.FidoChallengeCount(); got > 32 {
			t.Fatalf("bootstrap/begin %d: live challenges = %d, want <= 32", i, got)
		}
	}
	if got := srv.FidoChallengeCount(); got != 32 {
		t.Fatalf("after 80 bootstrap/begins: live challenges = %d, want 32", got)
	}

	clockMu.Lock()
	cur = cur.Add(3*time.Minute + time.Second)
	clockMu.Unlock()

	rr := doFidoJSONFromIP(t, srv, "198.51.100.78:1234", http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("post-expiry bootstrap/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := srv.FidoChallengeCount(); got != 1 {
		t.Fatalf("after bootstrap expiry sweep: live challenges = %d, want 1", got)
	}
}

func TestFidoChallengeExpiryBoundary(t *testing.T) {
	_, srv, key, _ := newBootstrappedFidoLoginServer(t, true)

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})

	// Valid right up to the exact 3-minute mark (matches original now.After(expiresAt)).
	b1 := startLoginBegin(t, srv, "198.51.100.10:1000")
	clockMu.Lock()
	cur = cur.Add(3 * time.Minute)
	clockMu.Unlock()
	rr := finishLogin(t, srv, "198.51.100.10:1000", key, b1, 1)
	if rr.Code != http.StatusOK {
		t.Fatalf("login at exact 3m boundary code=%d body=%s, want 200", rr.Code, rr.Body.String())
	}

	// Rejected 1ns past the 3-minute mark and deleted so it can never be reused.
	b2 := startLoginBegin(t, srv, "198.51.100.10:1001")
	clockMu.Lock()
	cur = cur.Add(3*time.Minute + time.Nanosecond)
	clockMu.Unlock()
	rr = finishLogin(t, srv, "198.51.100.10:1001", key, b2, 2)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "challenge expired") {
		t.Fatalf("expired login code=%d body=%s, want 400 challenge expired", rr.Code, rr.Body.String())
	}
	if got := srv.FidoChallengeCount(); got != 0 {
		t.Fatalf("expired challenge remained in map: count=%d", got)
	}

	// Even if time moves backward, the expired challenge was deleted on consume.
	clockMu.Lock()
	cur = cur.Add(-2 * time.Minute)
	clockMu.Unlock()
	rr = finishLogin(t, srv, "198.51.100.10:1001", key, b2, 2)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "unknown or already-used") {
		t.Fatalf("replayed expired challenge code=%d body=%s, want 400 unknown/already-used", rr.Code, rr.Body.String())
	}
}

func TestFidoChallengePerSourceCapEvictsOldestAndPreservesConcurrency(t *testing.T) {
	_, srv, key, _ := newBootstrappedFidoLoginServer(t, true)
	srv.SetFidoChallengeLimits(4, 16)

	// Freeze clock to verify deterministic FIFO eviction via monotonic sequence.
	frozen := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time { return frozen })

	// Honest concurrent sign-ins from the same address (up to per-source cap)
	// all succeed in arbitrary completion order.
	var concurrent [4]loginBeginResult
	for i := range concurrent {
		concurrent[i] = startLoginBegin(t, srv, "198.51.100.20:2000")
	}
	if got := srv.FidoChallengeCount(); got != 4 {
		t.Fatalf("concurrent count = %d, want 4", got)
	}
	signCount := uint32(1)
	for _, idx := range []int{2, 0, 3, 1} {
		rr := finishLogin(t, srv, "198.51.100.20:2000", key, concurrent[idx], signCount)
		signCount++
		if rr.Code != http.StatusOK {
			t.Fatalf("concurrent finish[%d] code=%d body=%s", idx, rr.Code, rr.Body.String())
		}
	}
	if got := srv.FidoChallengeCount(); got != 0 {
		t.Fatalf("count after completing all concurrent sign-ins = %d, want 0", got)
	}

	// Honest user at IP B starts signing in before IP A floods.
	honestB := startLoginBegin(t, srv, "198.51.100.21:2000")

	// IP A issues 6 begins (cap=4): oldest 2 of IP A are evicted; newest 4 survive.
	var aBegins [6]loginBeginResult
	for i := range aBegins {
		aBegins[i] = startLoginBegin(t, srv, "198.51.100.22:2000")
	}
	if got := srv.FidoChallengeCount(); got != 5 { // 1 from B + 4 from A
		t.Fatalf("count with B(1) + A(capped 4) = %d, want 5", got)
	}
	for i := 0; i < 2; i++ {
		rr := finishLogin(t, srv, "198.51.100.22:2000", key, aBegins[i], signCount)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "unknown or already-used") {
			t.Fatalf("evicted aBegins[%d] code=%d body=%s, want 400 unknown/already-used", i, rr.Code, rr.Body.String())
		}
	}
	for i := 2; i < 6; i++ {
		rr := finishLogin(t, srv, "198.51.100.22:2000", key, aBegins[i], signCount)
		signCount++
		if rr.Code != http.StatusOK {
			t.Fatalf("surviving aBegins[%d] code=%d body=%s, want 200", i, rr.Code, rr.Body.String())
		}
	}

	// IP B's challenge was completely unaffected by IP A's flood.
	rr := finishLogin(t, srv, "198.51.100.21:2000", key, honestB, signCount)
	if rr.Code != http.StatusOK {
		t.Fatalf("honest IP B finish code=%d body=%s, want 200", rr.Code, rr.Body.String())
	}
}

func TestFidoChallengeGlobalCapFairness(t *testing.T) {
	st, srv, key, cookie := newBootstrappedFidoLoginServer(t, false)
	srv.SetFidoChallengeLimits(4, 10)

	var clockMu sync.Mutex
	// Start past bootstrap's real-time vault-activate TTL so the first insert
	// sweeps that abandoned bootstrap challenge cleanly.
	cur := time.Now().UTC().Add(10 * time.Minute)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	tick := func() {
		clockMu.Lock()
		cur = cur.Add(time.Second)
		clockMu.Unlock()
	}

	// Honest user H1 starts a login BEFORE a distributed flood begins.
	honest1 := startLoginBegin(t, srv, "203.0.113.10:3000")
	tick()

	// Authenticated user starts an enable-vault challenge from the same IP an
	// attacker will flood, verifying separate "user:" vs "ip:" fairness buckets.
	cred, err := st.GetWebAuthnCredentialByCredID(context.Background(), base64.RawURLEncoding.EncodeToString(key.credID))
	if err != nil {
		t.Fatalf("GetWebAuthnCredentialByCredID: %v", err)
	}
	rrEnable := doFidoJSONFromIP(t, srv, "198.51.100.1:3000", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/begin",
		nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrEnable.Code != http.StatusOK {
		t.Fatalf("enable-vault/begin code=%d body=%s", rrEnable.Code, rrEnable.Body.String())
	}
	var enableBegin model.WebAuthnBeginResponse
	decodeJSONBody(t, rrEnable, &enableBegin)
	tick()

	// Three flooder IPs each push 4 challenges (12 attempts into a global cap of 10).
	// Heavy flooders must absorb all global evictions; single-challenge H1 and
	// the authenticated user's enable-vault challenge must survive untouched.
	for round := 0; round < 4; round++ {
		for f := 1; f <= 3; f++ {
			_ = startLoginBegin(t, srv, fmt.Sprintf("198.51.100.%d:3000", f))
			tick()
		}
	}
	if got := srv.FidoChallengeCount(); got != 10 {
		t.Fatalf("saturated count = %d, want 10", got)
	}

	// A brand-new honest user H2 arriving while the map is saturated is NOT
	// locked out; H2 gets a challenge by evicting from a heavy flooder.
	honest2 := startLoginBegin(t, srv, "203.0.113.11:3000")
	if got := srv.FidoChallengeCount(); got != 10 {
		t.Fatalf("count after H2 begin = %d, want 10", got)
	}

	// Both H1 (started before flood) and H2 (started during saturation) sign in.
	if rr := finishLogin(t, srv, "203.0.113.10:3000", key, honest1, 1); rr.Code != http.StatusOK {
		t.Fatalf("honest1 login failed after global saturation: code=%d body=%s", rr.Code, rr.Body.String())
	}
	if rr := finishLogin(t, srv, "203.0.113.11:3000", key, honest2, 2); rr.Code != http.StatusOK {
		t.Fatalf("honest2 login failed during global saturation: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Authenticated user's enable-vault challenge also survived despite IP
	// 198.51.100.1 flooding unauthenticated login/begin.
	pk, _ := enableBegin.PublicKey.(map[string]any)
	enableChal, _ := pk["challenge"].(string)
	cd, ad, sig := key.buildAssertion(t, enableChal, 3)
	prf := base64.RawURLEncoding.EncodeToString([]byte("12345678901234567890123456789012"))
	rrFin := doFidoJSONFromIP(t, srv, "198.51.100.1:3000", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/finish",
		map[string]any{
			"challenge_id": enableBegin.ChallengeID,
			"prf_output":   prf,
			"credential": map[string]any{
				"id":                 base64.RawURLEncoding.EncodeToString(key.credID),
				"raw_id":             base64.RawURLEncoding.EncodeToString(key.credID),
				"type":               "public-key",
				"client_data_json":   cd,
				"authenticator_data": ad,
				"signature":          sig,
			},
		},
		map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrFin.Code != http.StatusOK {
		t.Fatalf("enable-vault/finish failed after same-IP flood: code=%d body=%s", rrFin.Code, rrFin.Body.String())
	}
}

func TestFidoChallengeSingleUseUnderConcurrentConsume(t *testing.T) {
	_, srv, key, _ := newBootstrappedFidoLoginServer(t, true)

	begin := startLoginBegin(t, srv, "198.51.100.30:4000")
	cdGet, authData, sig := key.buildAssertion(t, begin.Challenge, 1)
	payload := map[string]any{
		"challenge_id":       begin.ChallengeID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdGet,
		"authenticator_data": authData,
		"signature":          sig,
	}

	const workers = 32
	codes := make([]int, workers)
	bodies := make([]string, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			// Use distinct IPs so the auth failure rate limit (20/5m per IP)
			// does not mask challenge-replay rejections.
			rr := doFidoJSONFromIP(t, srv, fmt.Sprintf("198.51.100.%d:4000", 50+idx),
				http.MethodPost, "/api/auth/login/finish", payload, nil, nil)
			codes[idx] = rr.Code
			bodies[idx] = rr.Body.String()
		}(i)
	}
	close(start)
	wg.Wait()

	okCount := 0
	for i, code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusBadRequest:
			if !strings.Contains(bodies[i], "unknown or already-used") {
				t.Fatalf("worker %d: unexpected 400 body=%s", i, bodies[i])
			}
		default:
			t.Fatalf("worker %d: unexpected code=%d body=%s", i, code, bodies[i])
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent consume succeeded %d times, want exactly 1", okCount)
	}
	if got := srv.FidoChallengeCount(); got != 0 {
		t.Fatalf("live challenges after concurrent consume = %d, want 0", got)
	}
}

func TestFidoChallengeStoreNoGoroutineLeak(t *testing.T) {
	_, srv, key, _ := newBootstrappedFidoLoginServer(t, true)

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})

	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 64; i++ {
		_ = startLoginBegin(t, srv, fmt.Sprintf("198.51.100.%d:5000", 1+(i%4)))
	}
	clockMu.Lock()
	cur = cur.Add(5 * time.Minute)
	clockMu.Unlock()

	b := startLoginBegin(t, srv, "198.51.100.99:5000")
	if rr := finishLogin(t, srv, "198.51.100.99:5000", key, b, 1); rr.Code != http.StatusOK {
		t.Fatalf("finish code=%d body=%s", rr.Code, rr.Body.String())
	}

	runtime.GC()
	after := runtime.NumGoroutine()
	if after > before {
		t.Fatalf("goroutine count grew from %d to %d (challenge store must not leak goroutines)", before, after)
	}
}
