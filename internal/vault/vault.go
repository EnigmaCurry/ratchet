package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	challengeTTL  = 3 * time.Minute
	pendingRegTTL = 3 * time.Minute
	stepUpTTL     = 5 * time.Minute

	maxChallengesPerUser     = 32
	maxChallengesGlobal      = 2048
	maxPendingRegsPerUser    = 16
	maxPendingRegsGlobal     = 1024
	maxSlotMigrationsPerUser = 16
	maxSlotMigrationsGlobal  = 1024
	maxStepUpTokensPerUser   = 16
	maxStepUpTokensGlobal    = 1024

	rateWindow     = time.Minute
	maxFailuresMin = 8
)

// ErrRateLimited is returned when too many failed unlock/factor verifications occur.
var ErrRateLimited = errors.New("vault: too many failed verification attempts; wait 1 minute")

// WebAuthnChallenge holds a single-use server-issued WebAuthn challenge.
type WebAuthnChallenge struct {
	ID               string
	User             string
	Purpose          string // "register" | "authenticate" | "activate"
	ChallengeB64     string
	PRFSaltB64       string
	RPID             string
	UserVerification string // "discouraged" | "preferred" | "required"
	ExpiresAt        time.Time
	seq              uint64
}

// PendingRegistration holds a verified WebAuthn credential awaiting a 2nd-touch
// PRF assertion on authenticators (such as YubiKey < 5.8) that do not emit PRF
// output during MakeCredential.
type PendingRegistration struct {
	ID         string
	User       string
	Credential model.WebAuthnCredential
	PRFSaltB64 string
	ExpiresAt  time.Time
	seq        uint64
}

// PendingSlotMigration holds a cryptographically verified touch-only (`uv=0`)
// WebAuthn PRF output for a legacy `"preferred"` credential while awaiting a
// one-time PIN assertion to re-wrap the credential's slot to touch-only.
type PendingSlotMigration struct {
	ID                string
	User              string
	CredDBID          string
	CredentialIDB64   string
	TouchPRFOutputB64 string
	ExpiresAt         time.Time
	seq               uint64
}

type stepUpGrant struct {
	User      string
	VaultPriv []byte // 32-byte P-256 Vault private key held transiently in RAM for backup-key enrollment
	ExpiresAt time.Time
	seq       uint64
}

type unlockedPodEntry struct {
	dek             []byte
	unlockedAt      time.Time
	autoLockSeconds int
	unlockMethod    string // "" (newly created / DEK-direct), "webauthn", or "recovery"
	unlockCredID    string // canonical base64url FIDO2 credential_id when unlockMethod == "webauthn"
}

// Vault manages Ratchet's zero-knowledge Pod keyring strictly in process RAM.
// It stores NO server master key: Pod DEKs can only be unwrapped using a
// live WebAuthn PRF (`hmac-secret`) hardware-key touch or the user's 256-bit
// Offline Recovery Key, and unlocked Pod DEKs are wiped automatically when the
// FIDO authentication auto-lockout window expires or on daemon restart.
type Vault struct {
	mu             sync.Mutex
	beforeUnlock   func(ctx context.Context, podID string) error
	readPod        func(ctx context.Context, podID string) (model.Pod, error)
	onLock         func(podID string) error // see OnLock
	unlocked       map[string]*unlockedPodEntry
	due            map[string]struct{}  // locked by the end of their time, LockPodAndFinish or LockedAtStart, and onLock is still to be done
	held           map[string]*podHold  // the Pods being unlocked or in onLock; see tryHold
	locking        map[string]struct{}  // the Pods that lockExpired has begun with
	lockSlots      chan struct{}        // of maxLockWork
	failing        map[string]time.Time // when it was last logged that the auto-lock of a Pod fails
	locks          uint64               // how often any Pod was locked
	lastLock       map[string]uint64    // locks at each Pod's last one
	challenges     map[string]WebAuthnChallenge
	pendingRegs    map[string]PendingRegistration
	slotMigrations map[string]PendingSlotMigration
	stepUpTokens   map[string]*stepUpGrant
	failedAttempts map[string][]time.Time

	nextSeq        uint64
	chalPerUserCap int // 0 uses maxChallengesPerUser (overridable in tests)
	chalGlobalCap  int // 0 uses maxChallengesGlobal (overridable in tests)

	nowFn func() time.Time
}

// podHold is one unlock or onLock of a Pod, and what has changed of the Pod during it.
type podHold struct {
	done            chan struct{} // closed at the end
	autoLockSeconds int           // set by UpdatePodAutoLock
	forgotten       bool          // set by ForgetPod
}

// New creates an empty zero-knowledge in-memory Vault keyring. Every encrypted
// Pod starts locked on daemon startup.
func New() *Vault {
	return &Vault{
		unlocked:       map[string]*unlockedPodEntry{},
		due:            map[string]struct{}{},
		held:           map[string]*podHold{},
		locking:        map[string]struct{}{},
		lockSlots:      make(chan struct{}, maxLockWork),
		failing:        map[string]time.Time{},
		lastLock:       map[string]uint64{},
		challenges:     map[string]WebAuthnChallenge{},
		pendingRegs:    map[string]PendingRegistration{},
		slotMigrations: map[string]PendingSlotMigration{},
		stepUpTokens:   map[string]*stepUpGrant{},
		failedAttempts: map[string][]time.Time{},
		nowFn:          time.Now,
	}
}

// wipeLocked locks the Pod: its key is gone, and every unlock that has begun fails. It
// reports whether there was a key.
func (v *Vault) wipeLocked(podID string) bool {
	v.locks++
	v.lastLock[podID] = v.locks
	e, ok := v.unlocked[podID]
	if ok {
		ZeroBytes(e.dek)
		delete(v.unlocked, podID)
	}
	return ok
}

func (v *Vault) lockDueLocked(podID string) {
	v.wipeLocked(podID)
	v.due[podID] = struct{}{}
}

// expireLocked locks all Pods whose time is over.
func (v *Vault) expireLocked() {
	now := v.now().UTC()
	for podID, e := range v.unlocked {
		if entryExpired(e, now) {
			v.lockDueLocked(podID)
		}
	}
}

type unlockBegunKey struct{}

// UnlockBegins returns ctx for an unlock that begins now. The unlock fails if its Pod is
// locked after this, for whatever reason, and however long it waits: a locked Pod needs an
// unlock that began after the lock. Without this an unlock begins with the call of the Vault.
func (v *Vault) UnlockBegins(ctx context.Context) context.Context {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.expireLocked() // what is over already is not a later lock
	return context.WithValue(ctx, unlockBegunKey{}, v.locks)
}

// stillBegunLocked fails if the Pod was locked since UnlockBegins.
func (v *Vault) stillBegunLocked(ctx context.Context, podID string) error {
	if v.lastLock[podID] > ctx.Value(unlockBegunKey{}).(uint64) {
		return fmt.Errorf("%w: it was locked meanwhile: %w", ErrStaysLocked, model.ErrPodLocked)
	}
	return nil
}

func (v *Vault) now() time.Time { return v.nowFn() }

func effectiveAutoLockS(seconds int) int {
	if seconds <= 0 {
		return model.DefaultAutoLockSeconds
	}
	return seconds
}

// ErrStaysLocked is returned by an unlock that BeforeUnlock's function has refused.
var ErrStaysLocked = errors.New("the Pod stays locked")

// BeforeUnlock has fn called at each unlock of a locked Pod, before its key can be used,
// however the Pod came to be locked: by LockPod, by the end of its time, or because this
// process has not unlocked it yet. If fn fails the Pod stays locked. ctx is that of the
// unlock. fn must not unlock a Pod.
func (v *Vault) BeforeUnlock(fn func(ctx context.Context, podID string) error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.beforeUnlock = fn
}

// ReadPodWith has an unlock with the Vault key read its Pod again with fn, since the caller
// may have read it long before. If fn fails, the unlock fails.
func (v *Vault) ReadPodWith(fn func(ctx context.Context, podID string) (model.Pod, error)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.readPod = fn
}

// tryHold takes the Pod for an unlock or for its onLock, which exclude each other. If
// another has it, it returns a channel that is closed when that one is done.
func (v *Vault) tryHold(podID string) (busy <-chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if h, ok := v.held[podID]; ok {
		return h.done
	}
	v.held[podID] = &podHold{done: make(chan struct{})}
	return nil
}

func (v *Vault) release(podID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	close(v.held[podID].done)
	delete(v.held, podID)
}

// finishLock does what is still to be done of the lock of a Pod, see OnLock. The
// caller holds the Pod. If it fails, it is still to be done.
func (v *Vault) finishLock(podID string) error {
	v.mu.Lock()
	_, due := v.due[podID]
	onLock := v.onLock
	v.mu.Unlock()
	if !due {
		return nil
	}
	if onLock != nil {
		if err := onLock(podID); err != nil {
			return err
		}
	}
	v.mu.Lock()
	delete(v.due, podID)
	_, failed := v.failing[podID]
	delete(v.failing, podID)
	v.mu.Unlock()
	if failed {
		log.Printf("ratchet [INFO] the auto-lock of pod %s is finished now", podID)
	}
	return nil
}

// logAgainAfter is how often it is logged that the auto-lock of a Pod still fails.
const logAgainAfter = 10 * time.Minute

func (v *Vault) logFailure(podID string, err error) {
	v.mu.Lock()
	now := v.now()
	last, failed := v.failing[podID]
	quiet := failed && now.Sub(last) < logAgainAfter
	if !quiet {
		v.failing[podID] = now
	}
	v.mu.Unlock()
	if !quiet {
		log.Printf("ratchet [WARN] the auto-lock of pod %s is not finished: it stays locked, and this is tried again: %v", podID, err)
	}
}

// UnlockPodWithDEK loads an unwrapped 32-byte DEK into RAM for pod. It returns the zero
// time if the Pod stays locked (see BeforeUnlock).
func (v *Vault) UnlockPodWithDEK(pod model.Pod, dek []byte) time.Time {
	until, _ := v.unlockPodWithDEKAndOrigin(context.Background(), pod, dek, "", "", nil)
	return until
}

func (v *Vault) unlockPodWithDEKAndOrigin(ctx context.Context, pod model.Pod, dek []byte, method, credIDB64 string, readPod func(context.Context, string) (model.Pod, error)) (time.Time, error) {
	if ctx.Value(unlockBegunKey{}) == nil {
		ctx = v.UnlockBegins(ctx)
	}
	// While the Pod is held nothing else unlocks it: found locked, it still is when its
	// key is set.
	for busy := v.tryHold(pod.ID); busy != nil; busy = v.tryHold(pod.ID) {
		select {
		case <-busy:
		case <-ctx.Done():
			return time.Time{}, fmt.Errorf("%w: %w", ErrStaysLocked, ctx.Err())
		}
	}
	defer v.release(pod.ID)
	// What changes from here on is noted in the podHold.
	if readPod != nil {
		var err error
		if pod, err = readPod(ctx, pod.ID); err != nil {
			return time.Time{}, fmt.Errorf("%w: %w", ErrStaysLocked, err)
		}
	}

	v.mu.Lock()
	v.expireLocked()
	if err := v.stillBegunLocked(ctx, pod.ID); err != nil {
		v.mu.Unlock()
		return time.Time{}, err // whoever locked it does the rest
	}
	if _, ok := v.unlocked[pod.ID]; !ok {
		beforeUnlock := v.beforeUnlock
		v.mu.Unlock()
		// First the rest of the lock: it must neither be left out nor hit the unlocked Pod.
		err := v.finishLock(pod.ID)
		if err == nil && beforeUnlock != nil {
			err = beforeUnlock(ctx, pod.ID)
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: %w", ErrStaysLocked, err)
		}
		v.mu.Lock()
	}
	defer v.mu.Unlock()
	hold := v.held[pod.ID]
	if hold.forgotten {
		return time.Time{}, fmt.Errorf("%w: it was deleted: %w", ErrStaysLocked, model.ErrNotFound)
	}
	if err := v.stillBegunLocked(ctx, pod.ID); err != nil {
		return time.Time{}, err
	}
	autoS := effectiveAutoLockS(pod.AutoLockSeconds)
	if hold.autoLockSeconds > 0 {
		autoS = hold.autoLockSeconds
	}
	now := v.now().UTC()
	if prev, ok := v.unlocked[pod.ID]; ok {
		ZeroBytes(prev.dek)
	}
	v.unlocked[pod.ID] = &unlockedPodEntry{
		dek:             bytes.Clone(dek),
		unlockedAt:      now,
		autoLockSeconds: autoS,
		unlockMethod:    method,
		unlockCredID:    credIDB64,
	}
	return now.Add(time.Duration(autoS) * time.Second), nil
}

// UnlockPodWithVaultKey decrypts pod.EncryptedDEK using the transiently
// unwrapped 32-byte Vault private key and loads ONLY pod's DEK into RAM.
func (v *Vault) UnlockPodWithVaultKey(pod model.Pod, vaultPriv []byte) (time.Time, error) {
	return v.UnlockPodWithVaultKeyOrigin(context.Background(), pod, vaultPriv, "", "")
}

// UnlockPodWithVaultKeyOrigin decrypts pod.EncryptedDEK using the transiently
// unwrapped 32-byte Vault private key, recording the unlocking factor's origin
// (method + canonical FIDO2 credential ID) so timeout extension can be bound to
// the exact token that unlocked the Pod. If the Pod's last unlock ran out it waits for the
// rest of that lock (see OnLock). It stays locked if ctx ends before it is unlocked.
func (v *Vault) UnlockPodWithVaultKeyOrigin(ctx context.Context, pod model.Pod, vaultPriv []byte, method, credIDB64 string) (time.Time, error) {
	if !pod.Encrypted {
		return time.Time{}, nil
	}
	dek, err := UnsealPodDEKWithPrivateKey(vaultPriv, pod.ID, pod.EncryptedDEK)
	if err != nil {
		return time.Time{}, err
	}
	defer ZeroBytes(dek)
	v.mu.Lock()
	readPod := v.readPod
	v.mu.Unlock()
	return v.unlockPodWithDEKAndOrigin(ctx, pod, dek, method, credIDB64, readPod)
}

// PodUnlockOrigin reports how the Pod is currently unlocked in RAM: its
// unlocking method and (for "webauthn") the canonical base64url FIDO2 credential
// ID that unlocked it, plus whether it is currently unlocked.
func (v *Vault) PodUnlockOrigin(podID string) (method string, credIDB64 string, unlocked bool) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.unlocked[podID]
	if !ok {
		return "", "", false
	}
	if entryExpired(e, now) {
		v.lockDueLocked(podID)
		return "", "", false
	}
	return e.unlockMethod, e.unlockCredID, true
}

// SetPodUnlockOrigin latches the unlocking factor for an already-unlocked Pod,
// used when a newly created encrypted Pod (unlockMethod == "") first extends its
// timeout with a verified FIDO2 token.
func (v *Vault) SetPodUnlockOrigin(podID, method, credIDB64 string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.unlocked[podID]; ok {
		e.unlockMethod = method
		e.unlockCredID = credIDB64
	}
}

// LockPod wipes a Pod's DEK from RAM immediately, for a Pod that is about to be deleted. Returns
// true if it was unlocked. The rest of its lock is still to be done (see OnLock) unless ForgetPod
// follows: the deletion can fail.
func (v *Vault) LockPod(podID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.unlocked[podID]; !ok {
		v.wipeLocked(podID)
		return false
	}
	v.lockDueLocked(podID)
	return true
}

// LockPodAndFinish is LockPod for a Pod that is not about to be deleted: it also ends what
// still runs in the Pod, with the function given to OnLock. An unlock that is under way
// or still waits fails; this waits for its end, or that of an onLock. If it returns an error, the Pod is
// locked, but the rest is still to be done, as after its time is over.
func (v *Vault) LockPodAndFinish(podID string) error {
	v.mu.Lock()
	v.lockDueLocked(podID)
	v.mu.Unlock()
	for busy := v.tryHold(podID); busy != nil; busy = v.tryHold(podID) {
		<-busy
	}
	defer v.release(podID)
	return v.finishLock(podID)
}

// ForgetPod is LockPod for a Pod that has been deleted: nothing is left to be done.
func (v *Vault) ForgetPod(podID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if h, ok := v.held[podID]; ok {
		h.forgotten = true
	}
	v.wipeLocked(podID)
	delete(v.due, podID)
	delete(v.failing, podID)
}

// TouchPod checks whether an unlocked Pod's FIDO authentication window has
// expired and immediately wipes its DEK if so. Normal activity never extends
// the FIDO authentication auto-lockout window; only fresh unlock or verified
// FIDO2 re-authentication (ReupPodUnlock) resets unlockedAt.
func (v *Vault) TouchPod(podID string) {
	now := v.now().UTC()
	v.mu.Lock()
	if e, ok := v.unlocked[podID]; ok && entryExpired(e, now) {
		v.lockDueLocked(podID)
	}
	v.mu.Unlock()
}

// UpdatePodAutoLock updates the FIDO auth auto-lockout duration for an
// already-unlocked Pod, and for one whose unlock is under way.
func (v *Vault) UpdatePodAutoLock(podID string, autoLockSeconds int) {
	autoS := effectiveAutoLockS(autoLockSeconds)
	now := v.now().UTC()
	v.mu.Lock()
	if h, ok := v.held[podID]; ok {
		h.autoLockSeconds = autoS
	}
	if e, ok := v.unlocked[podID]; ok {
		if entryExpired(e, now) {
			v.lockDueLocked(podID) // a longer time must not bring it back
		} else {
			e.autoLockSeconds = autoS
		}
	}
	v.mu.Unlock()
}

// ReupPodUnlock resets an unlocked Pod's FIDO authentication auto-lockout
// timestamp after verified FIDO2 re-authentication and optionally extends the
// window to at least minDuration. It never unlocks a locked/expired Pod: in
// that case it returns (time.Time{}, model.ErrPodLocked).
func (v *Vault) ReupPodUnlock(pod model.Pod, minDuration time.Duration) (time.Time, error) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.unlocked[pod.ID]
	if !ok {
		return time.Time{}, model.ErrPodLocked
	}
	if entryExpired(e, now) {
		v.lockDueLocked(pod.ID)
		return time.Time{}, model.ErrPodLocked
	}
	e.unlockedAt = now
	autoS := effectiveAutoLockS(pod.AutoLockSeconds)
	if int(minDuration.Seconds()) > autoS {
		autoS = int(minDuration.Seconds())
	}
	if e.autoLockSeconds > autoS {
		autoS = e.autoLockSeconds
	}
	e.autoLockSeconds = autoS
	return now.Add(time.Duration(autoS) * time.Second), nil
}

// GetPodDEK returns a fresh copy of the Pod's 32-byte DEK if currently unlocked
// in RAM (without extending its FIDO auth auto-lockout window), or (nil, false)
// if locked/expired.
func (v *Vault) GetPodDEK(podID string) ([]byte, bool) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.unlocked[podID]
	if !ok {
		return nil, false
	}
	if entryExpired(e, now) {
		v.lockDueLocked(podID)
		return nil, false
	}
	cp := make([]byte, len(e.dek))
	copy(cp, e.dek)
	return cp, true
}

// PeekPodDEK returns a fresh copy of the Pod's 32-byte DEK if currently
// unlocked in RAM without mutating its FIDO auth auto-lockout window. Callers
// must ZeroBytes the returned DEK.
func (v *Vault) PeekPodDEK(podID string) ([]byte, bool) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.unlocked[podID]
	if !ok {
		return nil, false
	}
	if entryExpired(e, now) {
		v.lockDueLocked(podID)
		return nil, false
	}
	cp := make([]byte, len(e.dek))
	copy(cp, e.dek)
	return cp, true
}

// PodAutoLockSeconds returns the active FIDO authentication auto-lockout window
// (in seconds) for pod, honoring any active runtime +24h extension.
func (v *Vault) PodAutoLockSeconds(pod model.Pod) int {
	if !pod.Encrypted {
		return 0
	}
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.unlocked[pod.ID]; ok && !entryExpired(e, now) {
		return effectiveAutoLockS(e.autoLockSeconds)
	}
	return effectiveAutoLockS(pod.AutoLockSeconds)
}

// PodLockState reports whether pod is currently locked and, when unlocked,
// when its FIDO authentication auto-lockout window expires.
func (v *Vault) PodLockState(pod model.Pod) (bool, *time.Time) {
	if !pod.Encrypted {
		return false, nil
	}
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.unlocked[pod.ID]
	if !ok {
		return true, nil
	}
	if entryExpired(e, now) {
		v.lockDueLocked(pod.ID)
		return true, nil
	}
	autoS := effectiveAutoLockS(e.autoLockSeconds)
	until := e.unlockedAt.Add(time.Duration(autoS) * time.Second)
	return false, &until
}

// SweepExpired wipes any unlocked Pod keys and ephemeral step-up grants that
// have exceeded their TTL and returns the IDs of the Pods locked by that, now or
// before, whose lock is not finished yet (see OnLock).
func (v *Vault) SweepExpired() []string {
	now := v.now().UTC()
	v.mu.Lock()
	v.expireLocked()
	var lockedIDs []string
	if len(v.due) > 0 {
		lockedIDs = make([]string, 0, len(v.due))
		for podID := range v.due {
			lockedIDs = append(lockedIDs, podID)
		}
	}
	for id, ch := range v.challenges {
		if now.After(ch.ExpiresAt) {
			delete(v.challenges, id)
		}
	}
	for id, pr := range v.pendingRegs {
		if now.After(pr.ExpiresAt) {
			delete(v.pendingRegs, id)
		}
	}
	for id, sm := range v.slotMigrations {
		if now.After(sm.ExpiresAt) {
			delete(v.slotMigrations, id)
		}
	}
	for tok, gr := range v.stepUpTokens {
		if now.After(gr.ExpiresAt) {
			ZeroBytes(gr.VaultPriv)
			delete(v.stepUpTokens, tok)
		}
	}
	cutoff := now.Add(-rateWindow)
	for user, attempts := range v.failedAttempts {
		kept := attempts[:0]
		for _, t := range attempts {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(v.failedAttempts, user)
		} else {
			v.failedAttempts[user] = kept
		}
	}
	v.mu.Unlock()
	return lockedIDs
}

// OnLock has fn called for each Pod whose time is over or that LockPodAndFinish locks, to
// end what still runs in it, for several Pods at once. The Pod is not unlocked before fn is
// done: an unlock waits for it, or calls it if the auto-locker has not come to the Pod yet.
// If fn fails, the Pod stays locked until a later call, at the next unlock or sweep,
// succeeds. fn must not unlock a Pod.
func (v *Vault) OnLock(fn func(podID string) error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.onLock = fn
}

// LockedAtStart is for the start of the process, with all Pods: what an earlier process left
// running in an encrypted one is still to be ended, by the auto-locker or before its first
// unlock. A Pod that is unlocked already is left alone.
func (v *Vault) LockedAtStart(pods []model.Pod) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, p := range pods {
		if _, unlocked := v.unlocked[p.ID]; p.Encrypted && !unlocked {
			v.due[p.ID] = struct{}{}
		}
	}
}

// StartAutoLocker runs a background loop that locks expired unlocked Pods (see OnLock), at
// once for the first time.
func (v *Vault) StartAutoLocker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	v.lockExpired(ctx)
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				v.lockExpired(ctx)
			}
		}
	}()
}

// maxLockWork is how many Pods the auto-locker runs onLock for at once. Each can wait
// minutes for the container engine, and must not keep the others from being locked.
const maxLockWork = 8

// lockExpired begins to finish the lock of each Pod whose time is over, unless an earlier
// call still has it. It waits for none; the caller can.
func (v *Vault) lockExpired(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, podID := range v.SweepExpired() {
		v.mu.Lock()
		_, begun := v.locking[podID]
		v.locking[podID] = struct{}{}
		v.mu.Unlock()
		if begun {
			continue
		}
		wg.Go(func() {
			defer func() {
				v.mu.Lock()
				delete(v.locking, podID)
				v.mu.Unlock()
			}()
			select {
			case v.lockSlots <- struct{}{}:
				defer func() { <-v.lockSlots }()
			case <-ctx.Done():
				return
			}
			v.FinishDue(podID)
		})
	}
	return &wg
}

// FinishDue does what the auto-locker is about to do, for one who has just seen that the Pod
// is locked: the rest of its lock, if any is left. A Pod unlocked since is not touched.
func (v *Vault) FinishDue(podID string) {
	if v.tryHold(podID) != nil {
		return // an unlock or a lock has it, and finishes the lock first
	}
	defer v.release(podID)
	if err := v.finishLock(podID); err != nil {
		v.logFailure(podID, err)
	}
}

func entryExpired(e *unlockedPodEntry, now time.Time) bool {
	return now.Sub(e.unlockedAt) >= time.Duration(effectiveAutoLockS(e.autoLockSeconds))*time.Second
}

// --- Ephemeral Challenges, 2-Touch Registrations, Step-Up Grants & Rate Limit

func randomTokenHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// IssueWebAuthnChallenge stores a single-use 3-minute WebAuthn challenge ("preferred" default).
func (v *Vault) IssueWebAuthnChallenge(user, purpose, challengeB64, prfSaltB64, rpID string) (string, error) {
	return v.IssueWebAuthnChallengeWithUV(user, purpose, challengeB64, prfSaltB64, rpID, "preferred")
}

// enforceEphemeralCap prunes expired entries, enforces a per-user cap by
// evicting the oldest entry of that user, and enforces a global cap by evicting
// the oldest entry of the heaviest user so one user cannot lock out others.
func enforceEphemeralCap[T any](
	m map[string]T,
	user string,
	now time.Time,
	maxPerUser, maxGlobal int,
	meta func(T) (owner string, exp time.Time, seq uint64),
	onDelete func(T),
) {
	if maxPerUser > maxGlobal {
		maxPerUser = maxGlobal
	}
	for k, val := range m {
		_, exp, _ := meta(val)
		if now.After(exp) {
			if onDelete != nil {
				onDelete(val)
			}
			delete(m, k)
		}
	}
	for {
		count := 0
		var victimKey string
		var victimExp time.Time
		var victimSeq uint64
		for k, val := range m {
			owner, exp, seq := meta(val)
			if owner != user {
				continue
			}
			count++
			if victimKey == "" || exp.Before(victimExp) || (exp.Equal(victimExp) && seq < victimSeq) {
				victimKey = k
				victimExp = exp
				victimSeq = seq
			}
		}
		if count < maxPerUser || victimKey == "" {
			break
		}
		if onDelete != nil {
			onDelete(m[victimKey])
		}
		delete(m, victimKey)
	}
	for len(m) >= maxGlobal {
		counts := make(map[string]int)
		for _, val := range m {
			owner, _, _ := meta(val)
			counts[owner]++
		}
		var victimKey string
		var victimCount int
		var victimExp time.Time
		var victimSeq uint64
		for k, val := range m {
			owner, exp, seq := meta(val)
			c := counts[owner]
			if victimKey == "" || c > victimCount || (c == victimCount && (exp.Before(victimExp) || (exp.Equal(victimExp) && seq < victimSeq))) {
				victimKey = k
				victimCount = c
				victimExp = exp
				victimSeq = seq
			}
		}
		if victimKey == "" {
			break
		}
		if onDelete != nil {
			onDelete(m[victimKey])
		}
		delete(m, victimKey)
	}
}

func (v *Vault) challengeCapsLocked() (int, int) {
	perUser := v.chalPerUserCap
	if perUser <= 0 {
		perUser = maxChallengesPerUser
	}
	global := v.chalGlobalCap
	if global <= 0 {
		global = maxChallengesGlobal
	}
	return perUser, global
}

// IssueWebAuthnChallengeWithUV stores a single-use 3-minute WebAuthn challenge
// recording the requested userVerification policy.
func (v *Vault) IssueWebAuthnChallengeWithUV(user, purpose, challengeB64, prfSaltB64, rpID, userVerification string) (string, error) {
	id, err := randomTokenHex(16)
	if err != nil {
		return "", err
	}
	now := v.now().UTC()
	v.mu.Lock()
	perUser, global := v.challengeCapsLocked()
	enforceEphemeralCap(v.challenges, user, now, perUser, global, func(ch WebAuthnChallenge) (string, time.Time, uint64) {
		return ch.User, ch.ExpiresAt, ch.seq
	}, nil)
	v.nextSeq++
	v.challenges[id] = WebAuthnChallenge{
		ID:               id,
		User:             user,
		Purpose:          purpose,
		ChallengeB64:     challengeB64,
		PRFSaltB64:       prfSaltB64,
		RPID:             rpID,
		UserVerification: NormalizeUserVerification(userVerification),
		ExpiresAt:        now.Add(challengeTTL),
		seq:              v.nextSeq,
	}
	v.mu.Unlock()
	return id, nil
}

// ConsumeWebAuthnChallenge retrieves and deletes a single-use challenge.
func (v *Vault) ConsumeWebAuthnChallenge(id, user, purpose string) (WebAuthnChallenge, error) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	ch, ok := v.challenges[id]
	delete(v.challenges, id)
	if !ok {
		return WebAuthnChallenge{}, errors.New("webauthn: unknown or already-used challenge")
	}
	if now.After(ch.ExpiresAt) {
		return WebAuthnChallenge{}, errors.New("webauthn: challenge expired; try again")
	}
	if ch.User != user || ch.Purpose != purpose {
		return WebAuthnChallenge{}, errors.New("webauthn: challenge user/purpose mismatch")
	}
	return ch, nil
}

// IssuePendingRegistration stores a verified MakeCredential result awaiting a
// 2nd-touch assertion to derive its WebAuthn PRF key slot.
func (v *Vault) IssuePendingRegistration(user, prfSaltB64 string, cred model.WebAuthnCredential) (string, error) {
	id, err := randomTokenHex(16)
	if err != nil {
		return "", err
	}
	now := v.now().UTC()
	v.mu.Lock()
	enforceEphemeralCap(v.pendingRegs, user, now, maxPendingRegsPerUser, maxPendingRegsGlobal, func(pr PendingRegistration) (string, time.Time, uint64) {
		return pr.User, pr.ExpiresAt, pr.seq
	}, nil)
	v.nextSeq++
	v.pendingRegs[id] = PendingRegistration{
		ID:         id,
		User:       user,
		Credential: cred,
		PRFSaltB64: prfSaltB64,
		ExpiresAt:  now.Add(pendingRegTTL),
		seq:        v.nextSeq,
	}
	v.mu.Unlock()
	return id, nil
}

// ConsumePendingRegistration retrieves and deletes a pending 2-touch registration.
func (v *Vault) ConsumePendingRegistration(id, user string) (PendingRegistration, error) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	pr, ok := v.pendingRegs[id]
	delete(v.pendingRegs, id)
	if !ok || pr.User != user {
		return PendingRegistration{}, errors.New("webauthn: pending registration not found")
	}
	if now.After(pr.ExpiresAt) {
		return PendingRegistration{}, errors.New("webauthn: pending registration expired; try again")
	}
	return pr, nil
}

// IssuePendingSlotMigration stores a verified touch-only (`uv=0`) WebAuthn PRF
// output for 3 minutes so a one-time PIN assertion can re-wrap a legacy PIN slot.
func (v *Vault) IssuePendingSlotMigration(user, credDBID, credIDB64, touchPRFOutputB64 string) (string, error) {
	prfBytes, err := DecodeBase64Loose(touchPRFOutputB64)
	if err != nil || len(prfBytes) < 32 {
		return "", errors.New("webauthn: invalid touch-only PRF output")
	}
	ZeroBytes(prfBytes)

	id, err := randomTokenHex(16)
	if err != nil {
		return "", err
	}
	now := v.now().UTC()
	v.mu.Lock()
	enforceEphemeralCap(v.slotMigrations, user, now, maxSlotMigrationsPerUser, maxSlotMigrationsGlobal, func(sm PendingSlotMigration) (string, time.Time, uint64) {
		return sm.User, sm.ExpiresAt, sm.seq
	}, nil)
	v.nextSeq++
	v.slotMigrations[id] = PendingSlotMigration{
		ID:                id,
		User:              user,
		CredDBID:          credDBID,
		CredentialIDB64:   credIDB64,
		TouchPRFOutputB64: strings.TrimSpace(touchPRFOutputB64),
		ExpiresAt:         now.Add(pendingRegTTL),
		seq:               v.nextSeq,
	}
	v.mu.Unlock()
	return id, nil
}

// ConsumePendingSlotMigration retrieves and deletes a single-use slot migration record.
func (v *Vault) ConsumePendingSlotMigration(id, user, credIDB64 string) (PendingSlotMigration, error) {
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	sm, ok := v.slotMigrations[id]
	delete(v.slotMigrations, id)
	if !ok || sm.User != user || sm.CredentialIDB64 != credIDB64 {
		return PendingSlotMigration{}, errors.New("webauthn: pending PIN-to-touch migration not found")
	}
	if now.After(sm.ExpiresAt) {
		return PendingSlotMigration{}, errors.New("webauthn: pending PIN-to-touch migration expired; try again")
	}
	return sm, nil
}

// IssueStepUpToken stores a 5-minute step-up grant carrying a fresh copy of
// vaultPriv in RAM so the user can enroll a backup security key or remove an old key.
func (v *Vault) IssueStepUpToken(user string, vaultPriv []byte) (string, time.Time, error) {
	tok, err := randomTokenHex(24)
	if err != nil {
		return "", time.Time{}, err
	}
	var cp []byte
	if len(vaultPriv) > 0 {
		cp = make([]byte, len(vaultPriv))
		copy(cp, vaultPriv)
	}
	now := v.now().UTC()
	exp := now.Add(stepUpTTL)
	v.mu.Lock()
	enforceEphemeralCap(v.stepUpTokens, user, now, maxStepUpTokensPerUser, maxStepUpTokensGlobal, func(gr *stepUpGrant) (string, time.Time, uint64) {
		return gr.User, gr.ExpiresAt, gr.seq
	}, func(gr *stepUpGrant) {
		ZeroBytes(gr.VaultPriv)
	})
	v.nextSeq++
	v.stepUpTokens[tok] = &stepUpGrant{User: user, VaultPriv: cp, ExpiresAt: exp, seq: v.nextSeq}
	v.mu.Unlock()
	return tok, exp, nil
}

// StepUpVaultKey returns a fresh copy of the unwrapped Vault private key if tok
// is a valid unexpired step-up token for user.
func (v *Vault) StepUpVaultKey(user, tok string) ([]byte, bool) {
	tok = strings.TrimSpace(tok)
	if user == "" || tok == "" {
		return nil, false
	}
	now := v.now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	gr, ok := v.stepUpTokens[tok]
	if !ok {
		return nil, false
	}
	if now.After(gr.ExpiresAt) {
		ZeroBytes(gr.VaultPriv)
		delete(v.stepUpTokens, tok)
		return nil, false
	}
	if gr.User != user {
		return nil, false
	}
	if len(gr.VaultPriv) == 0 {
		return nil, true
	}
	cp := make([]byte, len(gr.VaultPriv))
	copy(cp, gr.VaultPriv)
	return cp, true
}

// ValidStepUpToken reports whether tok is a valid unexpired step-up token for user.
func (v *Vault) ValidStepUpToken(user, tok string) bool {
	priv, ok := v.StepUpVaultKey(user, tok)
	ZeroBytes(priv)
	return ok
}

// CheckRateLimit rejects requests if user has >= 8 failed attempts in the last minute.
func (v *Vault) CheckRateLimit(user string) error {
	now := v.now().UTC()
	cutoff := now.Add(-rateWindow)
	v.mu.Lock()
	defer v.mu.Unlock()
	kept := v.failedAttempts[user][:0]
	for _, t := range v.failedAttempts[user] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(v.failedAttempts, user)
		return nil
	}
	v.failedAttempts[user] = kept
	if len(kept) >= maxFailuresMin {
		return ErrRateLimited
	}
	return nil
}

// RecordFailure logs a failed unlock or factor verification attempt for rate limiting.
func (v *Vault) RecordFailure(user string) {
	now := v.now().UTC()
	cutoff := now.Add(-rateWindow)
	v.mu.Lock()
	kept := v.failedAttempts[user][:0]
	for _, t := range v.failedAttempts[user] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	v.failedAttempts[user] = append(kept, now)
	v.mu.Unlock()
}
