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
	if got := srv.FidoUnauthChallengeCount(); got != 10 {
		t.Fatalf("saturated unauth count = %d, want 10", got)
	}
	if got := srv.FidoAuthedChallengeCount(); got != 1 {
		t.Fatalf("authed count = %d, want 1 (reserved pool)", got)
	}

	// A brand-new honest user H2 arriving while the map is saturated is NOT
	// locked out; H2 gets a challenge by evicting from a heavy flooder.
	honest2 := startLoginBegin(t, srv, "203.0.113.11:3000")
	if got := srv.FidoUnauthChallengeCount(); got != 10 {
		t.Fatalf("unauth count after H2 begin = %d, want 10", got)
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

// TestSecFidoXFFSpoofingIgnoredInFidoMode proves X-Forwarded-For / X-Real-IP
// cannot spoof the challenge source bucket in fido mode.
func TestSecFidoXFFSpoofingIgnoredInFidoMode(t *testing.T) {
	_, srv, _, _ := newBootstrappedFidoLoginServer(t, true)
	frozen := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time { return frozen })

	for i := 0; i < 45; i++ {
		spoofIP := fmt.Sprintf("203.0.113.%d", i+1)
		rr := doFidoJSONFromIP(t, srv, "198.51.100.9:1234", http.MethodPost, "/api/auth/login/begin", nil, map[string]string{
			"X-Forwarded-For": spoofIP,
			"X-Real-IP":       spoofIP,
		}, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("begin %d code=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
	if got := srv.FidoChallengeCount(); got != 32 {
		t.Fatalf("XFF spoofing bypassed per-source cap: live=%d, want 32", got)
	}
}

// TestSecFidoSameNATSharedIPEvictionWithinRateLimit verifies per-source cap
// eviction stays scoped to the shared IP bucket while authenticated "user:<id>"
// challenges live in a dedicated pool isolated from unauthenticated traffic.
func TestSecFidoSameNATSharedIPEvictionWithinRateLimit(t *testing.T) {
	st, srv, key, cookie := newBootstrappedFidoLoginServer(t, false)
	cur := time.Now().UTC().Add(10 * time.Minute)
	srv.SetFidoClock(func() time.Time { return cur })

	sharedIP := "198.51.100.50:4444"
	victimLogin := startLoginBegin(t, srv, sharedIP)

	cred, err := st.GetWebAuthnCredentialByCredID(context.Background(), base64.RawURLEncoding.EncodeToString(key.credID))
	if err != nil {
		t.Fatal(err)
	}
	rrEv := doFidoJSONFromIP(t, srv, sharedIP, http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/begin",
		nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrEv.Code != http.StatusOK {
		t.Fatalf("enable-vault/begin code=%d body=%s", rrEv.Code, rrEv.Body.String())
	}
	var evBegin model.WebAuthnBeginResponse
	decodeJSONBody(t, rrEv, &evBegin)

	for i := 0; i < 32; i++ {
		_ = startLoginBegin(t, srv, "198.51.100.50:5555")
	}

	rrFin := finishLogin(t, srv, sharedIP, key, victimLogin, 1)
	if rrFin.Code != http.StatusBadRequest || !strings.Contains(rrFin.Body.String(), "unknown or already-used") {
		t.Fatalf("expected victim login evicted with 400, got code=%d body=%s", rrFin.Code, rrFin.Body.String())
	}

	pk, _ := evBegin.PublicKey.(map[string]any)
	evChal, _ := pk["challenge"].(string)
	cd, ad, sig := key.buildAssertion(t, evChal, 2)
	prf := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x77}, 32))
	rrEvFin := doFidoJSONFromIP(t, srv, sharedIP, http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/finish",
		map[string]any{
			"challenge_id": evBegin.ChallengeID,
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
	if rrEvFin.Code != http.StatusOK {
		t.Fatalf("enable-vault/finish should survive same-IP login flood: code=%d body=%s", rrEvFin.Code, rrEvFin.Body.String())
	}
}

// TestSecFidoIPv6Slash64GlobalCapEviction verifies D1 + D2: rotating 2,048 /128
// addresses within one IPv6 /64 collapses into a single /64 bucket (max 32
// unauthenticated challenges), leaving BOTH honest IPv4 login challenges AND
// authenticated "user:<id>" enable-vault challenges completely untouched.
func TestSecFidoIPv6Slash64GlobalCapEviction(t *testing.T) {
	st, srv, key, cookie := newBootstrappedFidoLoginServer(t, false)

	var clockMu sync.Mutex
	cur := time.Now().UTC().Add(10 * time.Minute)
	srv.SetFidoClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	tick := func() {
		clockMu.Lock()
		cur = cur.Add(time.Millisecond)
		clockMu.Unlock()
	}

	// 1. Honest user on IPv4 starts login/begin.
	honestLogin := startLoginBegin(t, srv, "203.0.113.10:1234")
	tick()

	// 2. Authenticated user starts enable-vault/begin ("user:<id>" pool).
	cred, err := st.GetWebAuthnCredentialByCredID(context.Background(), base64.RawURLEncoding.EncodeToString(key.credID))
	if err != nil {
		t.Fatal(err)
	}
	rrEv := doFidoJSONFromIP(t, srv, "203.0.113.11:1234", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/begin",
		nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrEv.Code != http.StatusOK {
		t.Fatalf("enable-vault/begin code=%d body=%s", rrEv.Code, rrEv.Body.String())
	}
	var evBegin model.WebAuthnBeginResponse
	decodeJSONBody(t, rrEv, &evBegin)
	tick()

	// 3. Single attacker with ONE IPv6 /64 sends 2048 login/begin requests from
	//    2048 distinct /128s. All collapse to one /64 bucket (<= 32 live entries).
	for i := 1; i <= 2048; i++ {
		addr := fmt.Sprintf("[2001:db8:dead:beef::%x]:50000", i)
		rr := doFidoJSONFromIP(t, srv, addr, http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
		if rr.Code != http.StatusOK && rr.Code != http.StatusTooManyRequests {
			t.Fatalf("ipv6 /64 begin %d unexpected code=%d body=%s", i, rr.Code, rr.Body.String())
		}
		tick()
	}
	if got := srv.FidoUnauthChallengeCount(); got != 33 { // 1 honest IPv4 + 32 capped for the /64
		t.Fatalf("unauth live challenges = %d, want 33 (1 honest + 32 /64 cap)", got)
	}
	if got := srv.FidoAuthedChallengeCount(); got != 1 {
		t.Fatalf("authed live challenges = %d, want 1", got)
	}

	// 4. Both honest user's login AND authenticated enable-vault succeed!
	rrLoginFin := finishLogin(t, srv, "203.0.113.10:1234", key, honestLogin, 1)
	if rrLoginFin.Code != http.StatusOK {
		t.Fatalf("honest login must survive IPv6 /64 flood, got code=%d body=%s", rrLoginFin.Code, rrLoginFin.Body.String())
	}

	pk, _ := evBegin.PublicKey.(map[string]any)
	evChal, _ := pk["challenge"].(string)
	cd, ad, sig := key.buildAssertion(t, evChal, 2)
	prf := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x77}, 32))
	rrEvFin := doFidoJSONFromIP(t, srv, "203.0.113.11:1234", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/finish",
		map[string]any{
			"challenge_id": evBegin.ChallengeID,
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
	if rrEvFin.Code != http.StatusOK {
		t.Fatalf("authenticated enable-vault must survive IPv6 /64 flood, got code=%d body=%s", rrEvFin.Code, rrEvFin.Body.String())
	}
}

// TestSecFidoIPv4MappedIPv6SharesIPv4Bucket proves ::ffff:a.b.c.d unmaps to
// a.b.c.d and cannot double a single IPv4 host's per-source cap.
func TestSecFidoIPv4MappedIPv6SharesIPv4Bucket(t *testing.T) {
	_, srv, _, _ := newBootstrappedFidoLoginServer(t, true)
	frozen := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	srv.SetFidoClock(func() time.Time { return frozen })

	for i := 0; i < 25; i++ {
		_ = startLoginBegin(t, srv, "198.51.100.42:1000")
		_ = startLoginBegin(t, srv, "[::ffff:198.51.100.42]:2000")
	}
	if got := srv.FidoUnauthChallengeCount(); got != 32 {
		t.Fatalf("IPv4 + IPv4-mapped IPv6 live count = %d, want 32 (shared bucket)", got)
	}
}

// TestSecFidoDistributedTieAtOneGraceAndReservedAuthedPool verifies:
//  1. When distinct sources fill the unauth global cap and all tie at count==1
//     within the 15s grace window, new unauthenticated begins receive HTTP 503
//     with Retry-After rather than evicting in-flight honest ceremonies.
//  2. Authenticated "user:" ceremonies use a dedicated reserved pool and are
//     never evicted or refused even while the unauth pool is 100% saturated.
//  3. Once the oldest tied entry ages past 15s (well before the 3m TTL), a new
//     honest sign-in FIFO-evicts that stale entry instead of suffering a 3m
//     lockout from a low-rate drip attack.
func TestSecFidoDistributedTieAtOneGraceAndReservedAuthedPool(t *testing.T) {
	st, srv, key, cookie := newBootstrappedFidoLoginServer(t, false)
	srv.SetFidoChallengeLimits(4, 16)

	var clockMu sync.Mutex
	cur := time.Now().UTC().Add(10 * time.Minute)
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

	// Honest user H1 starts sign-in at T0.
	honest1 := startLoginBegin(t, srv, "203.0.113.10:1000")
	advance(100 * time.Millisecond)

	// 15 distinct IPv6 /64 botnet sources fill the remaining 15 slots at T0+0.1s..1.6s.
	for i := 1; i <= 15; i++ {
		_ = startLoginBegin(t, srv, fmt.Sprintf("[2001:db8:%x::1]:50000", i))
		advance(100 * time.Millisecond)
	}
	if got := srv.FidoUnauthChallengeCount(); got != 16 {
		t.Fatalf("unauth saturated count = %d, want 16", got)
	}

	// 17th distinct /64 arrives within the 15s grace window -> refused with 503
	// + Retry-After, and H1's in-flight challenge is NOT evicted!
	rrBusy := doFidoJSONFromIP(t, srv, "[2001:db8:9999::1]:50000", http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rrBusy.Code != http.StatusServiceUnavailable {
		t.Fatalf("tie-at-1 within grace code=%d body=%s, want 503", rrBusy.Code, rrBusy.Body.String())
	}
	if ra := rrBusy.Header().Get("Retry-After"); ra == "" {
		t.Fatalf("expected Retry-After header on 503 response")
	}

	// Authenticated user can STILL start & finish enable-vault while unauth is
	// 100% saturated (reserved authenticated pool).
	cred, err := st.GetWebAuthnCredentialByCredID(context.Background(), base64.RawURLEncoding.EncodeToString(key.credID))
	if err != nil {
		t.Fatal(err)
	}
	rrEv := doFidoJSONFromIP(t, srv, "203.0.113.11:1234", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/begin",
		nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrEv.Code != http.StatusOK {
		t.Fatalf("authenticated enable-vault/begin starved while unauth saturated: code=%d body=%s", rrEv.Code, rrEv.Body.String())
	}
	var evBegin model.WebAuthnBeginResponse
	decodeJSONBody(t, rrEv, &evBegin)

	// H1 completes its in-flight sign-in cleanly.
	if rr := finishLogin(t, srv, "203.0.113.10:1000", key, honest1, 1); rr.Code != http.StatusOK {
		t.Fatalf("H1 in-flight login failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
	// Refill the freed slot so all 16 slots are botnet entries (all < 15s old).
	_ = startLoginBegin(t, srv, "[2001:db8:aaaa::1]:50000")
	if got := srv.FidoUnauthChallengeCount(); got != 16 {
		t.Fatalf("unauth count = %d, want 16", got)
	}

	// Still < 15s -> refused with 503.
	rrStillBusy := doFidoJSONFromIP(t, srv, "[2001:db8:bbbb::1]:50000", http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rrStillBusy.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while oldest entry < 15s old, got %d", rrStillBusy.Code)
	}

	// Advance clock by 15s (well short of the 3m TTL): oldest stale botnet entry
	// is now >= 15s old and FIFO-evicted so new honest user H2 is NOT locked out!
	advance(15 * time.Second)
	honest2 := startLoginBegin(t, srv, "203.0.113.12:1000")
	if rr := finishLogin(t, srv, "203.0.113.12:1000", key, honest2, 2); rr.Code != http.StatusOK {
		t.Fatalf("H2 login after grace elapse failed: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Authenticated enable-vault finishes cleanly too.
	pk, _ := evBegin.PublicKey.(map[string]any)
	evChal, _ := pk["challenge"].(string)
	cd, ad, sig := key.buildAssertion(t, evChal, 3)
	prf := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x77}, 32))
	rrEvFin := doFidoJSONFromIP(t, srv, "203.0.113.11:1234", http.MethodPost,
		"/api/security/webauthn/"+cred.ID+"/enable-vault/finish",
		map[string]any{
			"challenge_id": evBegin.ChallengeID,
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
	if rrEvFin.Code != http.StatusOK {
		t.Fatalf("authenticated enable-vault/finish failed: code=%d body=%s", rrEvFin.Code, rrEvFin.Body.String())
	}
}

// TestSecFidoBootstrapPurposeBinding verifies cross-purpose rejection between
// bootstrap-register and login challenges, and that wrong-purpose consume burns
// the challenge.
func TestSecFidoBootstrapPurposeBinding(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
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
		t.Fatal(err)
	}

	rr := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var begin struct {
		ChallengeID string `json:"challenge_id"`
	}
	decodeJSONBody(t, rr, &begin)

	rrWrong := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/login/finish", map[string]any{
		"challenge_id": begin.ChallengeID,
	}, nil, nil)
	if rrWrong.Code != http.StatusBadRequest || !strings.Contains(rrWrong.Body.String(), "purpose mismatch") {
		t.Fatalf("cross-purpose consume code=%d body=%s, want 400 purpose mismatch", rrWrong.Code, rrWrong.Body.String())
	}
	if srv.FidoChallengeCount() != 0 {
		t.Fatalf("expected burned challenge after purpose mismatch, count=%d", srv.FidoChallengeCount())
	}
}

// TestSecVaultMidCeremonyEvictionNoPartialState tests eviction of an in-flight
// pendingRegistration and stepUpToken mid-ceremony via real HTTP handlers and
// verifies zero partial DB state is left behind.
func TestSecVaultMidCeremonyEvictionNoPartialState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	vt := vault.New()
	srv := newFidoServer(t, st, vt)

	ctx := context.Background()
	rawTok, tokHash, _ := auth.GenerateToken()
	_, _ = st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: tokHash, User: "owner", Purpose: "bootstrap",
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
	})
	key1 := newFidoKey(t)
	rr := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
	var b1 struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &b1)
	cd1, att1 := key1.buildRegistration(t, b1.PublicKey["challenge"].(string))
	prf1 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	rr = doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/auth/bootstrap/finish", map[string]any{
		"token":              rawTok,
		"challenge_id":       b1.ChallengeID,
		"key_name":           "Primary",
		"credential_id":      base64.RawURLEncoding.EncodeToString(key1.credID),
		"client_data_json":   cd1,
		"attestation_object": att1,
		"prf_output":         prf1,
	}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/finish code=%d body=%s", rr.Code, rr.Body.String())
	}
	cookie := sessionCookie(t, rr)
	var bootResp struct {
		User string `json:"user"`
	}
	decodeJSONBody(t, rr, &bootResp)
	userID := bootResp.User

	rrAuthBegin := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost,
		"/api/security/webauthn/authenticate/begin", nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrAuthBegin.Code != http.StatusOK {
		t.Fatalf("auth/begin code=%d body=%s", rrAuthBegin.Code, rrAuthBegin.Body.String())
	}
	var ab model.WebAuthnBeginResponse
	decodeJSONBody(t, rrAuthBegin, &ab)
	abChal := ab.PublicKey.(map[string]any)["challenge"].(string)
	acd, aad, asig := key1.buildAssertion(t, abChal, 1)
	rrStep := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost, "/api/security/step-up", map[string]any{
		"method":       "webauthn",
		"challenge_id": ab.ChallengeID,
		"prf_output":   prf1,
		"credential": map[string]any{
			"id":                 base64.RawURLEncoding.EncodeToString(key1.credID),
			"raw_id":             base64.RawURLEncoding.EncodeToString(key1.credID),
			"type":               "public-key",
			"client_data_json":   acd,
			"authenticator_data": aad,
			"signature":          asig,
		},
	}, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrStep.Code != http.StatusOK {
		t.Fatalf("step-up code=%d body=%s", rrStep.Code, rrStep.Body.String())
	}
	var stepResp model.StepUpVerifyResponse
	decodeJSONBody(t, rrStep, &stepResp)

	rrRegBegin := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost,
		"/api/security/webauthn/register/begin",
		map[string]any{"step_up_token": stepResp.StepUpToken},
		map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrRegBegin.Code != http.StatusOK {
		t.Fatalf("register/begin code=%d body=%s", rrRegBegin.Code, rrRegBegin.Body.String())
	}
	var rb model.WebAuthnBeginResponse
	decodeJSONBody(t, rrRegBegin, &rb)
	key2 := newFidoKey(t)
	cd2, att2 := key2.buildRegistration(t, rb.PublicKey.(map[string]any)["challenge"].(string))
	rrRegFin := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost,
		"/api/security/webauthn/register/finish",
		map[string]any{
			"challenge_id":  rb.ChallengeID,
			"name":          "Backup2Touch",
			"step_up_token": stepResp.StepUpToken,
			"credential": map[string]any{
				"id":                 base64.RawURLEncoding.EncodeToString(key2.credID),
				"raw_id":             base64.RawURLEncoding.EncodeToString(key2.credID),
				"type":               "public-key",
				"client_data_json":   cd2,
				"attestation_object": att2,
			},
		},
		map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrRegFin.Code != http.StatusOK {
		t.Fatalf("register/finish (2-touch) code=%d body=%s", rrRegFin.Code, rrRegFin.Body.String())
	}
	var rf model.WebAuthnFinishRegisterResponse
	decodeJSONBody(t, rrRegFin, &rf)
	if !rf.ActivationRequired || rf.PendingID == "" {
		t.Fatalf("expected ActivationRequired with PendingID, got %+v", rf)
	}

	for i := 0; i < 16; i++ {
		if _, err := vt.IssuePendingRegistration(userID, "salt", model.WebAuthnCredential{ID: fmt.Sprintf("evict-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}

	actChal := rf.PublicKey.(map[string]any)["challenge"].(string)
	cd2a, ad2a, sig2a := key2.buildAssertion(t, actChal, 1)
	prf2 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 32))
	rrAct := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost,
		"/api/security/webauthn/register/activate",
		map[string]any{
			"pending_id":    rf.PendingID,
			"challenge_id":  rf.ChallengeID,
			"step_up_token": stepResp.StepUpToken,
			"prf_output":    prf2,
			"credential": map[string]any{
				"id":                 base64.RawURLEncoding.EncodeToString(key2.credID),
				"raw_id":             base64.RawURLEncoding.EncodeToString(key2.credID),
				"type":               "public-key",
				"client_data_json":   cd2a,
				"authenticator_data": ad2a,
				"signature":          sig2a,
			},
		},
		map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrAct.Code != http.StatusBadRequest || !strings.Contains(rrAct.Body.String(), "pending registration not found") {
		t.Fatalf("expected 400 pending registration not found, got code=%d body=%s", rrAct.Code, rrAct.Body.String())
	}
	creds, err := st.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 1 {
		t.Fatalf("partial credential persisted after pendingReg eviction: got %d creds, want 1", len(creds))
	}

	for i := 0; i < 16; i++ {
		if _, _, err := vt.IssueStepUpToken(userID, bytes.Repeat([]byte{byte(i + 1)}, 32)); err != nil {
			t.Fatal(err)
		}
	}
	rrStepEvicted := doFidoJSONFromIP(t, srv, "192.0.2.1:1000", http.MethodPost,
		"/api/security/webauthn/register/begin",
		map[string]any{"step_up_token": stepResp.StepUpToken},
		map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rrStepEvicted.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after step-up eviction, got code=%d body=%s", rrStepEvicted.Code, rrStepEvicted.Body.String())
	}
}

// TestSecIPv6Slash64AuthRateLimitHTTP verifies end-to-end over HTTP that
// rotating /128 addresses inside one IPv6 /64 shares both the 20/5m auth
// failure budget and the 300/5m auth burst ceiling, while a different /64 is
// unaffected.
func TestSecIPv6Slash64AuthRateLimitHTTP(t *testing.T) {
	_, srv, _, _ := newBootstrappedFidoLoginServer(t, true)

	// 1. 20 failed login/finish attempts from 20 distinct /128s in one /64
	//    exhaust authRateLimit (20/5m); the 21st /128 gets HTTP 429.
	for i := 1; i <= 20; i++ {
		addr := fmt.Sprintf("[2001:db8:f00d:1::%x]:40000", i)
		rr := doFidoJSONFromIP(t, srv, addr, http.MethodPost, "/api/auth/login/finish", map[string]any{
			"challenge_id": "nonexistent",
		}, nil, nil)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("failure %d code=%d body=%s, want 400", i, rr.Code, rr.Body.String())
		}
	}
	rrBlocked := doFidoJSONFromIP(t, srv, "[2001:db8:f00d:1::9999]:40000", http.MethodPost, "/api/auth/login/finish", map[string]any{
		"challenge_id": "nonexistent",
	}, nil, nil)
	if rrBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("21st failure in same /64 code=%d body=%s, want 429", rrBlocked.Code, rrBlocked.Body.String())
	}

	// A different /64 is completely unaffected.
	rrOther64 := doFidoJSONFromIP(t, srv, "[2001:db8:f00d:2::1]:40000", http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rrOther64.Code != http.StatusOK {
		t.Fatalf("other /64 login/begin code=%d body=%s, want 200", rrOther64.Code, rrOther64.Body.String())
	}

	// 2. 300 successful login/begins from 300 distinct /128s in one /64 exhaust
	//    authBurstLimit (300/5m); the 301st /128 gets HTTP 429.
	for i := 1; i <= 300; i++ {
		addr := fmt.Sprintf("[2001:db8:f00d:3::%x]:40000", i)
		rr := doFidoJSONFromIP(t, srv, addr, http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("burst %d code=%d body=%s, want 200", i, rr.Code, rr.Body.String())
		}
	}
	rrBurstBlocked := doFidoJSONFromIP(t, srv, "[2001:db8:f00d:3::ffff]:40000", http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rrBurstBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("301st begin in same /64 code=%d body=%s, want 429", rrBurstBlocked.Code, rrBurstBlocked.Body.String())
	}
}
