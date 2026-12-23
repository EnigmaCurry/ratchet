package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

const (
	defaultRouterPoolIdleTTL      = 10 * time.Minute
	defaultRouterPoolReapInterval = 1 * time.Minute
	// routerCloseDrainTimeout bounds how long Router.Close waits for active
	// runAndRelease goroutines to finish their afterDispatch usage callbacks
	// before closing the async usage writer (preventing shutdown loss on
	// cancelled calls without deadlocking if an upstream call hangs forever).
	routerCloseDrainTimeout = 3 * time.Second
)

// Router resolves per-user / per-bot LLM endpoints and models and dispatches
// completions through per-endpoint Priority + SFQ scheduler pools.
// Accounts without a working default model fail closed (no env fallback).
//
// Lock order: Router.mu -> Client.mu -> activeCallTracker.mu.
type Router struct {
	store  model.Store
	sealer *secrets.Sealer
	cfg    config.Config
	usage  *usageWriter
	budget *budgetTracker

	mu            sync.Mutex
	closed        bool
	pools         map[string]*endpointPool
	idleTTL       time.Duration
	drainTimeout  time.Duration
	stopCh        chan struct{}
	active        activeCallTracker
	budgetChecker func(ctx context.Context, ownerUserID string, target *model.LLMTarget) error
}

// SetBudgetChecker installs an optional budget-enforcement hook (used by grant
// budgets and tests). When it returns an error wrapping
// model.ErrGrantBudgetExceeded, task model resolution and dispatch fail closed
// immediately without falling back to the parent bot's model.
func (r *Router) SetBudgetChecker(fn func(ctx context.Context, ownerUserID string, target *model.LLMTarget) error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.budgetChecker = fn
	r.mu.Unlock()
}

// SetBudgetNoticeHandler installs a callback invoked once per period per
// threshold (80% and 100%) when a grantee's spend crosses a shared model's
// budget threshold. The notice never contains bot or Pod identifiers.
func (r *Router) SetBudgetNoticeHandler(fn func(model.LLMBudgetNotice)) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.setNoticeHandler(fn)
}

// SetBudgetReleasedHandler installs a non-blocking callback invoked whenever
// an in-flight grant budget reservation is settled or cancelled so budget-
// paused bots can be re-checked immediately without waiting for the 15 s sweep.
func (r *Router) SetBudgetReleasedHandler(fn func(spenderUserID, modelRowID string)) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.setReleaseHandler(fn)
}

// SetClock overrides the UTC clock used by budget enforcement and usage ledger
// timestamps (intended for deterministic tests).
func (r *Router) SetClock(fn func() time.Time) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.setClock(fn)
}

// SetBudgetWaitTimeout overrides the bounded reserve-wait timeout (intended for
// deterministic tests; defaults to 30 s).
func (r *Router) SetBudgetWaitTimeout(d time.Duration) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.setWaitTimeout(d)
}

// SetBudgetMaxCallDuration overrides the upper bound on how long a single
// budgeted upstream call may hold a reservation (intended for deterministic
// tests; defaults to 30 m).
func (r *Router) SetBudgetMaxCallDuration(d time.Duration) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.setMaxCallHold(d)
}

// CheckBudgetHeadroom checks BOTH settled spend and in-flight reservations
// against target's grant budget (used by the actor pause-resume sweeper so
// wait-timeout pauses do not flap while other calls still hold headroom).
func (r *Router) CheckBudgetHeadroom(ctx context.Context, spenderUserID, botID string, target *model.LLMTarget, minNeeded int64, requireZeroReserved bool) error {
	if r == nil || target == nil {
		return nil
	}
	r.mu.Lock()
	fn := r.budgetChecker
	r.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, spenderUserID, target); err != nil {
			return err
		}
	}
	if r.budget != nil {
		return r.budget.CheckHeadroom(ctx, spenderUserID, botID, target, minNeeded, requireZeroReserved)
	}
	return nil
}

// NotifyGrantChanged wakes any callers waiting on a budget reservation for
// (spenderUserID, modelRowID) so raises, removals, or revocations take effect
// immediately without waiting for in-flight calls to finish.
func (r *Router) NotifyGrantChanged(spenderUserID, modelRowID string) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.notifyGrant(spenderUserID, modelRowID)
}

// NotifyModelGrantsChanged wakes all callers waiting on budget reservations
// for modelRowID (or all models if modelRowID is empty).
func (r *Router) NotifyModelGrantsChanged(modelRowID string) {
	if r == nil || r.budget == nil {
		return
	}
	r.budget.notifyModel(modelRowID)
}

func (r *Router) checkBudget(ctx context.Context, ownerUserID, botID string, target *model.LLMTarget) error {
	if r == nil || target == nil {
		return nil
	}
	r.mu.Lock()
	fn := r.budgetChecker
	r.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, ownerUserID, target); err != nil {
			return err
		}
	}
	if r.budget != nil {
		return r.budget.Check(ctx, ownerUserID, botID, target)
	}
	return nil
}

type endpointPool struct {
	client     *Client
	configHash string
	lastUsed   time.Time
	inFlight   int
}

// NewRouter constructs an llm.Router backed by st and sealer.
func NewRouter(st model.Store, sealer *secrets.Sealer, cfg config.Config) *Router {
	r := &Router{
		store:        st,
		sealer:       sealer,
		cfg:          cfg,
		usage:        newUsageWriter(st),
		budget:       newBudgetTracker(st),
		pools:        map[string]*endpointPool{},
		idleTTL:      defaultRouterPoolIdleTTL,
		drainTimeout: routerCloseDrainTimeout,
		stopCh:       make(chan struct{}),
	}
	go r.reapIdlePoolsLoop(defaultRouterPoolReapInterval)
	return r
}

// FlushUsage waits until all currently queued usage ledger rows have been
// written to the store (primarily for deterministic tests and clean shutdown).
func (r *Router) FlushUsage(ctx context.Context) error {
	if r == nil || r.usage == nil {
		return nil
	}
	return r.usage.Flush(ctx)
}

func (r *Router) reapIdlePoolsLoop(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case now := <-t.C:
			r.evictIdlePools(now)
		}
	}
}

func (r *Router) evictIdlePools(now time.Time) int {
	r.mu.Lock()
	ttl := r.idleTTL
	if ttl <= 0 {
		ttl = defaultRouterPoolIdleTTL
	}
	var evicted []*Client
	for id, p := range r.pools {
		if p.inFlight == 0 && now.Sub(p.lastUsed) >= ttl {
			// Stop scheduler under r.mu so Router.Close() cannot miss an
			// unlinked pool; close idle HTTP connections outside r.mu below.
			p.client.closeScheduler()
			evicted = append(evicted, p.client)
			delete(r.pools, id)
		}
	}
	r.mu.Unlock()
	for _, c := range evicted {
		c.Close()
	}
	return len(evicted)
}

var (
	_ model.LLMClient   = (*Router)(nil)
	_ model.LLMResolver = (*Router)(nil)
)

// Close shuts down the fallback pool and every per-endpoint scheduler pool.
func (r *Router) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.stopCh)
	pools := make([]*endpointPool, 0, len(r.pools))
	for _, p := range r.pools {
		p.client.closeScheduler()
		pools = append(pools, p)
	}
	r.pools = map[string]*endpointPool{}
	drainTimeout := r.drainTimeout
	if drainTimeout <= 0 {
		drainTimeout = routerCloseDrainTimeout
	}
	r.mu.Unlock()

	for _, p := range pools {
		p.client.Close()
	}

	// Unblock any goroutines waiting on in-flight budget reservations before
	// waiting for active calls to drain.
	if r.budget != nil {
		r.budget.close()
	}

	// Atomically close admission on r.active and wait with a bounded timeout
	// for already-dispatched runAndRelease goroutines to finish unwinding and
	// invoke afterDispatch before closing the async usage writer.
	r.active.CloseAndWait(drainTimeout)

	if r.usage != nil {
		r.usage.Close()
	}
}

// InvalidateEndpoint closes and evicts the cached scheduler pool for
// endpointID (called after an endpoint is updated, disabled, or deleted).
func (r *Router) InvalidateEndpoint(endpointID string) {
	if r == nil || strings.TrimSpace(endpointID) == "" {
		return
	}
	r.mu.Lock()
	p, ok := r.pools[endpointID]
	if ok {
		if p != nil {
			p.client.closeScheduler()
		}
		delete(r.pools, endpointID)
	}
	r.mu.Unlock()
	if ok && p != nil {
		p.client.Close()
	}
	if r.budget != nil {
		r.budget.notifyModel("")
	}
}

// CompleteStream dispatches req to the per-endpoint SFQ scheduler pool for
// req.Target. Fails closed with model.ErrNoLLMConfigured if no target is resolved.
func (r *Router) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	if req.Target == nil || req.Target.IsEnvFallback {
		return model.ChatResponse{}, model.ErrNoLLMConfigured
	}
	target := req.Target
	if target.APIType != "" && target.APIType != model.LLMAPITypeOpenAIChat {
		return model.ChatResponse{}, fmt.Errorf("llm: unsupported endpoint api_type %q", target.APIType)
	}
	policy := URLPolicy{AllowPrivate: target.AllowPrivateURLs}
	if _, err := ValidateEndpointURL(ctx, target.BaseURL, policy); err != nil {
		return model.ChatResponse{}, err
	}
	pool, release, err := r.acquirePoolForTarget(target)
	if err != nil {
		return model.ChatResponse{}, err
	}
	defer release()
	if req.Model == "" {
		req.Model = target.ModelID
	}
	if req.MaxTokens <= 0 && target.MaxTokens > 0 {
		req.MaxTokens = target.MaxTokens
	}
	if req.ReasoningEffort == "" && target.DefaultReasoningEffort != "" {
		req.ReasoningEffort = target.DefaultReasoningEffort
	}

	// Reserve any active grant token budget OUTSIDE the endpoint SFQ slot so a
	// grantee waiting for in-flight reservation headroom can never starve the
	// model owner or other grantees sharing the endpoint.
	var res *budgetReservation
	if r.store != nil && strings.TrimSpace(target.ModelRowID) != "" && target.Granted {
		var rerr error
		res, rerr = r.reserveGrantBudgetBeforeQueue(ctx, target, req)
		if rerr != nil {
			return model.ChatResponse{}, rerr
		}
	}

	callCtx := ctx
	if res != nil && r.budget != nil {
		var callCancel context.CancelFunc
		callCtx, callCancel = context.WithTimeout(ctx, r.budget.getMaxCallHold())
		defer callCancel()
	}

	var preCheck func(context.Context) error
	var afterDispatch func(model.ChatRequest, model.ChatResponse, time.Duration, error)
	var onDrop func()
	if res != nil && r.budget != nil {
		onDrop = func() {
			r.budget.Cancel(res)
		}
	}
	if r.store != nil && strings.TrimSpace(target.ModelRowID) != "" {
		reqUID := req.UserID
		preCheck = func(pctx context.Context) error {
			// Strictly non-blocking re-verification immediately before upstream
			// dispatch (closes any grant revocation / disablement / custom
			// budgetChecker window while queued in SFQ).
			return r.verifyAccessBeforeDispatch(pctx, target, reqUID, res == nil)
		}
		if r.usage != nil || r.budget != nil {
			afterDispatch = func(sentReq model.ChatRequest, resp model.ChatResponse, dur time.Duration, callErr error) {
				r.recordCompletedCallUsage(target, sentReq, resp, dur, callErr, res)
			}
		}
	}
	return pool.completeStreamWithLifecycle(callCtx, req, preCheck, afterDispatch, onDrop, onDelta)
}

func (r *Router) recordCompletedCallUsage(target *model.LLMTarget, req model.ChatRequest, resp model.ChatResponse, dur time.Duration, callErr error, res *budgetReservation) {
	if target == nil || !resp.ReachedEndpoint {
		if res != nil && r.budget != nil {
			r.budget.Cancel(res)
		}
		return
	}
	modelRowID := strings.TrimSpace(target.ModelRowID)
	spender := strings.TrimSpace(target.CallerUserID)
	if spender == "" {
		spender = strings.TrimSpace(req.UserID)
	}
	if modelRowID == "" || spender == "" {
		if res != nil && r.budget != nil {
			r.budget.Cancel(res)
		}
		return
	}
	purpose := strings.TrimSpace(req.Purpose)
	if purpose == "" {
		purpose = model.UsagePurposeTurn
	}

	var promptTok, compTok int64
	var cachedPtr *int64
	estimated := false

	untrusted := resp.UsageUntrusted ||
		isUntrustedTokenCount(int64(resp.PromptTokens)) ||
		isUntrustedTokenCount(int64(resp.CompletionTokens)) ||
		(resp.CachedPromptTokens != nil && isUntrustedTokenCount(int64(*resp.CachedPromptTokens)))

	if callErr == nil && resp.UsageReported && !untrusted {
		promptTok = int64(resp.PromptTokens)
		compTok = int64(resp.CompletionTokens)
		if resp.CachedPromptTokens != nil {
			v := int64(*resp.CachedPromptTokens)
			if v > promptTok {
				v = promptTok
			}
			cachedPtr = &v
		}
		// Defensive fallback if an endpoint reported 0 prompt and 0 completion
		// tokens for a non-empty prompt (or 0 prompt tokens on a budgeted
		// granted call) so zero-reporting endpoints cannot bypass budgets.
		if (promptTok == 0 && compTok == 0 && len(req.Messages) > 0) ||
			(res != nil && promptTok == 0 && len(req.Messages) > 0) {
			promptTok = clampReasonableTokens(int64(EstimateRequestPromptTokens(req)))
			if compTok == 0 && (resp.Content != "" || resp.ReasoningContent != "" || len(resp.ToolCalls) > 0) {
				compTok = clampReasonableTokens(int64(EstimateResponseCompletionTokens(resp)))
			}
			cachedPtr = nil
			estimated = true
		} else if compTok == 0 && (resp.Content != "" || resp.ReasoningContent != "" || len(resp.ToolCalls) > 0) {
			compTok = clampReasonableTokens(int64(EstimateResponseCompletionTokens(resp)))
			estimated = true
		}
	} else {
		promptTok = clampReasonableTokens(int64(EstimateRequestPromptTokens(req)))
		compTok = clampReasonableTokens(int64(EstimateResponseCompletionTokens(resp)))
		estimated = true
		// Leave cachedPtr nil (unknown) for both missing and untrusted usage so
		// cached_reported_calls is not incremented for discarded counts.
	}

	now := time.Now().UTC()
	if r.budget != nil {
		now = r.budget.nowUTC()
	}
	ev := model.LLMUsageEvent{
		SpenderUserID:       spender,
		EndpointOwnerUserID: strings.TrimSpace(target.OwnerUserID),
		EndpointID:          strings.TrimSpace(target.EndpointID),
		LLMModelID:          modelRowID,
		BotID:               strings.TrimSpace(req.BotID),
		TaskID:              strings.TrimSpace(req.TaskID),
		Purpose:             purpose,
		Priority:            req.Priority,
		PromptTokens:        promptTok,
		CompletionTokens:    compTok,
		CachedPromptTokens:  cachedPtr,
		Estimated:           estimated,
		DurationMS:          dur.Milliseconds(),
		Day:                 now.Format("2006-01-02"),
		CreatedAt:           now,
	}
	if res != nil && r.budget != nil {
		// Budgeted granted call: write synchronously BEFORE releasing the
		// reservation so subsequent Reserve calls see the committed spend.
		r.budget.Settle(res, ev)
		return
	}
	if r.usage != nil {
		r.usage.enqueue(ev)
	}
}

func contextErr(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (r *Router) verifyGrantedAccess(ctx context.Context, target *model.LLMTarget, reqUserID string) (string, *model.AccessibleLLMModel, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	modelID := strings.TrimSpace(target.ModelRowID)
	callerID := strings.TrimSpace(target.CallerUserID)
	if callerID == "" {
		callerID = strings.TrimSpace(reqUserID)
	}
	if callerID == "" {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the shared model is no longer available",
		}
	}
	caller, err := r.store.GetUser(ctx, callerID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return "", nil, cerr
		}
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the shared model is no longer available",
		}
	}
	if caller.Disabled {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the shared model is no longer available",
		}
	}
	acc, err := r.store.GetAccessibleLLMModel(ctx, callerID, modelID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return "", nil, cerr
		}
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the shared model is no longer available",
		}
	}
	if acc == nil {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the shared model is no longer available",
		}
	}
	if !acc.Model.Enabled {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Cause:      model.TaskFallbackCauseDisabled,
			Reason:     "the shared model is disabled",
		}
	}
	if !acc.Endpoint.Enabled || acc.Endpoint.BaseURL != target.BaseURL {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Cause:      model.TaskFallbackCauseEndpointDisabled,
			Reason:     "the shared model is no longer available",
		}
	}
	if target.RequireTools && !acc.Model.SupportsTools {
		return "", nil, &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Cause:      model.TaskFallbackCauseNoTools,
			Reason:     "the model does not support tool calling",
		}
	}
	return callerID, acc, nil
}

// reserveGrantBudgetBeforeQueue validates live grant access and reserves any
// active grant budget BEFORE acquiring an endpoint SFQ slot.
func (r *Router) reserveGrantBudgetBeforeQueue(ctx context.Context, target *model.LLMTarget, req model.ChatRequest) (*budgetReservation, error) {
	// Sample the grant state's monotonic generation BEFORE reading grant
	// metadata from SQLite so any concurrent NotifyGrantChanged arriving
	// between verifyGrantedAccess and Reserve's gs.mu.Lock() is detected and
	// never becomes a lost wake-up.
	var seenGen uint64
	if r.budget != nil {
		preCaller := strings.TrimSpace(target.CallerUserID)
		if preCaller == "" {
			preCaller = strings.TrimSpace(req.UserID)
		}
		preModel := strings.TrimSpace(target.ModelRowID)
		if preCaller != "" && preModel != "" {
			seenGen = r.budget.stateFor(budgetGrantKey{
				spenderUserID: preCaller,
				modelRowID:    preModel,
			}).currentGen()
		}
	}
	callerID, acc, err := r.verifyGrantedAccess(ctx, target, req.UserID)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	customFn := r.budgetChecker
	r.mu.Unlock()
	if customFn != nil {
		if err := customFn(ctx, callerID, target); err != nil {
			return nil, err
		}
	}
	if r.budget == nil || !acc.Granted || acc.TokenLimit <= 0 {
		return nil, nil
	}
	revalidate := func(rctx context.Context) (int64, string, bool, error) {
		_, freshAcc, verr := r.verifyGrantedAccess(rctx, target, req.UserID)
		if verr != nil {
			return 0, "", false, verr
		}
		r.mu.Lock()
		fn := r.budgetChecker
		r.mu.Unlock()
		if fn != nil {
			if berr := fn(rctx, callerID, target); berr != nil {
				return 0, "", false, berr
			}
		}
		if !freshAcc.Granted || freshAcc.TokenLimit <= 0 {
			return 0, "", false, nil
		}
		return freshAcc.TokenLimit, freshAcc.BudgetPeriod, true, nil
	}
	return r.budget.Reserve(ctx, callerID, target, acc.TokenLimit, acc.BudgetPeriod, req, seenGen, revalidate)
}

// verifyTargetBeforeDispatch re-validates model/grant access (and budget check
// without reserving). Kept as a separate method for direct inspection tests.
func (r *Router) verifyTargetBeforeDispatch(ctx context.Context, target *model.LLMTarget, reqUserID string) error {
	return r.verifyAccessBeforeDispatch(ctx, target, reqUserID, true)
}

func (r *Router) verifyAccessBeforeDispatch(ctx context.Context, target *model.LLMTarget, reqUserID string, checkUnreservedBudget bool) error {
	if r.store == nil || target == nil || strings.TrimSpace(target.ModelRowID) == "" {
		return nil
	}
	modelID := strings.TrimSpace(target.ModelRowID)
	if target.Granted {
		callerID, acc, err := r.verifyGrantedAccess(ctx, target, reqUserID)
		if err != nil {
			return err
		}
		r.mu.Lock()
		customFn := r.budgetChecker
		r.mu.Unlock()
		if customFn != nil {
			if err := customFn(ctx, callerID, target); err != nil {
				return err
			}
		}
		if checkUnreservedBudget && r.budget != nil && acc.Granted && acc.TokenLimit > 0 {
			tCopy := *target
			tCopy.GrantTokenLimit = acc.TokenLimit
			tCopy.GrantBudgetPeriod = acc.BudgetPeriod
			return r.budget.Check(ctx, callerID, "", &tCopy)
		}
		return nil
	}

	ownerID := strings.TrimSpace(target.OwnerUserID)
	if ownerID == "" {
		ownerID = strings.TrimSpace(target.CallerUserID)
	}
	if ownerID == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, err := r.store.GetUser(ctx, ownerID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return cerr
		}
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the model is no longer available",
		}
	}
	if owner.Disabled {
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the model is no longer available",
		}
	}
	m, err := r.store.GetLLMModelForOwner(ctx, ownerID, modelID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return cerr
		}
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the model was deleted or is no longer accessible",
		}
	}
	if !m.Enabled {
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(m),
			Cause:      model.TaskFallbackCauseDisabled,
			Reason:     "the model is disabled",
		}
	}
	ep, err := r.store.GetLLMEndpointForOwner(ctx, ownerID, m.EndpointID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return cerr
		}
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(m),
			Cause:      model.TaskFallbackCauseEndpointDisabled,
			Reason:     "its endpoint was deleted, disabled, or changed",
		}
	}
	if !ep.Enabled || ep.BaseURL != target.BaseURL {
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(m),
			Cause:      model.TaskFallbackCauseEndpointDisabled,
			Reason:     "its endpoint was deleted, disabled, or changed",
		}
	}
	if target.RequireTools && !m.SupportsTools {
		return &model.BotModelUnavailableError{
			ModelRowID: modelID,
			ModelLabel: modelDisplayLabel(m),
			Cause:      model.TaskFallbackCauseNoTools,
			Reason:     "the model does not support tool calling",
		}
	}
	allowPrivate := !owner.Disabled && (owner.IsAdmin() || owner.AllowPrivateLLMEndpoints)
	if !allowPrivate && target.AllowPrivateURLs {
		if _, err := ValidateEndpointURL(ctx, target.BaseURL, URLPolicy{AllowPrivate: false}); err != nil {
			return err
		}
	}
	return r.checkBudget(ctx, ownerID, "", target)
}

func (r *Router) acquirePoolForTarget(t *model.LLMTarget) (*Client, func(), error) {
	maxConc := effectiveMaxConcurrent(t.MaxConcurrent, t.BaseURL)
	// Pool identity depends ONLY on endpoint-level settings; per-model
	// max_tokens and model ID travel on each ChatRequest so multiple models on
	// the same endpoint share one scheduler pool without thrashing or violating
	// max_concurrent.
	fallbackMaxTokens := config.DefaultLLMMaxTokens
	hash := targetPoolHash(t.BaseURL, t.APIKey, t.Headers, maxConc, t.AllowPrivateURLs)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	var stale *Client
	var entry *endpointPool
	if existing, ok := r.pools[t.EndpointID]; ok {
		if existing.configHash == hash {
			entry = existing
		} else {
			stale = existing.client
			stale.closeScheduler()
		}
	}
	if entry == nil {
		httpc := NewHTTPClient(URLPolicy{AllowPrivate: t.AllowPrivateURLs}, 0)
		client := newClientWithTracker(t.BaseURL, t.APIKey, t.Headers, "", maxConc, fallbackMaxTokens, httpc, &r.active)
		entry = &endpointPool{
			client:     client,
			configHash: hash,
		}
		r.pools[t.EndpointID] = entry
	}
	entry.inFlight++
	entry.lastUsed = time.Now()
	client := entry.client
	r.mu.Unlock()

	if stale != nil {
		stale.Close()
	}
	release := func() {
		r.mu.Lock()
		entry.inFlight--
		entry.lastUsed = time.Now()
		r.mu.Unlock()
	}
	return client, release, nil
}

func effectiveMaxConcurrent(configured int, baseURL string) int {
	if configured > 0 {
		return configured
	}
	if IsPrivateEndpointURL(baseURL) {
		return 1
	}
	return 4
}

func targetPoolHash(baseURL, apiKey string, headers map[string]string, maxConc int, allowPrivate bool) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%d\x00%t\x00", baseURL, apiKey, maxConc, allowPrivate)
	if len(headers) > 0 {
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "%s=%s\x00", k, headers[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ResolveBotModel resolves the runtime LLMTarget for pod + bot + purpose
// ("chat" or "vision").
//
// Resolution order (no env fallback):
//  1. Shared task overlay (model.ResolveEffectiveBot):
//     - If the task has a task-specific model (task.llm_model_id or
//     parent.task_llm_model_id):
//     * For "chat": resolves that model with SupportsTools required. If it
//     is deleted/revoked, disabled, endpoint-disabled, or lacks tools,
//     falls back directly to the parent bot's model (never a third model)
//     with target.TaskFallback set. Budget exhaustion
//     (model.ErrGrantBudgetExceeded) is NOT a fallback trigger and fails
//     closed immediately.
//     * For "vision": uses the task's model if it is available and supports
//     vision; otherwise resolves the parent bot's vision model (never
//     bypassing budget exhaustion).
//  2. Non-task bots (and tasks inheriting parent's model):
//     - Explicit bot model selection (vision_llm_model_id for "vision", else
//     llm_model_id). FAILS CLOSED with *model.BotModelUnavailableError.
//     - For "vision" with empty vision_llm_model_id: owning user's Account
//     Default Vision Model, else bot's chat model.
//     - Owning user's Account Default model (user_settings.default_llm_model_id),
//     failing closed if missing/disabled/inaccessible.
func (r *Router) ResolveBotModel(ctx context.Context, pod model.Pod, bot model.Bot, purpose string) (*model.LLMTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if purpose != "vision" {
		purpose = "chat"
	}

	eff := model.ResolveEffectiveBot(ctx, r.store, bot)
	ownerUserID := r.resolvePodOwner(ctx, pod)

	if eff.TaskOverlay != nil && strings.TrimSpace(eff.TaskOverlay.OverrideID) != "" {
		overrideID := strings.TrimSpace(eff.TaskOverlay.OverrideID)
		// Sticky parent-context containment: a task that already holds parent
		// context must not start sending its transcript to a different endpoint
		// while TaskShareParentContext is off. Keep it on the parent's model
		// instead, using the same one-time fallback notice machinery.
		if eff.HoldsParentContext && !eff.TaskShareParentContext &&
			model.AreConfiguredModelsCrossEndpoint(ctx, r.store, ownerUserID, eff.TaskOverlay.Parent.LLMModelID, overrideID) {
			parentTarget, perr := r.resolveStandardBotModel(ctx, ownerUserID, eff.TaskOverlay.Parent, purpose)
			if perr != nil {
				return nil, perr
			}
			// Never populate ModelLabel here: the notice is written into the shared
			// Pod timeline and must not disclose private or disabled granted model names.
			parentTarget.TaskFallback = &model.TaskModelFallback{
				ModelRowID: overrideID,
				Cause:      model.TaskFallbackCauseHoldsParentContext,
				Reason:     "task already holds parent context",
				Source:     eff.TaskOverlay.OverrideSource,
			}
			return parentTarget, nil
		}
		taskTarget, terr := r.resolveExplicitModel(ctx, ownerUserID, eff.ID, overrideID, "chat", true, true)
		if terr == nil {
			if purpose == "vision" {
				if taskTarget.SupportsVision {
					return taskTarget, nil
				}
				return r.resolveStandardBotModel(ctx, ownerUserID, eff.TaskOverlay.Parent, "vision")
			}
			return taskTarget, nil
		}
		// Grant budget exhaustion pauses the task as designed and must NEVER
		// trigger fallback to the parent's model.
		if errors.Is(terr, model.ErrGrantBudgetExceeded) {
			return nil, terr
		}
		var unavail *model.BotModelUnavailableError
		if !errors.As(terr, &unavail) {
			return nil, terr
		}
		// Fallback directly to the parent bot's model (never a third model).
		parentTarget, perr := r.resolveStandardBotModel(ctx, ownerUserID, eff.TaskOverlay.Parent, purpose)
		if perr != nil {
			return nil, perr
		}
		cause := fallbackCauseFromErr(unavail)
		parentTarget.TaskFallback = &model.TaskModelFallback{
			ModelRowID: overrideID,
			Cause:      cause,
			Reason:     safeTaskFallbackReason(cause),
			Source:     eff.TaskOverlay.OverrideSource,
		}
		return parentTarget, nil
	}

	return r.resolveStandardBotModel(ctx, ownerUserID, eff, purpose)
}

func fallbackCauseFromErr(err *model.BotModelUnavailableError) string {
	if err != nil && strings.TrimSpace(err.Cause) != "" {
		return strings.TrimSpace(err.Cause)
	}
	return model.TaskFallbackCauseUnavailable
}

// safeTaskFallbackReason returns a generic, non-leaking human description for a
// fallback cause so inaccessible model names, wire IDs, or grantors are never
// disclosed to Pod members.
func safeTaskFallbackReason(cause string) string {
	switch cause {
	case model.TaskFallbackCauseDisabled:
		return "the task's configured model is disabled"
	case model.TaskFallbackCauseEndpointDisabled:
		return "the task's configured model endpoint is disabled"
	case model.TaskFallbackCauseNoTools:
		return "the task's configured model does not support tool calling"
	default:
		return "the task's configured model was deleted or is no longer accessible"
	}
}

func (r *Router) resolveExplicitModel(ctx context.Context, ownerUserID, botID, chosenID, chosenPurpose string, requireTools, isTaskOverride bool) (*model.LLMTarget, error) {
	if r.store == nil {
		return nil, &model.BotModelUnavailableError{
			BotID:      botID,
			ModelRowID: chosenID,
			Purpose:    chosenPurpose,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "model store is unavailable",
		}
	}
	acc, err := r.store.GetAccessibleLLMModel(ctx, ownerUserID, chosenID)
	if err != nil {
		if cerr := contextErr(ctx, err); cerr != nil {
			return nil, cerr
		}
		return nil, &model.BotModelUnavailableError{
			BotID:      botID,
			ModelRowID: chosenID,
			Purpose:    chosenPurpose,
			Cause:      model.TaskFallbackCauseUnavailable,
			Reason:     "the model was deleted or is no longer accessible to this account",
		}
	}
	if !acc.Model.Enabled {
		return nil, &model.BotModelUnavailableError{
			BotID:      botID,
			ModelRowID: chosenID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Purpose:    chosenPurpose,
			Cause:      model.TaskFallbackCauseDisabled,
			Reason:     "the model is disabled",
		}
	}
	if !acc.Endpoint.Enabled {
		reason := fmt.Sprintf("its endpoint %q is disabled", acc.Endpoint.Name)
		if acc.Granted {
			reason = "its shared endpoint is disabled"
		}
		return nil, &model.BotModelUnavailableError{
			BotID:      botID,
			ModelRowID: chosenID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Purpose:    chosenPurpose,
			Cause:      model.TaskFallbackCauseEndpointDisabled,
			Reason:     reason,
		}
	}
	if requireTools && !acc.Model.SupportsTools {
		return nil, &model.BotModelUnavailableError{
			BotID:      botID,
			ModelRowID: chosenID,
			ModelLabel: modelDisplayLabel(acc.Model),
			Purpose:    chosenPurpose,
			Cause:      model.TaskFallbackCauseNoTools,
			Reason:     "the model does not support tool calling",
		}
	}
	target, err := r.buildTarget(ctx, acc, ownerUserID)
	if err != nil {
		return nil, err
	}
	target.IsTaskOverride = isTaskOverride
	target.RequireTools = requireTools
	if err := r.checkBudget(ctx, ownerUserID, botID, target); err != nil {
		return nil, err
	}
	return target, nil
}

func (r *Router) resolveStandardBotModel(ctx context.Context, ownerUserID string, bot model.Bot, purpose string) (*model.LLMTarget, error) {
	var us *model.UserSettings
	if r.store != nil && ownerUserID != "" {
		var uerr error
		us, uerr = r.store.GetUserSettings(ctx, ownerUserID)
		if uerr != nil {
			if cerr := contextErr(ctx, uerr); cerr != nil {
				return nil, cerr
			}
		}
	}

	// 1. Explicit bot model selection (FAIL CLOSED if unavailable).
	var chosenID, chosenPurpose string
	if purpose == "vision" {
		if vid := strings.TrimSpace(bot.VisionLLMModelID); vid != "" {
			chosenID = vid
			chosenPurpose = "vision"
		} else if us != nil && strings.TrimSpace(us.DefaultVisionLLMModelID) != "" {
			// 2. Account Default Vision Model when bot has no explicit vision model.
			visDefID := strings.TrimSpace(us.DefaultVisionLLMModelID)
			acc, aerr := r.store.GetAccessibleLLMModel(ctx, ownerUserID, visDefID)
			if aerr != nil {
				if cerr := contextErr(ctx, aerr); cerr != nil {
					return nil, cerr
				}
				return nil, &model.BotModelUnavailableError{
					BotID:            bot.ID,
					ModelRowID:       visDefID,
					Purpose:          "vision",
					Cause:            model.TaskFallbackCauseUnavailable,
					Reason:           "your Account Default vision model was deleted or is no longer accessible",
					IsAccountDefault: true,
				}
			}
			if !acc.Model.Enabled {
				return nil, &model.BotModelUnavailableError{
					BotID:            bot.ID,
					ModelRowID:       visDefID,
					ModelLabel:       modelDisplayLabel(acc.Model),
					Purpose:          "vision",
					Cause:            model.TaskFallbackCauseDisabled,
					Reason:           "your Account Default vision model is disabled",
					IsAccountDefault: true,
				}
			}
			if !acc.Endpoint.Enabled {
				reason := fmt.Sprintf("its endpoint %q is disabled", acc.Endpoint.Name)
				if acc.Granted {
					reason = "its shared endpoint is disabled"
				}
				return nil, &model.BotModelUnavailableError{
					BotID:            bot.ID,
					ModelRowID:       visDefID,
					ModelLabel:       modelDisplayLabel(acc.Model),
					Purpose:          "vision",
					Cause:            model.TaskFallbackCauseEndpointDisabled,
					Reason:           reason,
					IsAccountDefault: true,
				}
			}
			target, err := r.buildTarget(ctx, acc, ownerUserID)
			if err != nil {
				return nil, err
			}
			if err := r.checkBudget(ctx, ownerUserID, bot.ID, target); err != nil {
				return nil, err
			}
			return target, nil
		} else if strings.TrimSpace(bot.LLMModelID) != "" {
			chosenID = strings.TrimSpace(bot.LLMModelID)
			chosenPurpose = "chat"
		}
	} else if strings.TrimSpace(bot.LLMModelID) != "" {
		chosenID = strings.TrimSpace(bot.LLMModelID)
		chosenPurpose = "chat"
	}
	if chosenID != "" {
		return r.resolveExplicitModel(ctx, ownerUserID, bot.ID, chosenID, chosenPurpose, false, false)
	}

	// 3. Account default model (user_settings.default_llm_model_id).
	// Always fails closed when missing, deleted, disabled, or inaccessible.
	if r.store == nil || ownerUserID == "" || us == nil || strings.TrimSpace(us.DefaultLLMModelID) == "" {
		return nil, &model.BotModelUnavailableError{
			BotID:            bot.ID,
			Purpose:          purpose,
			Cause:            model.TaskFallbackCauseUnavailable,
			Reason:           "no default LLM model is configured for this account",
			IsAccountDefault: true,
		}
	}
	defID := strings.TrimSpace(us.DefaultLLMModelID)
	acc, aerr := r.store.GetAccessibleLLMModel(ctx, ownerUserID, defID)
	if aerr != nil {
		if cerr := contextErr(ctx, aerr); cerr != nil {
			return nil, cerr
		}
		return nil, &model.BotModelUnavailableError{
			BotID:            bot.ID,
			ModelRowID:       defID,
			Purpose:          purpose,
			Cause:            model.TaskFallbackCauseUnavailable,
			Reason:           "your Account Default model was deleted or is no longer accessible",
			IsAccountDefault: true,
		}
	}
	if !acc.Model.Enabled {
		return nil, &model.BotModelUnavailableError{
			BotID:            bot.ID,
			ModelRowID:       defID,
			ModelLabel:       modelDisplayLabel(acc.Model),
			Purpose:          purpose,
			Cause:            model.TaskFallbackCauseDisabled,
			Reason:           "your Account Default model is disabled",
			IsAccountDefault: true,
		}
	}
	if !acc.Endpoint.Enabled {
		reason := fmt.Sprintf("its endpoint %q is disabled", acc.Endpoint.Name)
		if acc.Granted {
			reason = "its shared endpoint is disabled"
		}
		return nil, &model.BotModelUnavailableError{
			BotID:            bot.ID,
			ModelRowID:       defID,
			ModelLabel:       modelDisplayLabel(acc.Model),
			Purpose:          purpose,
			Cause:            model.TaskFallbackCauseEndpointDisabled,
			Reason:           reason,
			IsAccountDefault: true,
		}
	}
	target, err := r.buildTarget(ctx, acc, ownerUserID)
	if err != nil {
		return nil, err
	}
	if err := r.checkBudget(ctx, ownerUserID, bot.ID, target); err != nil {
		return nil, err
	}
	return target, nil
}

func (r *Router) resolvePodOwner(ctx context.Context, pod model.Pod) string {
	if id := strings.TrimSpace(pod.OwnerUserID); id != "" {
		return id
	}
	if id := strings.TrimSpace(pod.CreatedBy); id != "" {
		return id
	}
	if r.store != nil {
		if adm, err := r.store.GetFirstActiveAdmin(ctx); err == nil && adm.ID != "" {
			return adm.ID
		}
	}
	return ""
}

func (r *Router) buildTarget(ctx context.Context, acc *model.AccessibleLLMModel, callerUserID string) (*model.LLMTarget, error) {
	ep := acc.Endpoint
	m := acc.Model

	var apiKey string
	if ep.APIKeyEnc != "" {
		if r.sealer == nil {
			return nil, fmt.Errorf("%w: cannot decrypt endpoint %q API key without secrets sealer", secrets.ErrKeyUnavailable, ep.Name)
		}
		pt, err := r.sealer.Open(ep.APIKeyEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "api_key"))
		if err != nil {
			return nil, fmt.Errorf("llm: decrypt API key for endpoint %q: %w", ep.Name, err)
		}
		apiKey = pt
	}

	var headers map[string]string
	if ep.HeadersEnc != "" {
		if r.sealer == nil {
			return nil, fmt.Errorf("%w: cannot decrypt endpoint %q headers without secrets sealer", secrets.ErrKeyUnavailable, ep.Name)
		}
		pt, err := r.sealer.Open(ep.HeadersEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "headers"))
		if err != nil {
			return nil, fmt.Errorf("llm: decrypt headers for endpoint %q: %w", ep.Name, err)
		}
		if strings.TrimSpace(pt) != "" {
			if jerr := json.Unmarshal([]byte(pt), &headers); jerr != nil {
				return nil, fmt.Errorf("llm: decode headers for endpoint %q: %w", ep.Name, jerr)
			}
		}
	}

	allowPrivate := false
	if r.store != nil {
		owner, err := r.store.GetUser(ctx, ep.OwnerUserID)
		if err != nil {
			if cerr := contextErr(ctx, err); cerr != nil {
				return nil, cerr
			}
			if acc.Granted {
				return nil, &model.BotModelUnavailableError{
					ModelRowID: m.ID,
					Cause:      model.TaskFallbackCauseUnavailable,
					Reason:     "the shared model is no longer available",
				}
			}
		} else {
			if acc.Granted && !owner.IsAdmin() {
				return nil, &model.BotModelUnavailableError{
					ModelRowID: m.ID,
					Cause:      model.TaskFallbackCauseUnavailable,
					Reason:     "the shared model is no longer available",
				}
			}
			allowPrivate = !owner.Disabled && (owner.IsAdmin() || owner.AllowPrivateLLMEndpoints)
		}
	}

	ctxWin := m.ContextWindow
	if ctxWin <= 0 {
		ctxWin = r.cfg.DefaultContextTokens
	}
	maxTok := m.MaxTokens
	ceiling := m.MaxTokens
	if maxTok <= 0 {
		maxTok = config.DefaultLLMMaxTokens
	}
	return &model.LLMTarget{
		EndpointID:             ep.ID,
		EndpointName:           ep.Name,
		OwnerUserID:            ep.OwnerUserID,
		CallerUserID:           strings.TrimSpace(callerUserID),
		APIType:                ep.APIType,
		BaseURL:                ep.BaseURL,
		APIKey:                 apiKey,
		Headers:                headers,
		MaxConcurrent:          ep.MaxConcurrent,
		AllowPrivateURLs:       allowPrivate,
		ModelRowID:             m.ID,
		ModelID:                m.ModelID,
		DisplayName:            modelDisplayLabel(m),
		ContextWindow:          ctxWin,
		MaxTokens:              maxTok,
		MaxTokensCeiling:       ceiling,
		SupportsTools:          m.SupportsTools,
		SupportsVision:         m.SupportsVision,
		DefaultReasoningEffort: m.DefaultReasoningEffort,
		Granted:                acc.Granted,
		GrantTokenLimit:        acc.TokenLimit,
		GrantBudgetPeriod:      acc.BudgetPeriod,
		IsEnvFallback:          false,
	}, nil
}

func modelDisplayLabel(m model.LLMModel) string {
	if s := strings.TrimSpace(m.DisplayName); s != "" {
		return s
	}
	return m.ModelID
}
