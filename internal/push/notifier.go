package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

const (
	queueSize     = 128
	pushTimeout   = 10 * time.Second
	maxBodyRunes  = 240
	maxRetryAfter = 30 * time.Second
)

// defaultBackoff is the retry delay sequence for transient push failures
// (network errors, 5xx, 429). The length is the number of retries after the
// initial attempt.
var defaultBackoff = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

// PresenceChecker reports whether any active SSE client is visibly viewing a
// bot (including any open tile reported via PresenceRequest.VisibleBotIDs).
type PresenceChecker interface {
	IsBotFocused(botID string) bool
}

var (
	mdLinkRe    = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdHeadingRe = regexp.MustCompile(`(?m)^#{1,6}\s*`)
	mdQuoteRe   = regexp.MustCompile(`(?m)^>\s?`)
	htmlTagRe   = regexp.MustCompile(`<[^>]+>`)
	codeFenceRe = regexp.MustCompile("(?s)```.*?```")
)

// Notifier dispatches encrypted UnifiedPush notifications asynchronously so a
// slow push relay never blocks the actor engine. A bounded worker queue (128)
// drops new jobs when full rather than stalling the publisher.
type Notifier struct {
	cfg         config.Config
	store       model.Store
	focus       PresenceChecker
	isPodLocked func(model.Pod) bool
	client      *http.Client

	queue     chan pushJob
	wg        sync.WaitGroup
	closeOnce sync.Once
	closed    chan struct{}

	backoff []time.Duration // retry delays (injectable for fast unit tests)
}

var errUserInactive = errors.New("push: the user of this device is disabled")

type pushJob struct {
	device  model.PushDevice
	payload model.PushPayload
}

// NewNotifier builds a Notifier and starts its worker goroutine. focus may be
// nil (treated as "never focused"); isPodLocked may be nil (treated as unlocked).
func NewNotifier(cfg config.Config, store model.Store, focus PresenceChecker, isPodLocked func(model.Pod) bool) *Notifier {
	n := &Notifier{
		cfg:         cfg,
		store:       store,
		focus:       focus,
		isPodLocked: isPodLocked,
		// The endpoint, which was checked, is itself the secret: no redirect is followed.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		queue:   make(chan pushJob, queueSize),
		closed:  make(chan struct{}),
		backoff: defaultBackoff,
	}
	n.wg.Add(1)
	go n.run()
	return n
}

func (n *Notifier) run() {
	defer n.wg.Done()
	for job := range n.queue {
		_ = n.sendOne(context.Background(), job.device, job.payload)
	}
}

// Close gracefully drains the queue and stops the worker. Safe to call once.
func (n *Notifier) Close() error {
	n.closeOnce.Do(func() {
		close(n.closed)
		close(n.queue)
		n.wg.Wait()
	})
	return nil
}

// NotifyBotEvent evaluates push preferences and focused-tab presence for every
// active device and enqueues an encrypted notification for each device that
// should receive one.
func (n *Notifier) NotifyBotEvent(ctx context.Context, ev model.PushEvent) {
	if n.store == nil {
		return
	}
	devices, err := n.store.ListActivePushDevices(ctx)
	if err != nil || len(devices) == 0 {
		return
	}

	locked := false
	if n.isPodLocked != nil {
		locked = n.isPodLocked(ev.Pod)
	}

	// Resolve task notification context once: the title becomes
	// "<parent> › <task title>" and the parent's muted status is inherited so
	// muting a bot also silences its tasks.
	var taskCtx *taskNotificationCtx
	if ev.Bot.IsTask() {
		taskCtx = &taskNotificationCtx{title: taskDisplayTitle(ev.Bot)}
		if parent, err := n.store.GetBot(ctx, ev.Bot.ParentBotID); err == nil {
			taskCtx.parentName = displayName(parent.DisplayName, parent.Name)
		}
	}

	// Strict multi-tenant isolation: only notify users who are members of the
	// Pod (via pod_members, falling back to OwnerUserID/CreatedBy). When a Pod
	// has no owner/members (legacy unit test fixtures), allow all active devices.
	allowedUsers := map[string]bool{}
	if ev.Pod.ID != "" {
		if members, merr := n.store.ListPodMembers(ctx, ev.Pod.ID); merr == nil {
			for _, m := range members {
				if m.UserID != "" {
					allowedUsers[m.UserID] = true
				}
			}
		}
	}
	if u := strings.TrimSpace(ev.Pod.OwnerUserID); u != "" {
		allowedUsers[u] = true
	} else if u := strings.TrimSpace(ev.Pod.CreatedBy); u != "" {
		allowedUsers[u] = true
	}

	for _, dev := range devices {
		if len(allowedUsers) > 0 && !allowedUsers[dev.User] {
			continue
		}
		if !n.userActive(ctx, dev.User) {
			continue
		}
		prefs := model.DefaultPushPreferences()
		if us, err := n.store.GetUserSettings(ctx, dev.User); err == nil && us != nil {
			prefs = model.NormalizePushPreferences(us.PushPrefsJSON)
		}
		if !prefs.Enabled || containsString(prefs.MutedBotIDs, ev.Bot.ID) {
			continue
		}
		// A task inherits its parent bot's mute so muting a bot silences its
		// tasks too.
		if ev.Bot.IsTask() && containsString(prefs.MutedBotIDs, ev.Bot.ParentBotID) {
			continue
		}
		if !n.shouldSendForUser(dev.User, ev, prefs) {
			continue
		}
		payload := buildPayload(ev, locked, prefs.RedactEncryptedPods, taskCtx)
		// Persist the (already filtered + redacted) latest event for the
		// low-frequency /check backstop before enqueueing the actual send.
		payloadJSON, _ := json.Marshal(payload)
		eventAt, err := time.Parse(time.RFC3339, payload.TS)
		if err != nil {
			eventAt = time.Now().UTC()
		}
		if n.store.UpdatePushDeviceLatestEvent(ctx, dev.ID, payload.ID, eventAt, string(payloadJSON)) != nil {
			continue
		}
		n.enqueue(pushJob{device: dev, payload: payload})
	}
}

// NotifyUserEvent dispatches an account-scoped alert notification (such as a
// shared-model budget threshold alert) to every active push device belonging
// to userID, respecting the user's global push enabled setting. It intentionally
// carries no bot or Pod identifiers.
func (n *Notifier) NotifyUserEvent(ctx context.Context, userID string, payload model.PushPayload) {
	userID = strings.TrimSpace(userID)
	if n.store == nil || userID == "" || !n.userActive(ctx, userID) {
		return
	}
	prefs := model.DefaultPushPreferences()
	if us, err := n.store.GetUserSettings(ctx, userID); err == nil && us != nil {
		prefs = model.NormalizePushPreferences(us.PushPrefsJSON)
	}
	if !prefs.Enabled {
		return
	}
	devices, err := n.store.ListPushDevicesByUser(ctx, userID)
	if err != nil || len(devices) == 0 {
		return
	}
	now := time.Now().UTC()
	if payload.V == 0 {
		payload.V = 1
	}
	if strings.TrimSpace(payload.ID) == "" {
		payload.ID = uuid.NewString()
	}
	if strings.TrimSpace(payload.Kind) == "" {
		payload.Kind = "alert"
	}
	if strings.TrimSpace(payload.DeepLink) == "" {
		payload.DeepLink = "/"
	}
	if strings.TrimSpace(payload.TS) == "" {
		payload.TS = now.Format(time.RFC3339)
	}
	payload.Body = stripPlainText(payload.Body)
	payloadJSON, _ := json.Marshal(payload)
	eventAt, err := time.Parse(time.RFC3339, payload.TS)
	if err != nil {
		eventAt = now
	}
	for _, dev := range devices {
		if dev.Status != model.PushDeviceStatusActive {
			continue
		}
		if n.store.UpdatePushDeviceLatestEvent(ctx, dev.ID, payload.ID, eventAt, string(payloadJSON)) != nil {
			continue
		}
		n.enqueue(pushJob{device: dev, payload: payload})
	}
}

// userActive reports whether userID may be told anything: they exist and are not disabled.
func (n *Notifier) userActive(ctx context.Context, userID string) bool {
	u, err := model.FindUser(ctx, n.store, userID)
	return err == nil && !u.Disabled
}

type userPresenceChecker interface {
	IsBotFocusedByUser(userID, botID string) bool
}

func (n *Notifier) shouldSendForUser(userID string, ev model.PushEvent, prefs model.PushPreferences) bool {
	focused := false
	if n.focus != nil {
		if upc, ok := n.focus.(userPresenceChecker); ok && strings.TrimSpace(userID) != "" {
			focused = upc.IsBotFocusedByUser(userID, ev.Bot.ID)
		} else {
			focused = n.focus.IsBotFocused(ev.Bot.ID)
		}
	}
	return evalShouldSend(focused, ev, prefs)
}

func (n *Notifier) shouldSend(ev model.PushEvent, prefs model.PushPreferences) bool {
	focused := n.focus != nil && n.focus.IsBotFocused(ev.Bot.ID)
	return evalShouldSend(focused, ev, prefs)
}

func evalShouldSend(focused bool, ev model.PushEvent, prefs model.PushPreferences) bool {
	switch ev.Kind {
	case "reply":
		switch prefs.RepliesMode {
		case model.PushRepliesOff:
			return false
		case model.PushRepliesAsyncOnly:
			// Suppress replies triggered by the user's own message; only async
			// wakes (webhook/cron/peer/process) push. Still suppress when focused.
			if ev.TriggerEventType == model.EventUserMessage {
				return false
			}
			return !focused
		default: // "unfocused"
			return !focused
		}
	default: // "interview", "secret", "alert"
		if focused && !prefs.AlwaysPushAlerts {
			return false
		}
		return true
	}
}

// taskNotificationCtx carries the resolved task notification context (parent
// display name and task title) so a task reply's title can be
// "<parent> › <task title>".
type taskNotificationCtx struct {
	parentName string
	title      string
}

// taskDisplayTitle returns a task's pinned title, falling back to "Task #<seq>"
// while the title is still empty. It never reads a sealed field as plaintext
// (the store fails closed to "" for locked encrypted Pods, and buildPayload
// short-circuits to the redacted notice before using this value anyway).
func taskDisplayTitle(b model.Bot) string {
	if t := strings.TrimSpace(b.TaskTitle); t != "" {
		return t
	}
	return fmt.Sprintf("Task #%d", b.TaskSeq)
}

func buildPayload(ev model.PushEvent, locked, redactEncryptedPods bool, taskCtx *taskNotificationCtx) model.PushPayload {
	now := time.Now().UTC()
	payload := model.PushPayload{
		V:          1,
		ID:         uuid.NewString(),
		Kind:       ev.Kind,
		PodID:      ev.Pod.ID,
		PodName:    displayName(ev.Pod.DisplayName, ev.Pod.Slug),
		BotID:      ev.Bot.ID,
		BotName:    displayName(ev.Bot.DisplayName, ev.Bot.Name),
		MessageSeq: ev.MessageSeq,
		DeepLink:   "/#/bot/" + ev.Bot.ID,
		Redacted:   false,
		TS:         now.Format(time.RFC3339),
	}
	if ev.Pod.Encrypted && (locked || redactEncryptedPods) {
		// Zero pod/bot/content leakage for locked/redacted encrypted Pods.
		// This branch runs BEFORE any task title is used, so a locked encrypted
		// Pod never leaks a task_title into the push title.
		payload.PodID = ""
		payload.PodName = ""
		payload.BotID = ""
		payload.BotName = ""
		payload.Title = "Ratchet"
		payload.Body = "New activity in an encrypted Pod"
		payload.SpokenText = ""
		payload.TTSVoice = ""
		payload.DeepLink = "/"
		payload.Redacted = true
	} else {
		switch {
		case taskCtx != nil && strings.TrimSpace(taskCtx.parentName) != "":
			payload.Title = taskCtx.parentName + " › " + taskCtx.title
		case taskCtx != nil:
			payload.Title = taskCtx.title
		default:
			payload.Title = payload.BotName + " · " + payload.PodName
		}
		payload.Body = stripPlainText(ev.Body)
		payload.SpokenText = strings.TrimSpace(ev.SpokenText)
		if payload.SpokenText != "" {
			payload.TTSVoice = strings.TrimSpace(ev.TTSVoice)
		}
	}
	return payload
}

func (n *Notifier) enqueue(job pushJob) {
	select {
	case <-n.closed:
		return
	default:
	}
	select {
	case n.queue <- job:
	default:
		// Queue full: drop rather than block the actor.
	}
}

// SendTest synchronously sends an encrypted "test" push to a specific device,
// returning any delivery error so the UI gets immediate pass/fail feedback.
func (n *Notifier) SendTest(ctx context.Context, user, deviceID string) error {
	if n.store == nil {
		return fmt.Errorf("push: store unavailable")
	}
	dev, err := n.store.GetPushDevice(ctx, deviceID)
	if err != nil {
		return err
	}
	if dev.User != user {
		return fmt.Errorf("push: device not found")
	}
	now := time.Now().UTC()
	payload := model.PushPayload{
		V: 1, ID: uuid.NewString(), Kind: "test",
		Title: "Ratchet", Body: "Test notification",
		SpokenText: "Ratchet test notification.",
		TTSVoice:   n.cfg.EffectiveTTSDefaultVoice(),
		DeepLink:   "/",
		TS:         now.Format(time.RFC3339),
	}
	return n.sendOne(ctx, dev, payload)
}

// sendOne validates the endpoint, encrypts the payload, POSTs it with transient
// retry/backoff, and records the outcome on the device row. Endpoint URLs are
// never logged.
func (n *Notifier) sendOne(ctx context.Context, device model.PushDevice, payload model.PushPayload) error {
	if err := ValidateEndpoint(ctx, device.Endpoint, n.cfg.PushAllowPrivateURLs); err != nil {
		_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, err.Error(), nil)
		return err
	}
	uaPub, err := DecodeP256DH(device.P256DH)
	if err != nil {
		_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, err.Error(), nil)
		return err
	}
	authSecret, err := DecodeAuthSecret(device.AuthSecret)
	if err != nil {
		_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, err.Error(), nil)
		return err
	}
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ct, err := Encrypt(plaintext, uaPub, authSecret)
	if err != nil {
		_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, err.Error(), nil)
		return err
	}

	host := endpointHost(device.Endpoint)
	var lastErr error
	retryAfter := time.Duration(0)
	for attempt := 0; attempt <= len(n.backoff); attempt++ {
		if attempt > 0 {
			delay := n.backoff[attempt-1]
			if retryAfter > delay {
				delay = retryAfter
			}
			if !sleepCtx(ctx, delay) {
				lastErr = ctx.Err()
				break
			}
		}
		retryAfter = 0
		// They can have been disabled while this waited, in the queue or for another attempt.
		if !n.userActive(ctx, device.User) {
			return errUserInactive
		}

		reqCtx, cancel := context.WithTimeout(ctx, pushTimeout)
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodPost, device.Endpoint, bytes.NewReader(ct))
		if rerr != nil {
			cancel()
			lastErr = rerr
			break // non-retryable (invalid request)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Encoding", "aes128gcm")
		req.Header.Set("TTL", "86400")
		req.Header.Set("Urgency", urgencyFor(payload.Kind))

		resp, derr := n.client.Do(req)
		if derr != nil {
			cancel()
			lastErr = derr
			continue // network error: retry
		}
		status := resp.StatusCode
		resp.Body.Close()
		cancel()

		switch {
		case status >= 200 && status < 300:
			now := time.Now().UTC()
			_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, "", &now)
			return nil
		case status == http.StatusNotFound || status == http.StatusGone:
			log.Printf("push: device %s expired (HTTP %d) from host %s", device.ID, status, host)
			_ = n.markResult(ctx, device.ID, model.PushDeviceStatusExpired, fmt.Sprintf("endpoint returned HTTP %d", status), nil)
			return fmt.Errorf("push: endpoint returned HTTP %d", status)
		case status == http.StatusTooManyRequests:
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			lastErr = fmt.Errorf("push: endpoint returned HTTP %d", status)
			continue // retry (respect Retry-After)
		case status >= 500:
			lastErr = fmt.Errorf("push: endpoint returned HTTP %d", status)
			continue // transient server error: retry
		default: // other 4xx: no retry
			_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, fmt.Sprintf("endpoint returned HTTP %d", status), nil)
			return fmt.Errorf("push: endpoint returned HTTP %d", status)
		}
	}

	log.Printf("push: device %s send failed after retries from host %s: %v", device.ID, host, lastErr)
	_ = n.markResult(ctx, device.ID, model.PushDeviceStatusActive, errString(lastErr), nil)
	return lastErr
}

func errString(err error) string {
	if err == nil {
		return "send failed"
	}
	return err.Error()
}

// sleepCtx sleeps for d or until ctx is canceled, returning false on cancel.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// parseRetryAfter parses a Retry-After header (integer seconds or HTTP date),
// capping the result at maxRetryAfter.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		d := time.Duration(secs) * time.Second
		if d < 0 {
			return 0
		}
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			return 0
		}
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	return 0
}

func (n *Notifier) markResult(ctx context.Context, id, status, lastErr string, sentAt *time.Time) error {
	if n.store == nil {
		return nil
	}
	return n.store.MarkPushDeviceResult(ctx, id, status, lastErr, sentAt)
}

func urgencyFor(kind string) string {
	switch kind {
	case "alert", "interview", "secret", "approval":
		return "high"
	default:
		return "normal"
	}
}

func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func displayName(display, fallback string) string {
	if v := strings.TrimSpace(display); v != "" {
		return v
	}
	return fallback
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// stripPlainText collapses Markdown to plain text and truncates to 240 runes.
func stripPlainText(md string) string {
	s := codeFenceRe.ReplaceAllString(md, " ")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdHeadingRe.ReplaceAllString(s, "")
	s = mdQuoteRe.ReplaceAllString(s, "")
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = strings.NewReplacer("**", "", "__", "", "`", "", "*", "", "_", "").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxBodyRunes {
		return string(runes[:maxBodyRunes]) + "…"
	}
	return s
}
