package server

import (
	"fmt"
	"runtime"
	"testing"
	"time"
)

func TestClientBucketKeyNormalization(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"198.51.100.1", "198.51.100.1"},
		{" 198.51.100.1 ", "198.51.100.1"},
		{"192.0.2.1:54321", "192.0.2.1"},
		{"::ffff:192.0.2.1", "192.0.2.1"},
		{"[::ffff:192.0.2.1]:54321", "192.0.2.1"},
		{"::ffff:198.51.100.1", "198.51.100.1"},
		{"[::ffff:198.51.100.1]", "198.51.100.1"},
		{"2001:db8::1", "2001:db8::/64"},
		{"[2001:db8::1]:54321", "2001:db8::/64"},
		{"2001:db8:dead:beef::1", "2001:db8:dead:beef::/64"},
		{"2001:DB8:DEAD:BEEF:1234:5678:9abc:def0", "2001:db8:dead:beef::/64"},
		{"[2001:db8:dead:beef::42]", "2001:db8:dead:beef::/64"},
		{"[2001:db8:dead:beef::42%eth0]:54321", "2001:db8:dead:beef::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"::1", "::/64"},
		{"2001:db8:dead:bee0::1", "2001:db8:dead:bee0::/64"},
		{"user:alice", "user:alice"},
		{"user:abc-123", "user:abc-123"},
		{"mxid:@a:b.c", "mxid:@a:b.c"},
		{"mxid:@alice:example.com", "mxid:@alice:example.com"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := clientBucketKey(tc.in); got != tc.want {
			t.Errorf("clientBucketKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSecFidoChallengeStoreAndIPRateLimiterMemoryBounded verifies bounded map
// sizes and post-expiry reclamation for both fidoChallengeStore and
// ipRateLimiter under single-/64 and distinct-/64 floods.
func TestSecFidoChallengeStoreAndIPRateLimiterMemoryBounded(t *testing.T) {
	var store fidoChallengeStore
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return cur }

	// 1. 10,000 inserts from 1 IPv4 -> capped at 32.
	for i := 0; i < 10000; i++ {
		if _, _, err := store.insertUnauth(&fidoChallenge{
			source:       fidoSourceIP("198.51.100.1"),
			purpose:      "login",
			challengeB64: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			rpID:         "ratchet.example.com",
		}); err != nil {
			t.Fatalf("single-source insert %d: %v", i, err)
		}
	}
	if len(store.unauth.chals) != fidoMaxChallengesPerSource || len(store.unauth.sourceCounts) != 1 {
		t.Fatalf("single-IPv4 flood: chals=%d sources=%d", len(store.unauth.chals), len(store.unauth.sourceCounts))
	}

	// 2. 10,000 inserts from 10,000 /128s in ONE IPv6 /64 -> collapsed to 1 bucket (32 entries).
	for i := 0; i < 10000; i++ {
		if _, _, err := store.insertUnauth(&fidoChallenge{
			source:       fidoSourceIP(fmt.Sprintf("2001:db8:dead:beef::%x", i+1)),
			purpose:      "login",
			challengeB64: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			rpID:         "ratchet.example.com",
		}); err != nil {
			t.Fatalf("single-/64 insert %d: %v", i, err)
		}
	}
	if len(store.unauth.chals) != 2*fidoMaxChallengesPerSource || len(store.unauth.sourceCounts) != 2 {
		t.Fatalf("single-/64 flood: chals=%d sources=%d, want 64 and 2", len(store.unauth.chals), len(store.unauth.sourceCounts))
	}

	// 3. 10,000 distinct IPv6 /64s (beyond grace so FIFO runs) -> capped at 2048.
	store.grace = -1
	for i := 0; i < 10000; i++ {
		if _, _, err := store.insertUnauth(&fidoChallenge{
			source:       fidoSourceIP(fmt.Sprintf("2001:db8:%x:%x::1", (i>>16)+1, i&0xffff)),
			purpose:      "login",
			challengeB64: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			rpID:         "ratchet.example.com",
		}); err != nil {
			t.Fatalf("multi-/64 insert %d: %v", i, err)
		}
	}
	if len(store.unauth.chals) != fidoMaxChallengesGlobal || len(store.unauth.sourceCounts) != fidoMaxChallengesGlobal {
		t.Fatalf("multi-/64 flood: chals=%d sources=%d", len(store.unauth.chals), len(store.unauth.sourceCounts))
	}

	// Advance past TTL -> next insert prunes all 2048 and reallocates both maps.
	cur = cur.Add(fidoChallengeTTL + time.Second)
	if _, _, err := store.insertUnauth(&fidoChallenge{source: fidoSourceIP("203.0.113.1"), purpose: "login"}); err != nil {
		t.Fatalf("post-expiry insert: %v", err)
	}
	if len(store.unauth.chals) != 1 || len(store.unauth.sourceCounts) != 1 {
		t.Fatalf("post-expiry drain: chals=%d sources=%d", len(store.unauth.chals), len(store.unauth.sourceCounts))
	}

	// 4. ipRateLimiter: 100,000 distinct IPv6 /128s in ONE /64 collapse to 1 key
	//    in burst (capped at 300 allowed) and 0 retained keys in refunded fail.
	limCur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	burst := newIPRateLimiter(300, 5*time.Minute)
	fail := newIPRateLimiter(20, 5*time.Minute)
	burst.now = func() time.Time { return limCur }
	fail.now = func() time.Time { return limCur }

	allowedSingle64 := 0
	for i := 0; i < 10000; i++ {
		ip := fmt.Sprintf("2001:db8:cafe:babe::%x", i+1)
		if burst.allowAndRecord(ip) {
			allowedSingle64++
			ok, refund := fail.acquire(ip)
			if ok && refund != nil {
				refund()
			}
		}
	}
	if allowedSingle64 != 300 {
		t.Fatalf("single-/64 burst allowed = %d, want 300", allowedSingle64)
	}
	if len(burst.windows) != 1 {
		t.Fatalf("single-/64 burst map keys = %d, want 1", len(burst.windows))
	}
	if len(fail.windows) != 0 {
		t.Fatalf("refunded fail map retained %d empty keys, want 0", len(fail.windows))
	}

	// 5. ipRateLimiter: 50,000 distinct IPv6 /64s stay strictly capped at
	//    defaultRateLimitMaxKeys (16384), refunded fail retains 0 keys, and
	//    advancing past the 5m window sweeps burst cleanly back to 1.
	burst2 := newIPRateLimiter(300, 5*time.Minute)
	fail2 := newIPRateLimiter(20, 5*time.Minute)
	burst2.now = func() time.Time { return limCur }
	fail2.now = func() time.Time { return limCur }

	admitted := 0
	rejected := 0
	for i := 0; i < 50000; i++ {
		ip := fmt.Sprintf("2001:db8:%x:%x::1", (i>>16)+1, i&0xffff)
		if burst2.allowAndRecord(ip) {
			admitted++
			ok, refund := fail2.acquire(ip)
			if ok && refund != nil {
				refund()
			}
		} else {
			rejected++
		}
	}
	if admitted != defaultRateLimitMaxKeys || rejected != 50000-defaultRateLimitMaxKeys {
		t.Fatalf("distinct-/64 flood: admitted=%d rejected=%d, want %d/%d",
			admitted, rejected, defaultRateLimitMaxKeys, 50000-defaultRateLimitMaxKeys)
	}
	if len(burst2.windows) != defaultRateLimitMaxKeys {
		t.Fatalf("burst2 keys = %d, want %d", len(burst2.windows), defaultRateLimitMaxKeys)
	}
	if len(fail2.windows) != 0 {
		t.Fatalf("fail2 retained %d empty keys after refund, want 0", len(fail2.windows))
	}

	limCur = limCur.Add(5*time.Minute + time.Second)
	if !burst2.allowAndRecord("203.0.113.99") {
		t.Fatal("expected burst2 to accept fresh IP after 5m window expiry")
	}
	if len(burst2.windows) != 1 {
		t.Fatalf("burst2 keys after expiry sweep = %d, want 1", len(burst2.windows))
	}
}

func TestIPRateLimiterCapFailsClosedWithoutUnblockingLimitedKeys(t *testing.T) {
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	l := newIPRateLimiter(2, 5*time.Minute)
	l.maxKeys = 4
	l.now = func() time.Time { return cur }

	// Key A reaches its limit (2/2) and is rate-limited.
	if ok, _ := l.acquire("198.51.100.1"); !ok {
		t.Fatal("A attempt 1 failed")
	}
	if ok, _ := l.acquire("198.51.100.1"); !ok {
		t.Fatal("A attempt 2 failed")
	}
	if ok, _ := l.acquire("198.51.100.1"); ok {
		t.Fatal("A attempt 3 should be rate-limited")
	}

	// Fill remaining 3 key slots (B, C, D) to reach maxKeys = 4.
	for _, ip := range []string{"198.51.100.2", "198.51.100.3", "198.51.100.4"} {
		if ok, _ := l.acquire(ip); !ok {
			t.Fatalf("fill %s failed", ip)
		}
	}
	if len(l.windows) != 4 {
		t.Fatalf("len(windows) = %d, want 4", len(l.windows))
	}

	// New unknown key E must fail closed across all entrypoints without growing
	// the map or evicting A/B/C/D.
	if ok, _ := l.acquire("198.51.100.5"); ok {
		t.Fatal("acquire(E) should fail closed at maxKeys")
	}
	if l.allowAndRecord("198.51.100.5") {
		t.Fatal("allowAndRecord(E) should fail closed at maxKeys")
	}
	if l.allowed("198.51.100.5") {
		t.Fatal("allowed(E) should fail closed at maxKeys")
	}
	l.record("198.51.100.5")
	if len(l.windows) != 4 {
		t.Fatalf("len(windows) grew to %d past maxKeys=4", len(l.windows))
	}

	// Already-limited key A MUST remain blocked (never reset or unblocked).
	if ok, _ := l.acquire("198.51.100.1"); ok {
		t.Fatal("already-limited key A was unblocked at maxKeys")
	}
	if l.allowed("198.51.100.1") {
		t.Fatal("allowed(A) returned true while A is rate-limited")
	}

	// Already-tracked key B (1/2) can still use its remaining 1 slot, then blocks.
	if ok, _ := l.acquire("198.51.100.2"); !ok {
		t.Fatal("tracked key B (1/2) should still be allowed 2nd slot")
	}
	if ok, _ := l.acquire("198.51.100.2"); ok {
		t.Fatal("tracked key B (2/2) should now be blocked")
	}

	// Advancing past the 5m window sweeps expired entries and unblocks E.
	cur = cur.Add(5*time.Minute + time.Second)
	if !l.allowed("198.51.100.5") {
		t.Fatal("allowed(E) should succeed after expired entries are swept")
	}
	if ok, _ := l.acquire("198.51.100.5"); !ok {
		t.Fatal("acquire(E) should succeed after expiry")
	}
	if len(l.windows) != 1 {
		t.Fatalf("len(windows) after expiry sweep = %d, want 1", len(l.windows))
	}
}

func TestIPRateLimiterStage3AuthPropertiesAndIPv6Slash64(t *testing.T) {
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	authRate := newIPRateLimiter(20, 5*time.Minute)
	authBurst := newIPRateLimiter(300, 5*time.Minute)
	authRate.now = func() time.Time { return cur }
	authBurst.now = func() time.Time { return cur }

	// Successful acquire+refund never consumes failure budget and never leaves
	// empty keys; calling refund twice is idempotent and does not erase another failure.
	for i := 0; i < 50; i++ {
		ok, refund := authRate.acquire("198.51.100.10")
		if !ok {
			t.Fatalf("refunded acquire %d unexpectedly blocked", i)
		}
		refund()
		refund() // idempotent second call
	}
	if len(authRate.windows) != 0 {
		t.Fatalf("authRate retained %d keys after full refund, want 0", len(authRate.windows))
	}

	// 20 failed attempts across 20 distinct IPv6 /128s in ONE /64 exhaust the
	// 20/5m failure budget for that entire /64; a different /64 is unaffected.
	for i := 1; i <= 20; i++ {
		ok, _ := authRate.acquire(fmt.Sprintf("2001:db8:aaaa:bbbb::%x", i))
		if !ok {
			t.Fatalf("failure %d within /64 unexpectedly rejected", i)
		}
	}
	if ok, _ := authRate.acquire("2001:db8:aaaa:bbbb::9999"); ok {
		t.Fatal("21st failure in same IPv6 /64 bypassed 20/5m authRateLimit")
	}
	if ok, _ := authRate.acquire("2001:db8:aaaa:bbbc::1"); !ok {
		t.Fatal("distinct IPv6 /64 should not be affected by another /64")
	}

	// IPv4-mapped IPv6 shares the IPv4 bucket.
	for i := 0; i < 10; i++ {
		if ok, _ := authRate.acquire("203.0.113.5"); !ok {
			t.Fatalf("ipv4 failure %d rejected", i)
		}
		if ok, _ := authRate.acquire("::ffff:203.0.113.5"); !ok {
			t.Fatalf("ipv4-mapped failure %d rejected", i)
		}
	}
	if ok, _ := authRate.acquire("203.0.113.5"); ok {
		t.Fatal("21st combined IPv4 + ::ffff:IPv4 failure bypassed 20/5m limit")
	}

	// authBurstLimit (300/5m) applies across IPv6 /64 rotation.
	for i := 1; i <= 300; i++ {
		if !authBurst.allowAndRecord(fmt.Sprintf("2001:db8:1111:2222::%x", i)) {
			t.Fatalf("burst %d rejected prematurely", i)
		}
	}
	if authBurst.allowAndRecord("2001:db8:1111:2222::ffff") {
		t.Fatal("301st request in same IPv6 /64 bypassed 300/5m authBurstLimit")
	}
}

func TestIPRateLimiterVariadicMatrixAtomicityAndCap(t *testing.T) {
	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	ml := newIPRateLimiter(5, 15*time.Minute)
	ml.maxKeys = 4
	ml.now = func() time.Time { return cur }

	// 5 calls for (user:u1, mxid:@alice:example.com) succeed; 6th fails.
	for i := 0; i < 5; i++ {
		if !ml.allowAndRecord("user:u1", "mxid:@alice:example.com") {
			t.Fatalf("matrix call %d rejected", i)
		}
	}
	if ml.allowAndRecord("user:u1", "mxid:@alice:example.com") {
		t.Fatal("6th matrix call bypassed 5/15m limit")
	}

	// Atomicity on limit: mxid:@alice is at 5/5, so user:u2 must NOT be charged
	// or inserted when paired with mxid:@alice.
	if ml.allowAndRecord("user:u2", "mxid:@alice:example.com") {
		t.Fatal("expected blocked mxid to reject paired user:u2")
	}
	if _, exists := ml.windows["user:u2"]; exists {
		t.Fatal("rejected variadic allowAndRecord leaked user:u2 into map")
	}

	// Fill remaining 2 key slots (len=4: user:u1, mxid:@alice, user:u2, mxid:@bob).
	if !ml.allowAndRecord("user:u2", "mxid:@bob:example.com") {
		t.Fatal("expected (user:u2, mxid:@bob) allowed")
	}
	if len(ml.windows) != 4 {
		t.Fatalf("len(windows) = %d, want 4", len(ml.windows))
	}

	// Atomicity on maxKeys: user:u2 is tracked (1/5), mxid:@carol is new -> must
	// fail closed WITHOUT incrementing user:u2!
	if ml.allowAndRecord("user:u2", "mxid:@carol:example.com") {
		t.Fatal("expected fail-closed when new key exceeds maxKeys")
	}
	if got := len(ml.windows["user:u2"]); got != 1 {
		t.Fatalf("user:u2 count mutated to %d on fail-closed variadic call, want 1", got)
	}

	// Duplicate normalized IPv6 /64 keys in one variadic call count once.
	cur = cur.Add(15*time.Minute + time.Second)
	if !ml.allowAndRecord("2001:db8:cafe:1::1", "2001:db8:cafe:1::2") {
		t.Fatal("expected deduplicated /64 call allowed after expiry")
	}
	if got := len(ml.windows["2001:db8:cafe:1::/64"]); got != 1 {
		t.Fatalf("deduplicated /64 count = %d, want 1", got)
	}
}

func TestIPRateLimiterNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()

	cur := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	l := newIPRateLimiter(20, 5*time.Minute)
	l.maxKeys = 64
	l.now = func() time.Time { return cur }

	for i := 0; i < 500; i++ {
		ip := fmt.Sprintf("2001:db8:%x::1", i+1)
		ok, refund := l.acquire(ip)
		if ok && i%2 == 0 {
			refund()
		}
		if i%100 == 0 {
			cur = cur.Add(6 * time.Minute)
		}
	}

	runtime.GC()
	after := runtime.NumGoroutine()
	if after > before {
		t.Fatalf("goroutine count grew from %d to %d (ipRateLimiter must not leak goroutines)", before, after)
	}
}
