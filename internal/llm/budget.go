package llm

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// defaultBudgetReserveWaitTimeout bounds how long a concurrent call may wait
// (OUTSIDE any endpoint SFQ slot) for an in-flight call's speculative budget
// reservation to settle before failing closed with GrantBudgetExceededError.
const defaultBudgetReserveWaitTimeout = 30 * time.Second

// defaultBudgetReserveMaxHold bounds how long a single budgeted upstream call
// may hold a reservation (and SFQ slot) before its context is cancelled so a
// hung or endlessly trickling upstream stream can never pin a grantee's budget
// forever.
const defaultBudgetReserveMaxHold = 30 * time.Minute

// maxBudgetReserveWaiters caps concurrent parked waiters per (spender, model)
// grant so one grantee cannot accumulate unbounded waiting goroutines or
// thundering-herd SQLite queries on broadcast.
const maxBudgetReserveWaiters = 32

type budgetGrantKey struct {
	spenderUserID string
	modelRowID    string
}

type budgetGrantState struct {
	mu          sync.Mutex
	gen         uint64           // monotonic; bumped in broadcastLocked to eliminate lost wake-ups
	waiters     int              // active waiting Reserve() calls for this grant
	reserved    map[string]int64 // periodKey -> sum of in-flight reservations
	unpersisted map[string]int64 // periodKey -> settled tokens whose DB insert failed
	notifyCh    chan struct{}    // closed & replaced on every settle/cancel/grant change
}

func newBudgetGrantState() *budgetGrantState {
	return &budgetGrantState{
		reserved:    map[string]int64{},
		unpersisted: map[string]int64{},
		notifyCh:    make(chan struct{}),
	}
}

func (gs *budgetGrantState) broadcastLocked() {
	gs.gen++
	close(gs.notifyCh)
	gs.notifyCh = make(chan struct{})
}

func (gs *budgetGrantState) currentGen() uint64 {
	gs.mu.Lock()
	g := gs.gen
	gs.mu.Unlock()
	return g
}

type budgetReservation struct {
	key          budgetGrantKey
	ownerUserID  string
	modelLabel   string
	budgetPeriod string
	periodKey    string
	fromDay      string
	toDay        string
	resetAt      time.Time
	tokenLimit   int64
	estTokens    int64
	state        *budgetGrantState
	released     bool // guarded by state.mu; guarantees idempotent Cancel/Settle
}

// budgetRevalidateFunc re-checks live user, grant, model/endpoint enabled,
// base URL, and tool-support constraints on every reserve-wait wakeup.
// Returns (tokenLimit, budgetPeriod, stillBudgeted, err). Any non-nil err fails
// closed immediately without dispatching.
type budgetRevalidateFunc func(ctx context.Context) (int64, string, bool, error)

// budgetTracker enforces reserve-and-settle per-grant token budgets in Router.
//
// Invariants:
//   - Only granted models with token_limit > 0 are checked; an owner's own use
//     of their model is never limited.
//   - Reserve ALWAYS runs OUTSIDE endpoint SFQ slots so a grantee waiting for
//     budget headroom can never starve the model owner or other grantees.
//   - Admission allows at most one call to overshoot token_limit (bounded by
//     its estimated prompt + max_tokens): a concurrent call is admitted only
//     when reserved == 0 or used + reserved + estTokens <= limit. Otherwise it
//     waits up to waitTimeout (default 30 s), waking on settle/cancel or any
//     grant/budget/model change and re-verifying live access on every wakeup;
//     on timeout it refuses with GrantBudgetExceededError so the bot pauses.
//   - Settling a budgeted call writes the ledger row synchronously BEFORE
//     releasing its reservation, closing any async batching race window. If the
//     DB write fails, the spend is retained in-memory in unpersisted[periodKey].
//   - Lock order: budgetTracker.mu -> budgetGrantState.mu. Never acquires
//     Router.mu or Client.mu.
type budgetTracker struct {
	store       model.Store
	clock       func() time.Time
	onNotice    func(model.LLMBudgetNotice)
	onReleased  func(spenderUserID, modelRowID string)
	waitTimeout time.Duration
	maxCallHold time.Duration

	mu       sync.Mutex
	states   map[budgetGrantKey]*budgetGrantState
	closed   bool
	closedCh chan struct{}
}

func newBudgetTracker(st model.Store) *budgetTracker {
	return &budgetTracker{
		store:       st,
		clock:       func() time.Time { return time.Now().UTC() },
		waitTimeout: defaultBudgetReserveWaitTimeout,
		maxCallHold: defaultBudgetReserveMaxHold,
		states:      map[budgetGrantKey]*budgetGrantState{},
		closedCh:    make(chan struct{}),
	}
}

func (b *budgetTracker) setClock(fn func() time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if fn == nil {
		b.clock = func() time.Time { return time.Now().UTC() }
	} else {
		b.clock = fn
	}
	b.mu.Unlock()
}

func (b *budgetTracker) setWaitTimeout(d time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if d <= 0 {
		b.waitTimeout = defaultBudgetReserveWaitTimeout
	} else {
		b.waitTimeout = d
	}
	b.mu.Unlock()
}

func (b *budgetTracker) getWaitTimeout() time.Duration {
	if b == nil {
		return defaultBudgetReserveWaitTimeout
	}
	b.mu.Lock()
	d := b.waitTimeout
	b.mu.Unlock()
	if d <= 0 {
		return defaultBudgetReserveWaitTimeout
	}
	return d
}

func (b *budgetTracker) setMaxCallHold(d time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if d <= 0 {
		b.maxCallHold = defaultBudgetReserveMaxHold
	} else {
		b.maxCallHold = d
	}
	b.mu.Unlock()
}

func (b *budgetTracker) getMaxCallHold() time.Duration {
	if b == nil {
		return defaultBudgetReserveMaxHold
	}
	b.mu.Lock()
	d := b.maxCallHold
	b.mu.Unlock()
	if d <= 0 {
		return defaultBudgetReserveMaxHold
	}
	return d
}

func (b *budgetTracker) setNoticeHandler(fn func(model.LLMBudgetNotice)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onNotice = fn
	b.mu.Unlock()
}

func (b *budgetTracker) setReleaseHandler(fn func(spenderUserID, modelRowID string)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onReleased = fn
	b.mu.Unlock()
}

func (b *budgetTracker) releaseHandler() func(spenderUserID, modelRowID string) {
	b.mu.Lock()
	fn := b.onReleased
	b.mu.Unlock()
	return fn
}

func (b *budgetTracker) nowUTC() time.Time {
	b.mu.Lock()
	fn := b.clock
	b.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (b *budgetTracker) noticeHandler() func(model.LLMBudgetNotice) {
	b.mu.Lock()
	fn := b.onNotice
	b.mu.Unlock()
	return fn
}

func (b *budgetTracker) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.closedCh)
	}
	b.mu.Unlock()
}

// notifyGrant wakes any callers waiting on (spenderUserID, modelRowID).
func (b *budgetTracker) notifyGrant(spenderUserID, modelRowID string) {
	if b == nil {
		return
	}
	key := budgetGrantKey{
		spenderUserID: strings.TrimSpace(spenderUserID),
		modelRowID:    strings.TrimSpace(modelRowID),
	}
	b.mu.Lock()
	gs := b.states[key]
	b.mu.Unlock()
	if gs != nil {
		gs.mu.Lock()
		gs.broadcastLocked()
		gs.mu.Unlock()
	}
}

// notifyModel wakes any callers waiting on modelRowID across all grantees.
func (b *budgetTracker) notifyModel(modelRowID string) {
	if b == nil {
		return
	}
	mid := strings.TrimSpace(modelRowID)
	b.mu.Lock()
	var list []*budgetGrantState
	for k, gs := range b.states {
		if mid == "" || k.modelRowID == mid {
			list = append(list, gs)
		}
	}
	b.mu.Unlock()
	for _, gs := range list {
		gs.mu.Lock()
		gs.broadcastLocked()
		gs.mu.Unlock()
	}
}

func (b *budgetTracker) stateFor(key budgetGrantKey) *budgetGrantState {
	b.mu.Lock()
	defer b.mu.Unlock()
	gs, ok := b.states[key]
	if !ok {
		gs = newBudgetGrantState()
		b.states[key] = gs
	}
	return gs
}

func satAddInt64(a, b int64) int64 {
	const maxInt64 = int64(^uint64(0) >> 1)
	if b > 0 && a > maxInt64-b {
		return maxInt64
	}
	return a + b
}

func budgetExceededError(botID, modelRowID, modelLabel, period string, limit, used int64, resetAt time.Time) *model.GrantBudgetExceededError {
	return &model.GrantBudgetExceededError{
		BotID:        strings.TrimSpace(botID),
		ModelRowID:   strings.TrimSpace(modelRowID),
		ModelLabel:   strings.TrimSpace(modelLabel),
		BudgetPeriod: period,
		TokenLimit:   limit,
		TokensUsed:   used,
		ResetAt:      resetAt.UTC(),
		PauseReason:  model.BudgetPauseReasonExhausted,
		Reason: fmt.Sprintf("%s / %s tokens used this %s; resets %s UTC",
			model.FormatTokenInt(used), model.FormatTokenInt(limit), period, resetAt.UTC().Format("2006-01-02 15:04")),
	}
}

func budgetInFlightExceededError(botID, modelRowID, modelLabel, period string, limit, used, reserveNeeded int64, resetAt time.Time) *model.GrantBudgetExceededError {
	return &model.GrantBudgetExceededError{
		BotID:         strings.TrimSpace(botID),
		ModelRowID:    strings.TrimSpace(modelRowID),
		ModelLabel:    strings.TrimSpace(modelLabel),
		BudgetPeriod:  period,
		TokenLimit:    limit,
		TokensUsed:    used,
		ResetAt:       resetAt.UTC(),
		PauseReason:   model.BudgetPauseReasonInFlight,
		ReserveNeeded: reserveNeeded,
		Reason: fmt.Sprintf("in-flight calls are holding remaining budget headroom — %s / %s tokens settled this %s; resets %s UTC",
			model.FormatTokenInt(used), model.FormatTokenInt(limit), period, resetAt.UTC().Format("2006-01-02 15:04")),
	}
}

func minCallReserveTokens(target *model.LLMTarget) int64 {
	maxTok := 0
	if target != nil && target.MaxTokens > 0 {
		maxTok = target.MaxTokens
	}
	if maxTok <= 0 {
		maxTok = config.DefaultLLMMaxTokens
	}
	return int64(maxTok)
}

func estimateCallReserveTokens(req model.ChatRequest, target *model.LLMTarget) int64 {
	estPrompt := int64(EstimateRequestPromptTokens(req))
	if estPrompt < 0 {
		estPrompt = 0
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 && target != nil && target.MaxTokens > 0 {
		maxTok = target.MaxTokens
	}
	if maxTok <= 0 {
		maxTok = config.DefaultLLMMaxTokens
	}
	total := satAddInt64(estPrompt, int64(maxTok))
	if total < 1 {
		total = 1
	}
	return total
}

// Check performs a read-only check of settled spend against the grant budget
// (used during ResolveBotModel). It does not fail early on speculative
// in-flight reservations; Reserve handles concurrent serialization before
// SFQ queueing.
func (b *budgetTracker) Check(ctx context.Context, spenderUserID, botID string, target *model.LLMTarget) error {
	if b == nil || b.store == nil || target == nil {
		return nil
	}
	if !target.Granted || target.GrantTokenLimit <= 0 {
		return nil
	}
	spender := strings.TrimSpace(spenderUserID)
	modelID := strings.TrimSpace(target.ModelRowID)
	if spender == "" || modelID == "" || spender == strings.TrimSpace(target.OwnerUserID) {
		return nil
	}
	periodKey, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(target.GrantBudgetPeriod, b.nowUTC())
	if !ok {
		return nil
	}
	dbUsed, err := b.store.QueryGrantPeriodSpend(ctx, spender, modelID, fromDay, toDay)
	if err != nil {
		log.Printf("llm budget: check query failed for spender=%s model=%s: %v", spender, modelID, err)
		return nil
	}
	gs := b.stateFor(budgetGrantKey{spenderUserID: spender, modelRowID: modelID})
	gs.mu.Lock()
	used := satAddInt64(dbUsed, gs.unpersisted[periodKey])
	gs.mu.Unlock()

	if used >= target.GrantTokenLimit {
		b.maybeEmitNotice(ctx, target.OwnerUserID, spender, modelID, target.EffectiveName(), target.GrantBudgetPeriod, periodKey, resetAt, used, target.GrantTokenLimit)
		return budgetExceededError(botID, modelID, target.EffectiveName(), target.GrantBudgetPeriod, target.GrantTokenLimit, used, resetAt)
	}
	return nil
}

// CheckHeadroom checks BOTH settled spend AND in-flight reservations against
// the grant budget (used by the actor's pause-resume sweeper so a bot paused
// because in-flight calls held remaining headroom does not flap awake and time
// out repeatedly while those calls are still streaming).
//
// When minNeeded > 0 (remembered from the paused bot's last refused Reserve),
// headroom must fit used + reserved + max(minCallReserveTokens(target), minNeeded).
// When requireZeroReserved is true (e.g., an in_flight pause after a daemon
// restart whose exact minNeeded is unknown), any non-zero in-flight reserve
// keeps the bot paused until in-flight calls settle.
func (b *budgetTracker) CheckHeadroom(ctx context.Context, spenderUserID, botID string, target *model.LLMTarget, minNeeded int64, requireZeroReserved bool) error {
	if b == nil || b.store == nil || target == nil {
		return nil
	}
	if !target.Granted || target.GrantTokenLimit <= 0 {
		return nil
	}
	spender := strings.TrimSpace(spenderUserID)
	modelID := strings.TrimSpace(target.ModelRowID)
	if spender == "" || modelID == "" || spender == strings.TrimSpace(target.OwnerUserID) {
		return nil
	}
	periodKey, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(target.GrantBudgetPeriod, b.nowUTC())
	if !ok {
		return nil
	}
	dbUsed, err := b.store.QueryGrantPeriodSpend(ctx, spender, modelID, fromDay, toDay)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return cerr
		}
		log.Printf("llm budget: headroom query failed for spender=%s model=%s: %v", spender, modelID, err)
		return nil
	}
	gs := b.stateFor(budgetGrantKey{spenderUserID: spender, modelRowID: modelID})
	gs.mu.Lock()
	used := satAddInt64(dbUsed, gs.unpersisted[periodKey])
	reserved := gs.reserved[periodKey]
	gs.mu.Unlock()

	if used >= target.GrantTokenLimit {
		b.maybeEmitNotice(ctx, target.OwnerUserID, spender, modelID, target.EffectiveName(), target.GrantBudgetPeriod, periodKey, resetAt, used, target.GrantTokenLimit)
		return budgetExceededError(botID, modelID, target.EffectiveName(), target.GrantBudgetPeriod, target.GrantTokenLimit, used, resetAt)
	}
	if reserved > 0 {
		need := minCallReserveTokens(target)
		if minNeeded > need {
			need = minNeeded
		}
		if requireZeroReserved ||
			satAddInt64(used, reserved) >= target.GrantTokenLimit ||
			satAddInt64(satAddInt64(used, reserved), need) > target.GrantTokenLimit {
			return budgetInFlightExceededError(botID, modelID, target.EffectiveName(), target.GrantBudgetPeriod, target.GrantTokenLimit, used, need, resetAt)
		}
	}
	return nil
}

// Reserve atomically checks and reserves estimated spend for a granted model
// call BEFORE entering any endpoint SFQ queue. When another call is in flight
// and admitting this call could cause multi-call overshoot (reserved > 0 and
// used + reserved + estTokens > limit), Reserve waits outside the SFQ slot for
// up to waitTimeout (with at most maxBudgetReserveWaiters parked per grant),
// re-verifying live access via revalidate on every wakeup and checking a
// monotonic generation counter to prevent lost wake-ups. All SQLite queries
// execute outside gs.mu.
func (b *budgetTracker) Reserve(
	ctx context.Context,
	spenderUserID string,
	target *model.LLMTarget,
	limit int64,
	period string,
	req model.ChatRequest,
	initialGen uint64,
	revalidate budgetRevalidateFunc,
) (*budgetReservation, error) {
	if b == nil || b.store == nil || target == nil || !target.Granted || limit <= 0 {
		return nil, nil
	}
	spender := strings.TrimSpace(spenderUserID)
	modelID := strings.TrimSpace(target.ModelRowID)
	ownerID := strings.TrimSpace(target.OwnerUserID)
	if spender == "" || modelID == "" || spender == ownerID {
		return nil, nil
	}
	key := budgetGrantKey{spenderUserID: spender, modelRowID: modelID}
	gs := b.stateFor(key)
	estTokens := estimateCallReserveTokens(req, target)

	seenGen := initialGen
	waitDeadline := time.Now().Add(b.getWaitTimeout())
	var waitTimer *time.Timer
	countedAsWaiter := false
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
		if countedAsWaiter {
			gs.mu.Lock()
			if gs.waiters > 0 {
				gs.waiters--
			}
			gs.mu.Unlock()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := b.nowUTC()
		periodKey, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(period, now)
		if !ok {
			return nil, nil
		}

		// Execute SQLite spend query outside gs.mu to avoid holding the grant
		// mutex across SQLite I/O or contention.
		dbUsed, err := b.store.QueryGrantPeriodSpend(ctx, spender, modelID, fromDay, toDay)
		if err != nil {
			if cerr := contextErr(ctx, err); cerr != nil {
				return nil, cerr
			}
			log.Printf("llm budget: reserve spend query failed for spender=%s model=%s: %v", spender, modelID, err)
			return nil, fmt.Errorf("llm budget: check grant spend: %w", err)
		}

		gs.mu.Lock()
		for k, v := range gs.reserved {
			if k != periodKey && v == 0 {
				delete(gs.reserved, k)
			}
		}
		for k := range gs.unpersisted {
			if k != periodKey {
				delete(gs.unpersisted, k)
			}
		}

		used := satAddInt64(dbUsed, gs.unpersisted[periodKey])
		reserved := gs.reserved[periodKey]

		// If a broadcast (settle, cancel, or grant/budget mutation) happened
		// since seenGen was sampled before our grant read / spend query, loop
		// immediately to revalidate instead of acting on stale state or
		// sleeping past a lost wake-up.
		if gs.gen != seenGen {
			gs.mu.Unlock()
			if !time.Now().Before(waitDeadline) {
				return nil, budgetInFlightExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, estTokens, resetAt)
			}
			seenGen = gs.currentGen()
			if revalidate != nil {
				freshLimit, freshPeriod, stillBudgeted, verr := revalidate(ctx)
				if verr != nil {
					return nil, verr
				}
				if !stillBudgeted {
					return nil, nil
				}
				limit = freshLimit
				period = freshPeriod
			}
			continue
		}

		if used >= limit {
			gs.mu.Unlock()
			b.maybeEmitNotice(ctx, ownerID, spender, modelID, target.EffectiveName(), period, periodKey, resetAt, used, limit)
			return nil, budgetExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, resetAt)
		}

		// Bound overshoot to at most one in-flight call: admit immediately when
		// no other call is reserved (reserved == 0, allowing 1-call overshoot
		// bounded by estPrompt + max_tokens), or when adding this call's full
		// reservation still fits within limit (zero overshoot).
		if reserved == 0 || satAddInt64(satAddInt64(used, reserved), estTokens) <= limit {
			gs.reserved[periodKey] = satAddInt64(reserved, estTokens)
			gs.mu.Unlock()
			return &budgetReservation{
				key:          key,
				ownerUserID:  ownerID,
				modelLabel:   target.EffectiveName(),
				budgetPeriod: period,
				periodKey:    periodKey,
				fromDay:      fromDay,
				toDay:        toDay,
				resetAt:      resetAt,
				tokenLimit:   limit,
				estTokens:    estTokens,
				state:        gs,
			}, nil
		}

		// Enforce per-(spender, model) waiter cap before parking.
		if !countedAsWaiter {
			if gs.waiters >= maxBudgetReserveWaiters {
				gs.mu.Unlock()
				return nil, budgetInFlightExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, estTokens, resetAt)
			}
			gs.waiters++
			countedAsWaiter = true
		}

		rem := time.Until(waitDeadline)
		if rem <= 0 {
			gs.mu.Unlock()
			return nil, budgetInFlightExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, estTokens, resetAt)
		}

		waitCh := gs.notifyCh
		gs.mu.Unlock()

		if waitTimer == nil {
			waitTimer = time.NewTimer(rem)
		}

		select {
		case <-waitCh:
			seenGen = gs.currentGen()
			if revalidate != nil {
				freshLimit, freshPeriod, stillBudgeted, verr := revalidate(ctx)
				if verr != nil {
					return nil, verr
				}
				if !stillBudgeted {
					return nil, nil
				}
				limit = freshLimit
				period = freshPeriod
			}
		case <-waitTimer.C:
			return nil, budgetInFlightExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, estTokens, resetAt)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.closedCh:
			return nil, context.Canceled
		}
	}
}

// Cancel releases a reservation when a call is dropped or fails before reaching
// the upstream endpoint (no usage row is recorded). Safe to call multiple times.
func (b *budgetTracker) Cancel(res *budgetReservation) {
	if b == nil || res == nil || res.state == nil {
		return
	}
	gs := res.state
	gs.mu.Lock()
	if res.released {
		gs.mu.Unlock()
		return
	}
	res.released = true
	if cur := gs.reserved[res.periodKey]; cur > res.estTokens {
		gs.reserved[res.periodKey] = cur - res.estTokens
	} else {
		delete(gs.reserved, res.periodKey)
	}
	gs.broadcastLocked()
	gs.mu.Unlock()
	if fn := b.releaseHandler(); fn != nil {
		fn(res.key.spenderUserID, res.key.modelRowID)
	}
}

// Settle synchronously persists the completed call's usage row BEFORE releasing
// its reservation, then evaluates owner threshold notices (80% and 100%).
// Safe to call at most once per reservation.
func (b *budgetTracker) Settle(res *budgetReservation, ev model.LLMUsageEvent) {
	if b == nil || res == nil || res.state == nil {
		return
	}
	// Persist synchronously outside gs.mu so the reservation stays active until
	// SQLite commits (zero race window between settle and next Reserve).
	writeCtx, cancel := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
	defer cancel()
	writeErr := b.store.InsertLLMUsageBatch(writeCtx, []model.LLMUsageEvent{ev})
	if writeErr != nil {
		log.Printf("llm budget: sync ledger write failed for spender=%s model=%s: %v",
			ev.SpenderUserID, ev.LLMModelID, writeErr)
	}

	// Evaluate notices against the UTC period where ev actually landed so a
	// call reserved just before midnight UTC and settled after midnight UTC
	// checks the new period's totals immediately.
	evTime := ev.CreatedAt.UTC()
	if evTime.IsZero() {
		evTime = b.nowUTC()
	}
	noticePeriodKey, noticeFrom, noticeTo, noticeResetAt, ok := model.BudgetPeriodWindow(res.budgetPeriod, evTime)
	if !ok {
		noticePeriodKey = res.periodKey
		noticeFrom = res.fromDay
		noticeTo = res.toDay
		noticeResetAt = res.resetAt
	}

	actualTokens := satAddInt64(ev.PromptTokens, ev.CompletionTokens)
	gs := res.state
	gs.mu.Lock()
	if !res.released {
		res.released = true
		if cur := gs.reserved[res.periodKey]; cur > res.estTokens {
			gs.reserved[res.periodKey] = cur - res.estTokens
		} else {
			delete(gs.reserved, res.periodKey)
		}
	}
	if writeErr != nil {
		gs.unpersisted[noticePeriodKey] = satAddInt64(gs.unpersisted[noticePeriodKey], actualTokens)
	}
	unpersisted := gs.unpersisted[noticePeriodKey]
	gs.broadcastLocked()
	gs.mu.Unlock()

	if fn := b.releaseHandler(); fn != nil {
		fn(res.key.spenderUserID, res.key.modelRowID)
	}

	// Evaluate owner threshold notices (80% and 100%) using settled spend.
	dbUsed, err := b.store.QueryGrantPeriodSpend(writeCtx, res.key.spenderUserID, res.key.modelRowID, noticeFrom, noticeTo)
	if err != nil {
		return
	}
	totalUsed := satAddInt64(dbUsed, unpersisted)
	b.maybeEmitNotice(writeCtx, res.ownerUserID, res.key.spenderUserID, res.key.modelRowID, res.modelLabel, res.budgetPeriod, noticePeriodKey, noticeResetAt, totalUsed, res.tokenLimit)
}

func (b *budgetTracker) maybeEmitNotice(ctx context.Context, ownerID, spenderID, modelID, modelLabel, period, periodKey string, resetAt time.Time, used, limit int64) {
	if b == nil || b.store == nil || limit <= 0 || ownerID == "" || spenderID == "" || ownerID == spenderID {
		return
	}
	now := b.nowUTC()
	var threshold string
	if model.ReachedBudgetThresholdPct(used, limit, 100) {
		threshold = model.BudgetNoticeThresholdLimit
	} else if model.ReachedBudgetThresholdPct(used, limit, 80) {
		threshold = model.BudgetNoticeThresholdWarn80
	} else {
		return
	}

	nctx, cancel := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
	defer cancel()

	inserted, err := b.store.RecordBudgetNoticeOnce(nctx, ownerID, spenderID, modelID, periodKey, threshold, used, limit, now)
	if err != nil {
		log.Printf("llm budget: record notice failed: %v", err)
		return
	}
	// If a single call jumped straight from <80% to >=100%, mark warn80 as
	// recorded silently so the owner receives one clear limit notice instead
	// of two stacked alerts.
	if threshold == model.BudgetNoticeThresholdLimit {
		_, _ = b.store.RecordBudgetNoticeOnce(nctx, ownerID, spenderID, modelID, periodKey, model.BudgetNoticeThresholdWarn80, used, limit, now)
	}
	if !inserted {
		return
	}
	fn := b.noticeHandler()
	if fn == nil {
		return
	}
	notice := model.LLMBudgetNotice{
		OwnerUserID:   ownerID,
		GranteeUserID: spenderID,
		LLMModelID:    modelID,
		ModelLabel:    strings.TrimSpace(modelLabel),
		PeriodKey:     periodKey,
		BudgetPeriod:  period,
		Threshold:     threshold,
		TokensUsed:    used,
		TokenLimit:    limit,
		ResetAt:       resetAt.UTC(),
		SentAt:        now,
	}
	if u, uerr := b.store.GetUser(nctx, spenderID); uerr == nil {
		notice.GranteeUsername = u.Username
		notice.GranteeDisplayName = u.DisplayName
	}
	if notice.ModelLabel == "" {
		if m, merr := b.store.GetLLMModel(nctx, modelID); merr == nil {
			notice.ModelLabel = modelDisplayLabel(m)
		}
	}
	fn(notice)
}
