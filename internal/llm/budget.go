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

type budgetGrantKey struct {
	spenderUserID string
	modelRowID    string
}

type budgetGrantState struct {
	mu          sync.Mutex
	reserved    map[string]int64 // periodKey -> sum of in-flight reservations
	unpersisted map[string]int64 // periodKey -> settled tokens whose DB insert failed
	notifyCh    chan struct{}    // closed & replaced on every settle/cancel
}

func newBudgetGrantState() *budgetGrantState {
	return &budgetGrantState{
		reserved:    map[string]int64{},
		unpersisted: map[string]int64{},
		notifyCh:    make(chan struct{}),
	}
}

func (gs *budgetGrantState) broadcastLocked() {
	close(gs.notifyCh)
	gs.notifyCh = make(chan struct{})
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
}

// budgetTracker enforces reserve-and-settle per-grant token budgets in Router.
//
// Invariants:
//   - Only granted models with token_limit > 0 are checked; an owner's own use
//     of their model is never limited.
//   - At most one call may overshoot a grant's limit, bounded by that call's
//     estimated prompt + max_tokens. When used < limit but used + reserved >=
//     limit, concurrent callers wait for in-flight reservations to settle rather
//     than multiplying overshoot or falsely pausing a bot on speculative
//     max_tokens reservations.
//   - Settling a budgeted call writes the ledger row synchronously BEFORE
//     releasing its reservation, closing any async batching race window. If the
//     DB write fails, the spend is retained in-memory in unpersisted[periodKey].
//   - Lock order: budgetTracker.mu -> budgetGrantState.mu. Never acquires
//     Router.mu or Client.mu.
type budgetTracker struct {
	store    model.Store
	clock    func() time.Time
	onNotice func(model.LLMBudgetNotice)

	mu       sync.Mutex
	states   map[budgetGrantKey]*budgetGrantState
	closed   bool
	closedCh chan struct{}
}

func newBudgetTracker(st model.Store) *budgetTracker {
	return &budgetTracker{
		store:    st,
		clock:    func() time.Time { return time.Now().UTC() },
		states:   map[budgetGrantKey]*budgetGrantState{},
		closedCh: make(chan struct{}),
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

func (b *budgetTracker) setNoticeHandler(fn func(model.LLMBudgetNotice)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onNotice = fn
	b.mu.Unlock()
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
		Reason: fmt.Sprintf("%d / %d tokens used this %s (resets %s UTC)",
			used, limit, period, resetAt.UTC().Format("2006-01-02 15:04")),
	}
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
// in-flight reservations; Reserve handles concurrent serialization right before
// dispatch.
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
		// Fail open on transient read errors rather than bricking turns; Reserve
		// will re-check right before dispatch.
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

// Reserve atomically checks and reserves estimated spend for a granted model
// call immediately before dispatch. Returns (nil, nil) when the call is not
// subject to a grant budget.
func (b *budgetTracker) Reserve(ctx context.Context, spenderUserID string, target *model.LLMTarget, limit int64, period string, req model.ChatRequest) (*budgetReservation, error) {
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

	for {
		now := b.nowUTC()
		periodKey, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(period, now)
		if !ok {
			return nil, nil
		}

		gs.mu.Lock()
		// Prune stale period entries so the small maps stay bounded to current period.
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

		dbUsed, err := b.store.QueryGrantPeriodSpend(ctx, spender, modelID, fromDay, toDay)
		if err != nil {
			gs.mu.Unlock()
			log.Printf("llm budget: reserve spend query failed for spender=%s model=%s: %v", spender, modelID, err)
			return nil, fmt.Errorf("llm budget: check grant spend: %w", err)
		}
		used := satAddInt64(dbUsed, gs.unpersisted[periodKey])
		reserved := gs.reserved[periodKey]

		if used >= limit {
			gs.mu.Unlock()
			b.maybeEmitNotice(ctx, ownerID, spender, modelID, target.EffectiveName(), period, periodKey, resetAt, used, limit)
			return nil, budgetExceededError(req.BotID, modelID, target.EffectiveName(), period, limit, used, resetAt)
		}

		if satAddInt64(used, reserved) < limit {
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

		// used < limit, but in-flight reservations cover the remaining headroom.
		// Wait until an in-flight call settles (or cancels) so we neither multiply
		// overshoot nor falsely pause on a speculative max_tokens reservation.
		waitCh := gs.notifyCh
		gs.mu.Unlock()

		select {
		case <-waitCh:
			// Re-evaluate live grant budget & settled spend on wakeup (budget
			// may have been raised/removed or the period may have rolled over).
			if acc, aerr := b.store.GetAccessibleLLMModel(ctx, spender, modelID); aerr == nil && acc != nil {
				limit = acc.TokenLimit
				period = acc.BudgetPeriod
				if !acc.Granted || limit <= 0 {
					return nil, nil
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.closedCh:
			return nil, context.Canceled
		}
	}
}

// Cancel releases a reservation when a call fails before reaching the upstream
// endpoint (no usage row is recorded).
func (b *budgetTracker) Cancel(res *budgetReservation) {
	if b == nil || res == nil || res.state == nil {
		return
	}
	gs := res.state
	gs.mu.Lock()
	if cur := gs.reserved[res.periodKey]; cur > res.estTokens {
		gs.reserved[res.periodKey] = cur - res.estTokens
	} else {
		delete(gs.reserved, res.periodKey)
	}
	gs.broadcastLocked()
	gs.mu.Unlock()
}

// Settle synchronously persists the completed call's usage row BEFORE releasing
// its reservation, then evaluates owner threshold notices (80% and 100%).
func (b *budgetTracker) Settle(res *budgetReservation, ev model.LLMUsageEvent) {
	if b == nil || res == nil || res.state == nil {
		return
	}
	// Persist synchronously outside gs.mu so the reservation stays active until
	// SQLite commits (zero race window between settle and next Reserve).
	writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	writeErr := b.store.InsertLLMUsageBatch(writeCtx, []model.LLMUsageEvent{ev})
	if writeErr != nil {
		log.Printf("llm budget: sync ledger write failed for spender=%s model=%s: %v",
			ev.SpenderUserID, ev.LLMModelID, writeErr)
	}

	actualTokens := satAddInt64(ev.PromptTokens, ev.CompletionTokens)
	gs := res.state
	gs.mu.Lock()
	if cur := gs.reserved[res.periodKey]; cur > res.estTokens {
		gs.reserved[res.periodKey] = cur - res.estTokens
	} else {
		delete(gs.reserved, res.periodKey)
	}
	if writeErr != nil {
		gs.unpersisted[res.periodKey] = satAddInt64(gs.unpersisted[res.periodKey], actualTokens)
	}
	unpersisted := gs.unpersisted[res.periodKey]
	gs.broadcastLocked()
	gs.mu.Unlock()

	// Evaluate owner threshold notices (80% and 100%) using settled spend.
	dbUsed, err := b.store.QueryGrantPeriodSpend(writeCtx, res.key.spenderUserID, res.key.modelRowID, res.fromDay, res.toDay)
	if err != nil {
		return
	}
	totalUsed := satAddInt64(dbUsed, unpersisted)
	b.maybeEmitNotice(writeCtx, res.ownerUserID, res.key.spenderUserID, res.key.modelRowID, res.modelLabel, res.budgetPeriod, res.periodKey, res.resetAt, totalUsed, res.tokenLimit)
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

	nctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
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
