package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// errFakeNotFound is the fakeStore's sentinel for missing records.
var errFakeNotFound = fmt.Errorf("store: not found")

// ---------------------------------------------------------------------------
// fakeStore: in-memory implementation of model.Store.
// ---------------------------------------------------------------------------

type fakeStore struct {
	mu sync.Mutex

	pods map[string]model.Pod
	bots map[string]model.Bot

	messages map[string][]model.Message // botID -> messages
	seq      int64

	speechEvents map[string][]model.SpeechEvent // botID -> speech events
	speechID     int64

	mailbox      map[string][]*model.MailboxEvent // botID -> events
	onClaim      func()                           // when set, runs after ClaimNextMailbox claimed an event
	onCreateTask func()                           // when set, runs before CreateTask stores the task
	mailboxID    int64
	byMBID       map[string]*model.MailboxEvent

	checkpoints map[string]model.Checkpoint
	cpID        int64

	schedules map[string]model.Schedule
	schedID   int64

	taskChains map[string]model.TaskChain

	webhooks map[string]model.Webhook
	whID     int64

	cachedMemory map[string]string
	cachedSkills map[string][]model.SkillMeta
	skillSources map[string]model.SkillSource

	userSettings map[string]model.UserSettings
	users        map[string]model.User
	llmEndpoints map[string]model.LLMEndpoint
	llmModels    map[string]model.LLMModel
	budgetPauses map[string]model.BotBudgetPause

	pushDevices   map[string]model.PushDevice
	pushPairCodes map[string]model.PushPairCode

	previewBookmarks map[string][]model.PreviewBookmark
	bookmarkSeq      int64

	// Optional fault-injection hooks for admission rollback / recovery tests.
	failNextAppend            error
	failNextUpdateStatus      error
	failNextUpdateStatusCount int
	failNextDeleteAdmit       error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		pods:             map[string]model.Pod{},
		bots:             map[string]model.Bot{},
		messages:         map[string][]model.Message{},
		speechEvents:     map[string][]model.SpeechEvent{},
		mailbox:          map[string][]*model.MailboxEvent{},
		byMBID:           map[string]*model.MailboxEvent{},
		checkpoints:      map[string]model.Checkpoint{},
		schedules:        map[string]model.Schedule{},
		taskChains:       map[string]model.TaskChain{},
		webhooks:         map[string]model.Webhook{},
		cachedMemory:     map[string]string{},
		cachedSkills:     map[string][]model.SkillMeta{},
		skillSources:     map[string]model.SkillSource{},
		userSettings:     map[string]model.UserSettings{},
		users:            map[string]model.User{},
		llmEndpoints:     map[string]model.LLMEndpoint{},
		llmModels:        map[string]model.LLMModel{},
		pushDevices:      map[string]model.PushDevice{},
		pushPairCodes:    map[string]model.PushPairCode{},
		previewBookmarks: map[string][]model.PreviewBookmark{},
	}
}

func (s *fakeStore) ListPreviewBookmarks(_ context.Context, podID string) ([]model.PreviewBookmark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.previewBookmarks[podID]
	out := make([]model.PreviewBookmark, len(list))
	copy(out, list)
	return out, nil
}

func (s *fakeStore) CreatePreviewBookmark(_ context.Context, b model.PreviewBookmark) (model.PreviewBookmark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		s.bookmarkSeq++
		b.ID = fmt.Sprintf("bm-%d", s.bookmarkSeq)
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	b.SortOrder = len(s.previewBookmarks[b.PodID]) + 1
	s.previewBookmarks[b.PodID] = append(s.previewBookmarks[b.PodID], b)
	return b, nil
}

func (s *fakeStore) UpdatePreviewBookmark(_ context.Context, b model.PreviewBookmark) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.previewBookmarks[b.PodID]
	for i := range list {
		if list[i].ID == b.ID {
			list[i].Name = b.Name
			list[i].Port = b.Port
			list[i].Path = b.Path
			return nil
		}
	}
	return errFakeNotFound
}

func (s *fakeStore) Close() error { return nil }

func (s *fakeStore) CreatePod(ctx context.Context, p model.Pod) (model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ID == "" {
		p.ID = fmt.Sprintf("pod-%d", len(s.pods)+1)
	}
	s.pods[p.ID] = p
	return p, nil
}
func (s *fakeStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pods[id]; ok {
		return p, nil
	}
	return model.Pod{}, fmt.Errorf("pod %q not found", id)
}
func (s *fakeStore) GetPodBySlug(ctx context.Context, slug string) (model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pods {
		if p.Slug == slug {
			return p, nil
		}
	}
	return model.Pod{}, fmt.Errorf("pod slug %q not found", slug)
}
func (s *fakeStore) ListPods(ctx context.Context) ([]model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Pod, 0, len(s.pods))
	for _, p := range s.pods {
		out = append(out, p)
	}
	return out, nil
}
func (s *fakeStore) UpdatePod(ctx context.Context, p model.Pod) (model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pods[p.ID] = p
	return p, nil
}
func (s *fakeStore) EditPod(context.Context, string, func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	return before, after, model.ErrNotFound
}
func (s *fakeStore) SetPodSandboxImage(ctx context.Context, podID, image, setBy string) (model.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pods[podID]
	p.SandboxImage, p.SandboxImageSetBy = image, setBy
	s.pods[podID] = p
	return p, nil
}
func (s *fakeStore) DeletePod(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pods, id)
	return nil
}
func (s *fakeStore) IsPodPrivilegedActive(podID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pods[podID]; ok {
		return p.PrivilegedActive
	}
	return false
}
func (s *fakeStore) ReorderPods(ctx context.Context, podIDs []string) error { return nil }

func (s *fakeStore) CreateBot(ctx context.Context, b model.Bot) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		b.ID = fmt.Sprintf("bot-%d", len(s.bots)+1)
	}
	s.bots[b.ID] = b
	return b, nil
}
func (s *fakeStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.bots[id]; ok {
		return b, nil
	}
	return model.Bot{}, fmt.Errorf("bot %q not found", id)
}
func (s *fakeStore) GetBotByPodAndName(ctx context.Context, podID, name string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bots {
		if b.PodID == podID && b.Name == name && !b.IsTask() {
			return b, nil
		}
	}
	return model.Bot{}, fmt.Errorf("bot %q in pod %q not found", name, podID)
}
func (s *fakeStore) ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Bot
	for _, b := range s.bots {
		if b.PodID == podID && !b.IsTask() {
			out = append(out, b)
		}
	}
	return out, nil
}
func (s *fakeStore) ListAllBots(ctx context.Context) ([]model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Bot, 0, len(s.bots))
	for _, b := range s.bots {
		if !b.IsTask() {
			out = append(out, b)
		}
	}
	return out, nil
}
func (s *fakeStore) UpdateBot(ctx context.Context, b model.Bot) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bots[b.ID] = b
	return b, nil
}
func (s *fakeStore) EditBot(_ context.Context, id string, edit func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, ok := s.bots[id]
	if !ok {
		return before, after, model.ErrNotFound
	}
	change, err := edit(before)
	if err != nil {
		return before, after, err
	}
	after = before
	to, c := reflect.ValueOf(&after).Elem(), reflect.ValueOf(change)
	for i := range c.NumField() {
		if value := c.Field(i); !value.IsNil() {
			to.FieldByName(c.Type().Field(i).Name).Set(value.Elem())
		}
	}
	s.bots[id] = after
	return before, after, nil
}
func (s *fakeStore) UpdateBotState(ctx context.Context, botID, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[botID]
	if !ok {
		return fmt.Errorf("bot %q not found", botID)
	}
	b.State = state
	s.bots[botID] = b
	return nil
}
func (s *fakeStore) SetBotActiveCheckpoint(ctx context.Context, botID, checkpointID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[botID]
	if !ok {
		return fmt.Errorf("bot %q not found", botID)
	}
	b.ActiveCheckpointID = checkpointID
	s.bots[botID] = b
	return nil
}
func (s *fakeStore) DeleteBot(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bots, id)
	return nil
}
func (s *fakeStore) ReorderPodBots(ctx context.Context, podID string, botIDs []string) error {
	return nil
}

func (s *fakeStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNextAppend != nil {
		err := s.failNextAppend
		s.failNextAppend = nil
		return model.Message{}, err
	}
	s.seq++
	m.Seq = s.seq
	s.messages[m.BotID] = append(s.messages[m.BotID], m)
	return m, nil
}
func (s *fakeStore) ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.messages[botID]
	var out []model.Message
	for _, m := range all {
		if beforeSeq > 0 && m.Seq >= beforeSeq {
			continue
		}
		out = append(out, m)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
func (s *fakeStore) ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Message
	for _, m := range s.messages[botID] {
		if m.Seq > afterSeq {
			out = append(out, m)
		}
	}
	return out, nil
}
func (s *fakeStore) ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Message
	for _, m := range s.messages[botID] {
		if m.Seq >= startSeq {
			out = append(out, m)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
func (s *fakeStore) SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Emulate FTS5 whole-token matching (rather than plain substring) so the
	// actor-level substring fallback can be exercised: camelCase substrings such
	// as "DrQuinn" inside "DrQuinnQuellsQuantumQuirks#3" must NOT match here.
	tokens := fakeFTSTokens(query)
	if len(tokens) == 0 {
		return []model.Message{}, nil
	}
	// Match the real store's newest-first ordering (ORDER BY seq DESC).
	msgs := s.messages[botID]
	var out []model.Message
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if containsAllTokensSet(fakeFTSTokenSet(m.Content), tokens) {
			out = append(out, m)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func fakeFTSTokens(s string) []string {
	tokens := []string{}
	for _, f := range strings.Fields(s) {
		if !hasAlnumRunes(f) {
			continue
		}
		tokens = append(tokens, strings.ToLower(f))
	}
	return tokens
}

func fakeFTSTokenSet(s string) map[string]bool {
	set := map[string]bool{}
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			set[strings.ToLower(string(cur))] = true
			cur = cur[:0]
		}
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return set
}

func containsAllTokensSet(set map[string]bool, tokens []string) bool {
	for _, t := range tokens {
		if !set[t] {
			return false
		}
	}
	return true
}

func hasAlnumRunes(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return true
		}
	}
	return false
}

func (s *fakeStore) AppendSpeechEvent(ctx context.Context, ev model.SpeechEvent) (model.SpeechEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speechID++
	ev.ID = s.speechID
	s.speechEvents[ev.BotID] = append(s.speechEvents[ev.BotID], ev)
	return ev, nil
}

func (s *fakeStore) ListSpeechEvents(ctx context.Context, botID string, beforeID int64, limit int) ([]model.SpeechEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.SpeechEvent
	for _, ev := range s.speechEvents[botID] {
		if beforeID > 0 && ev.ID >= beforeID {
			continue
		}
		out = append(out, ev)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (s *fakeStore) CreateCheckpoint(ctx context.Context, cp model.Checkpoint) (model.Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cpID++
	if cp.ID == "" {
		cp.ID = fmt.Sprintf("cp-%d", s.cpID)
	}
	s.checkpoints[cp.ID] = cp
	return cp, nil
}
func (s *fakeStore) GetCheckpoint(ctx context.Context, id string) (model.Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cp, ok := s.checkpoints[id]; ok {
		return cp, nil
	}
	return model.Checkpoint{}, fmt.Errorf("checkpoint %q not found", id)
}
func (s *fakeStore) ListCheckpoints(ctx context.Context, botID string) ([]model.Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Checkpoint
	for _, cp := range s.checkpoints {
		if cp.BotID == botID {
			out = append(out, cp)
		}
	}
	return out, nil
}

func (s *fakeStore) EnqueueMailbox(ctx context.Context, ev model.MailboxEvent) (model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev.RequestID = strings.TrimSpace(ev.RequestID)
	ev.Deduplicated = false
	if ev.Status == "" {
		ev.Status = model.MailboxPending
	}
	if ev.RequestID != "" {
		for _, existing := range s.mailbox[ev.BotID] {
			if existing.RequestID == ev.RequestID {
				dup := *existing
				dup.Deduplicated = true
				return dup, nil
			}
		}
	}
	s.mailboxID++
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("mb-%d", s.mailboxID)
	}
	if ev.PodID == "" {
		if b, ok := s.bots[ev.BotID]; ok {
			ev.PodID = b.PodID
		}
	}
	if ev.Status == "" {
		ev.Status = model.MailboxPending
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	evPtr := ev
	s.mailbox[ev.BotID] = append(s.mailbox[ev.BotID], &evPtr)
	s.byMBID[ev.ID] = &evPtr
	return ev, nil
}
func (s *fakeStore) ClaimNextMailbox(ctx context.Context, botID string) (*model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPending {
			ev.Status = model.MailboxProcessing
			copy := *ev
			if onClaim := s.onClaim; onClaim != nil {
				s.mu.Unlock()
				onClaim()
				s.mu.Lock()
			}
			return &copy, nil
		}
	}
	return nil, nil
}
func (s *fakeStore) DrainPendingMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.MailboxEvent
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPending {
			ev.Status = model.MailboxProcessing
			out = append(out, *ev)
		}
	}
	return out, nil
}
func (s *fakeStore) UpdateMailboxStatus(ctx context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNextUpdateStatus != nil {
		err := s.failNextUpdateStatus
		if s.failNextUpdateStatusCount > 1 {
			s.failNextUpdateStatusCount--
		} else {
			s.failNextUpdateStatus = nil
			s.failNextUpdateStatusCount = 0
		}
		return err
	}
	if ev, ok := s.byMBID[id]; ok {
		ev.Status = status
	}
	return nil
}
func (s *fakeStore) DeleteAdmittingMailboxEvent(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNextDeleteAdmit != nil {
		err := s.failNextDeleteAdmit
		s.failNextDeleteAdmit = nil
		return err
	}
	ev, ok := s.byMBID[id]
	if !ok || ev.Status != model.MailboxAdmitting {
		return nil
	}
	delete(s.byMBID, id)
	evs := s.mailbox[ev.BotID]
	filtered := make([]*model.MailboxEvent, 0, len(evs))
	for _, cur := range evs {
		if cur.ID != id {
			filtered = append(filtered, cur)
		}
	}
	s.mailbox[ev.BotID] = filtered
	return nil
}
func (s *fakeStore) ListPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.MailboxEvent
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPausedHopLimit {
			out = append(out, *ev)
		}
	}
	return out, nil
}
func (s *fakeStore) ResumePausedMailbox(ctx context.Context, botID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPausedHopLimit {
			ev.Status = model.MailboxPending
			ev.HopCount = 0
			n++
		}
	}
	return n, nil
}
func (s *fakeStore) ListBotsWithPendingMailbox(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for botID, evs := range s.mailbox {
		for _, ev := range evs {
			if ev.Status == model.MailboxPending {
				out = append(out, botID)
				break
			}
		}
	}
	return out, nil
}
func (s *fakeStore) ListProcessingMailboxEvents(ctx context.Context) ([]model.MailboxEvent, error) {
	return s.listProcessingMailbox("")
}
func (s *fakeStore) ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	return s.listProcessingMailbox(podID)
}
func (s *fakeStore) listProcessingMailbox(podID string) ([]model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []model.MailboxEvent{}
	for _, evs := range s.mailbox {
		for _, ev := range evs {
			if ev.Status != model.MailboxProcessing {
				continue
			}
			evPodID := ev.PodID
			if evPodID == "" {
				if b, ok := s.bots[ev.BotID]; ok {
					evPodID = b.PodID
				}
			}
			if podID != "" && evPodID != podID {
				continue
			}
			cp := *ev
			cp.PodID = evPodID
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *fakeStore) CreateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whID++
	if wh.ID == "" {
		wh.ID = fmt.Sprintf("wh-%d", s.whID)
	}
	s.webhooks[wh.ID] = wh
	return wh, nil
}
func (s *fakeStore) GetWebhook(ctx context.Context, id string) (model.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wh, ok := s.webhooks[id]; ok {
		return wh, nil
	}
	return model.Webhook{}, fmt.Errorf("webhook %q not found", id)
}
func (s *fakeStore) GetWebhookBySlug(ctx context.Context, slug string) (model.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, wh := range s.webhooks {
		if wh.Slug == slug {
			return wh, nil
		}
	}
	return model.Webhook{}, fmt.Errorf("webhook slug %q not found", slug)
}
func (s *fakeStore) ListWebhooksByPod(ctx context.Context, podID string) ([]model.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Webhook
	for _, wh := range s.webhooks {
		if wh.PodID == podID {
			out = append(out, wh)
		}
	}
	return out, nil
}
func (s *fakeStore) EditWebhook(context.Context, string, func(model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	return before, after, model.ErrNotFound
}
func (s *fakeStore) TouchWebhookTriggered(ctx context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wh, ok := s.webhooks[id]; ok {
		wh.LastTriggeredAt = &at
		s.webhooks[id] = wh
	}
	return nil
}
func (s *fakeStore) DeleteWebhook(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.webhooks, id)
	return nil
}

func (s *fakeStore) CreateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedID++
	if sc.ID == "" {
		sc.ID = fmt.Sprintf("sc-%d", s.schedID)
	}
	s.schedules[sc.ID] = sc
	return sc, nil
}
func (s *fakeStore) GetSchedule(ctx context.Context, id string) (model.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc, ok := s.schedules[id]; ok {
		return sc, nil
	}
	return model.Schedule{}, fmt.Errorf("schedule %q not found", id)
}
func (s *fakeStore) ListSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Schedule
	for _, sc := range s.schedules {
		if sc.BotID == botID {
			out = append(out, sc)
		}
	}
	return out, nil
}
func (s *fakeStore) ListDueSchedules(ctx context.Context, now time.Time) ([]model.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Schedule
	for _, sc := range s.schedules {
		if sc.Enabled && !sc.NextRunAt.IsZero() && !sc.NextRunAt.After(now) {
			out = append(out, sc)
		}
	}
	return out, nil
}
func (s *fakeStore) UpdateScheduleAfterRun(ctx context.Context, id string, nextRun time.Time, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc, ok := s.schedules[id]; ok {
		sc.NextRunAt = nextRun
		sc.Enabled = enabled
		s.schedules[id] = sc
	}
	return nil
}
func (s *fakeStore) CancelSchedule(ctx context.Context, id, botID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc, ok := s.schedules[id]; ok && sc.BotID == botID {
		delete(s.schedules, id)
		return nil
	}
	return fmt.Errorf("schedule %q not found for bot", id)
}
func (s *fakeStore) CancelSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Schedule
	for id, sc := range s.schedules {
		if sc.BotID == botID && sc.Enabled {
			out = append(out, sc)
			delete(s.schedules, id)
		}
	}
	return out, nil
}
func (s *fakeStore) nextTaskSeq(parentBotID string) int {
	max := 0
	for _, b := range s.bots {
		if b.IsTask() && b.ParentBotID == parentBotID && b.TaskSeq > max {
			max = b.TaskSeq
		}
	}
	return max + 1
}
func (s *fakeStore) CreateTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if onCreate := s.onCreateTask; onCreate != nil {
		s.mu.Unlock()
		onCreate()
		s.mu.Lock()
	}
	if parent, ok := s.bots[task.ParentBotID]; ok {
		task.PodID = parent.PodID
	}
	if task.ID == "" {
		task.ID = fmt.Sprintf("task-%d", len(s.bots)+1)
	}
	task.Kind = model.BotKindTask
	task.TaskStatus = model.TaskStatusOpen
	if task.TaskMode == "" {
		if task.TaskOrigin == model.TaskOriginBot {
			task.TaskMode = model.TaskModeOneOff
		} else {
			task.TaskMode = model.TaskModeOpenEnded
		}
	}
	task.TaskSeq = s.nextTaskSeq(task.ParentBotID)
	task.State = model.BotStateSleeping
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	if task.Name == "" {
		task.Name = fmt.Sprintf("%s--t%d", task.ParentBotID, task.TaskSeq)
	}
	s.bots[task.ID] = task
	return task, nil
}
func (s *fakeStore) RestoreTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if parent, ok := s.bots[task.ParentBotID]; ok {
		task.PodID = parent.PodID
	}
	if task.ID == "" {
		task.ID = fmt.Sprintf("task-%d", len(s.bots)+1)
	}
	task.Kind = model.BotKindTask
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	if task.Name == "" {
		task.Name = fmt.Sprintf("%s--t%d", task.ParentBotID, task.TaskSeq)
	}
	s.bots[task.ID] = task
	return task, nil
}
func (s *fakeStore) listTasks(filter func(model.Bot) bool) []model.Bot {
	var out []model.Bot
	for _, b := range s.bots {
		if b.IsTask() && filter(b) {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskSeq < out[j].TaskSeq })
	return out
}
func (s *fakeStore) ListTasksByParent(ctx context.Context, parentBotID string) ([]model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listTasks(func(b model.Bot) bool { return b.ParentBotID == parentBotID }), nil
}
func (s *fakeStore) ListTasksByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listTasks(func(b model.Bot) bool { return b.PodID == podID }), nil
}
func (s *fakeStore) UpdateTaskMetadata(ctx context.Context, taskID, title string, titleManual bool, description string, descriptionManual bool) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	b.TaskTitle = title
	b.TaskTitleManual = titleManual
	b.TaskDescription = description
	b.TaskDescriptionManual = descriptionManual
	s.bots[taskID] = b
	return b, nil
}
func (s *fakeStore) PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (model.Bot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, false, errFakeNotFound
	}
	titleChanged := false
	if title != nil {
		next := strings.TrimSpace(*title)
		if next != "" || b.TaskTitle != "" {
			b.TaskTitleManual = true
		}
		titleChanged = next != b.TaskTitle && next != ""
		b.TaskTitle = next
	}
	if description != nil {
		next := strings.TrimSpace(*description)
		if next != "" || b.TaskDescription != "" {
			b.TaskDescriptionManual = true
		}
		b.TaskDescription = next
	}
	s.bots[taskID] = b
	return b, titleChanged, nil
}
func (s *fakeStore) UpdateTaskAutoMetadata(ctx context.Context, taskID, title, description string) (model.Bot, bool, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, false, false, errFakeNotFound
	}
	title, description = strings.TrimSpace(title), strings.TrimSpace(description)
	titleChanged := title != "" && !b.TaskTitleManual && strings.TrimSpace(b.TaskTitle) == ""
	descChanged := description != "" && !b.TaskDescriptionManual && strings.TrimSpace(b.TaskDescription) == ""
	if titleChanged {
		b.TaskTitle = title
	}
	if descChanged {
		b.TaskDescription = description
	}
	s.bots[taskID] = b
	return b, titleChanged, descChanged, nil
}
func (s *fakeStore) UpdateTaskTitle(ctx context.Context, taskID, title string, manual bool) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	if !manual && b.TaskTitleManual {
		return b, nil
	}
	b.TaskTitle = title
	if manual {
		b.TaskTitleManual = true
	}
	s.bots[taskID] = b
	return b, nil
}
func (s *fakeStore) CloseTask(ctx context.Context, taskID, result string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	b.TaskStatus = model.TaskStatusClosed
	now := time.Now().UTC()
	b.TaskClosedAt = &now
	b.TaskResult = result
	s.bots[taskID] = b
	return b, nil
}
func (s *fakeStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	if _, err := s.CloseTask(ctx, c.TaskID, c.Result); err != nil {
		return nil, err
	}
	if c.Reported {
		_ = s.MarkTaskReportedToParent(ctx, c.TaskID)
	}
	_, _ = s.CancelSchedulesByBot(ctx, c.TaskID)
	saved := make([]model.Message, len(c.Messages))
	for i, m := range c.Messages {
		var err error
		if saved[i], err = s.AppendMessage(ctx, m); err != nil {
			return nil, err
		}
		if m.OfEvent == c.Event.ID {
			var p inboxPayload
			_ = json.Unmarshal(c.Event.Payload, &p)
			p.AlreadyAppended, p.MessageSeq = true, saved[i].Seq
			c.Event.Payload, _ = json.Marshal(p)
		}
	}
	if c.Event.ID == "" {
		return saved, nil
	}
	_, err := s.EnqueueMailbox(ctx, c.Event)
	return saved, err
}
func (s *fakeStore) MarkTaskReportedToParent(ctx context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return errFakeNotFound
	}
	b.TaskReportedToParent = true
	s.bots[taskID] = b
	return nil
}
func (s *fakeStore) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	b.TaskStatus = model.TaskStatusOpen
	b.TaskClosedAt = nil
	s.bots[taskID] = b
	return b, nil
}
func (s *fakeStore) SetTaskContextSnapshot(ctx context.Context, taskID, snapshot string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	b.TaskContextSnapshot = snapshot
	s.bots[taskID] = b
	return b, nil
}
func (s *fakeStore) SetTaskFallbackNoticedKey(ctx context.Context, taskID, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return errFakeNotFound
	}
	b.TaskFallbackNoticedKey = key
	s.bots[taskID] = b
	return nil
}
func (s *fakeStore) SetTaskHoldsParentContext(ctx context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bots[taskID]
	if !ok {
		return errFakeNotFound
	}
	b.HoldsParentContext = true
	s.bots[taskID] = b
	return nil
}
func (s *fakeStore) RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.taskChains[chainID]; !ok {
		s.taskChains[chainID] = model.TaskChain{ChainID: chainID, TaskID: taskID, PodID: podID, CreatedAt: time.Now().UTC()}
	}
	return nil
}
func (s *fakeStore) LookupTaskByChain(ctx context.Context, chainID string) (model.Bot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tc, ok := s.taskChains[chainID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	b, ok := s.bots[tc.TaskID]
	if !ok {
		return model.Bot{}, errFakeNotFound
	}
	return b, nil
}
func (s *fakeStore) ListTaskChainsByPod(ctx context.Context, podID string) ([]model.TaskChain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.TaskChain
	for _, tc := range s.taskChains {
		if tc.PodID == podID {
			out = append(out, tc)
		}
	}
	return out, nil
}
func (s *fakeStore) SearchBotHistory(ctx context.Context, botID string, startSeq, endSeq int64, limit int, query string) ([]model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	needle := strings.ToLower(strings.TrimSpace(query))
	var out []model.Message
	for _, m := range s.messages[botID] {
		if startSeq > 0 && m.Seq < startSeq {
			continue
		}
		if endSeq > 0 && m.Seq > endSeq {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(m.Content), needle) && !strings.Contains(strings.ToLower(m.ReasoningContent), needle) {
			continue
		}
		out = append(out, m)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *fakeStore) CreateSkillSource(ctx context.Context, src model.SkillSource) (model.SkillSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src.ID == "" {
		src.ID = fmt.Sprintf("src-%d", len(s.skillSources)+1)
	}
	s.skillSources[src.ID] = src
	return src, nil
}
func (s *fakeStore) GetSkillSource(ctx context.Context, id string) (model.SkillSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src, ok := s.skillSources[id]; ok {
		return src, nil
	}
	return model.SkillSource{}, fmt.Errorf("skill source %q not found", id)
}
func (s *fakeStore) ListSkillSources(ctx context.Context, scope, podID string) ([]model.SkillSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.SkillSource
	for _, src := range s.skillSources {
		if scope != "" && src.Scope != scope {
			continue
		}
		if podID != "" && src.PodID != podID {
			continue
		}
		out = append(out, src)
	}
	return out, nil
}
func (s *fakeStore) TouchSkillSource(ctx context.Context, id string, at time.Time) error { return nil }
func (s *fakeStore) DeleteSkillSource(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.skillSources, id)
	return nil
}
func (s *fakeStore) SaveCachedMemory(ctx context.Context, botID, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cachedMemory[botID] = content
	return nil
}
func (s *fakeStore) GetCachedMemory(ctx context.Context, botID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Mirror the real store: a task reads its parent bot's cached MEMORY.md.
	if b, ok := s.bots[botID]; ok && b.IsTask() && b.ParentBotID != "" {
		botID = b.ParentBotID
	}
	return s.cachedMemory[botID], nil
}
func (s *fakeStore) SaveCachedPodSkills(ctx context.Context, podID, botName string, skills []model.SkillMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cachedSkills[podID+"/"+botName] = skills
	return nil
}
func (s *fakeStore) GetCachedPodSkills(ctx context.Context, podID, botName string) ([]model.SkillMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cachedSkills[podID+"/"+botName], nil
}
func (s *fakeStore) DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error) {
	return false, nil
}
func (s *fakeStore) RotateVaultRecoveryKey(ctx context.Context, user, vaultPubB64, recoverySaltB64, recoveryWrappedKey string, rotatedAt time.Time) error {
	return nil
}
func (s *fakeStore) DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, vaultPubB64 string) (bool, error) {
	return false, nil
}
func (s *fakeStore) CreateVaultWithCredential(ctx context.Context, cfg model.VaultConfig, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (s *fakeStore) CreateVaultForCredential(ctx context.Context, cfg model.VaultConfig, id, wrappedKey, prfSaltB64 string) error {
	return nil
}
func (s *fakeStore) GetVaultConfig(ctx context.Context, user string) (*model.VaultConfig, error) {
	return nil, nil
}
func (s *fakeStore) CreateWebAuthnCredential(ctx context.Context, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (s *fakeStore) ListWebAuthnCredentials(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (s *fakeStore) GetWebAuthnCredentialByCredID(ctx context.Context, credIDB64 string) (model.WebAuthnCredential, error) {
	return model.WebAuthnCredential{}, fmt.Errorf("not found")
}
func (s *fakeStore) UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, usedAt time.Time) error {
	return nil
}
func (s *fakeStore) UpdateWebAuthnCredentialSlot(ctx context.Context, id, wrappedKey, userVerification string) error {
	return nil
}
func (s *fakeStore) CreateWebAuthnCredentialInVault(ctx context.Context, cred model.WebAuthnCredential, vaultPubB64 string) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (s *fakeStore) EnableWebAuthnCredentialVault(ctx context.Context, id, user, wrappedKey, prfSaltB64, vaultPubB64 string) error {
	return nil
}
func (s *fakeStore) DeleteWebAuthnCredential(ctx context.Context, id, user string) error {
	return nil
}

func (s *fakeStore) MigrateEncryptedPod(ctx context.Context, podID string) error { return nil }

// --- FIDO2 login session / bootstrap stubs (unused by these tests) ---------

func (s *fakeStore) CreateAuthSession(ctx context.Context, sess model.AuthSession) (model.AuthSession, error) {
	return sess, nil
}
func (s *fakeStore) GetAuthSessionByTokenHash(ctx context.Context, tokenHash string) (model.AuthSession, error) {
	return model.AuthSession{}, nil
}
func (s *fakeStore) TouchAuthSession(ctx context.Context, id string, at time.Time) error { return nil }
func (s *fakeStore) ListAuthSessions(ctx context.Context, user string) ([]model.AuthSession, error) {
	return nil, nil
}
func (s *fakeStore) DeleteAuthSession(ctx context.Context, id, user string) error { return nil }
func (s *fakeStore) DeleteAllAuthSessions(ctx context.Context, user string) error { return nil }
func (s *fakeStore) DeleteOtherAuthSessions(ctx context.Context, user, currentID string) error {
	return nil
}
func (s *fakeStore) PruneExpiredAuthSessions(ctx context.Context) (int, error) { return 0, nil }
func (s *fakeStore) CreateBootstrapToken(ctx context.Context, t model.AuthBootstrapToken) (model.AuthBootstrapToken, error) {
	return t, nil
}
func (s *fakeStore) GetBootstrapTokenByHash(ctx context.Context, tokenHash string) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (s *fakeStore) ReleaseBootstrapToken(ctx context.Context, tokenHash string, consumedAt time.Time) error {
	return nil
}

func (s *fakeStore) ConsumeBootstrapToken(ctx context.Context, tokenHash string, now time.Time) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (s *fakeStore) ListLoginCredentials(ctx context.Context) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (s *fakeStore) CountLoginCredentials(ctx context.Context) (int, error) { return 0, nil }
func (s *fakeStore) GetLoginOwnerUser(ctx context.Context) (string, error)  { return "", nil }
func (s *fakeStore) SetWebAuthnCredentialCanLogin(ctx context.Context, credID string, canLogin bool) error {
	return nil
}
func (s *fakeStore) CreateUser(ctx context.Context, u model.User) (model.User, error) { return u, nil }
func (s *fakeStore) GetUser(ctx context.Context, id string) (model.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[id]; ok {
		return u, nil
	}
	return model.User{}, errFakeNotFound
}
func (s *fakeStore) GetUserByUsername(ctx context.Context, username string) (model.User, error) {
	return model.User{}, errFakeNotFound
}
func (s *fakeStore) EnsureUser(ctx context.Context, id, username, role string) (model.User, error) {
	return model.User{ID: id, Username: username, Role: role}, nil
}
func (s *fakeStore) ListUsers(ctx context.Context) ([]model.User, error) { return nil, nil }
func (s *fakeStore) EditUser(context.Context, string, func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	return before, after, nil
}
func (s *fakeStore) CountUsers(ctx context.Context) (int, error)        { return 0, nil }
func (s *fakeStore) CountActiveAdmins(ctx context.Context) (int, error) { return 0, nil }
func (s *fakeStore) SetPodMember(ctx context.Context, podID, userID string, role model.PodRole) error {
	return nil
}
func (s *fakeStore) RemovePodMember(ctx context.Context, podID, userID string) error { return nil }
func (s *fakeStore) GetPodMemberRole(ctx context.Context, podID, userID string) (model.PodRole, error) {
	return model.PodRoleOwner, nil
}
func (s *fakeStore) ListPodMembers(ctx context.Context, podID string) ([]model.PodMember, error) {
	return nil, nil
}
func (s *fakeStore) CheckPodAccess(ctx context.Context, userID, podID string, minRole model.PodRole) (bool, error) {
	return true, nil
}
func (s *fakeStore) GetPodBySlugForUser(ctx context.Context, userID, slug string) (model.Pod, error) {
	return s.GetPodBySlug(ctx, slug)
}
func (s *fakeStore) GetPodBySlugOrIDForUser(ctx context.Context, userID, ref string) (model.Pod, error) {
	return s.GetPodBySlugOrID(ctx, ref)
}
func (s *fakeStore) ListPodsForUser(ctx context.Context, userID string) ([]model.Pod, error) {
	return s.ListPods(ctx)
}
func (s *fakeStore) CountPodsByOwner(ctx context.Context, ownerUserID string) (int, error) {
	return 0, nil
}
func (s *fakeStore) ReorderPodsForUser(ctx context.Context, userID string, podIDs []string) error {
	return nil
}
func (s *fakeStore) ListPendingBootstrapTokens(ctx context.Context, now time.Time) ([]model.AuthBootstrapToken, error) {
	return nil, nil
}
func (s *fakeStore) DeleteBootstrapToken(ctx context.Context, id string) error { return nil }
func (s *fakeStore) ListLoginCredentialsForUser(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}

func (s *fakeStore) GetUserSettings(ctx context.Context, user string) (*model.UserSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	us, ok := s.userSettings[user]
	if !ok {
		return nil, nil
	}
	return &us, nil
}

func (s *fakeStore) EditUserSettings(context.Context, string, func(model.UserSettings) (model.UserSettingsChange, error)) (before, after model.UserSettings, err error) {
	return before, after, nil
}

// UpsertUserSettings is for tests.
func (s *fakeStore) UpsertUserSettings(ctx context.Context, settings model.UserSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if settings.UpdatedAt.IsZero() {
		settings.UpdatedAt = time.Now().UTC()
	}
	s.userSettings[settings.User] = settings
	return nil
}

func (s *fakeStore) CreatePushPairCode(ctx context.Context, code model.PushPairCode) (model.PushPairCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushPairCodes[code.CodeHash] = code
	return code, nil
}

func (s *fakeStore) ConsumePushPairCode(ctx context.Context, codeHash string) (model.PushPairCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pc, ok := s.pushPairCodes[codeHash]
	if !ok || !pc.ExpiresAt.After(time.Now().UTC()) {
		return model.PushPairCode{}, errFakeNotFound
	}
	delete(s.pushPairCodes, codeHash)
	return pc, nil
}

func (s *fakeStore) PruneExpiredPushPairCodes(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, pc := range s.pushPairCodes {
		if !pc.ExpiresAt.After(time.Now().UTC()) {
			delete(s.pushPairCodes, k)
			n++
		}
	}
	return n, nil
}

func (s *fakeStore) CreatePushDevice(ctx context.Context, dev model.PushDevice) (model.PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushDevices[dev.ID] = dev
	return dev, nil
}

func (s *fakeStore) GetPushDevice(ctx context.Context, id string) (model.PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.pushDevices[id]
	if !ok {
		return model.PushDevice{}, errFakeNotFound
	}
	return dev, nil
}

func (s *fakeStore) ListPushDevicesByUser(ctx context.Context, user string) ([]model.PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.PushDevice
	for _, d := range s.pushDevices {
		if d.User == user {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *fakeStore) ListActivePushDevices(ctx context.Context) ([]model.PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.PushDevice
	for _, d := range s.pushDevices {
		if d.Status == model.PushDeviceStatusActive {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *fakeStore) EditPushDevice(context.Context, string, func(model.PushDevice) (model.PushDeviceChange, error)) (before, after model.PushDevice, err error) {
	return before, after, model.ErrNotFound
}

func (s *fakeStore) MarkPushDeviceResult(ctx context.Context, id, status, lastError string, sentAt *time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.pushDevices[id]
	if !ok {
		return errFakeNotFound
	}
	if status != "" {
		dev.Status = status
	}
	dev.LastError = lastError
	if sentAt != nil {
		dev.LastSentAt = sentAt
	}
	dev.UpdatedAt = time.Now().UTC()
	s.pushDevices[id] = dev
	return nil
}

func (s *fakeStore) UpdatePushDeviceLatestEvent(ctx context.Context, id, lastEventID string, lastEventAt time.Time, lastPayloadJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.pushDevices[id]
	if !ok {
		return errFakeNotFound
	}
	dev.LastEventID = lastEventID
	dev.LastEventAt = &lastEventAt
	dev.LastPayloadJSON = lastPayloadJSON
	dev.UpdatedAt = time.Now().UTC()
	s.pushDevices[id] = dev
	return nil
}

func (s *fakeStore) DeletePushDevice(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pushDevices[id]; !ok {
		return errFakeNotFound
	}
	delete(s.pushDevices, id)
	return nil
}

func (s *fakeStore) GetPodBySlugOrID(ctx context.Context, ref string) (model.Pod, error) {
	return model.Pod{}, errFakeNotFound
}

func (s *fakeStore) CreateSSHPairCode(ctx context.Context, code model.SSHPairCode) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, nil
}

func (s *fakeStore) ConsumeSSHPairCode(ctx context.Context, codeHash string, now time.Time) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, errFakeNotFound
}

func (s *fakeStore) CreateSSHClient(ctx context.Context, client model.SSHClient) (model.SSHClient, error) {
	return client, nil
}

func (s *fakeStore) GetSSHClient(ctx context.Context, id string) (model.SSHClient, error) {
	return model.SSHClient{}, errFakeNotFound
}

func (s *fakeStore) ListSSHClientsByUser(ctx context.Context, userID string) ([]model.SSHClient, error) {
	return nil, nil
}

func (s *fakeStore) TouchSSHClient(ctx context.Context, id string, at time.Time) error {
	return nil
}

func (s *fakeStore) DeleteSSHClient(ctx context.Context, id string) error {
	return nil
}

func (s *fakeStore) CreateSSHAuthorizedKey(ctx context.Context, key model.SSHAuthorizedKey) (model.SSHAuthorizedKey, error) {
	return key, nil
}

func (s *fakeStore) GetSSHAuthorizedKey(ctx context.Context, id string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, errFakeNotFound
}

func (s *fakeStore) GetSSHAuthorizedKeyByFingerprint(ctx context.Context, userID, fingerprint string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, errFakeNotFound
}

func (s *fakeStore) ListSSHAuthorizedKeys(ctx context.Context, userID string) ([]model.SSHAuthorizedKey, error) {
	return nil, nil
}

func (s *fakeStore) DeleteSSHAuthorizedKey(ctx context.Context, id string) error {
	return nil
}

func (s *fakeStore) GetFirstActiveAdmin(ctx context.Context) (model.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.users {
		if u.IsAdmin() {
			return u, nil
		}
	}
	return model.User{}, errFakeNotFound
}

func (s *fakeStore) SetUserDefaultLLMModel(ctx context.Context, user, modelRowID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	us := s.userSettings[user]
	us.User = user
	us.DefaultLLMModelID = modelRowID
	s.userSettings[user] = us
	return nil
}

func (s *fakeStore) SetUserDefaultVisionLLMModel(ctx context.Context, user, modelRowID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	us := s.userSettings[user]
	us.User = user
	us.DefaultVisionLLMModelID = modelRowID
	s.userSettings[user] = us
	return nil
}

func (s *fakeStore) CreateLLMEndpoint(ctx context.Context, ep model.LLMEndpoint) (model.LLMEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ep.ID == "" {
		ep.ID = fmt.Sprintf("ep-%d", len(s.llmEndpoints)+1)
	}
	ep.HasAPIKey = ep.APIKeyEnc != ""
	s.llmEndpoints[ep.ID] = ep
	return ep, nil
}

func (s *fakeStore) GetLLMEndpoint(ctx context.Context, id string) (model.LLMEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.llmEndpoints[id]
	if !ok {
		return model.LLMEndpoint{}, errFakeNotFound
	}
	return ep, nil
}

func (s *fakeStore) GetLLMEndpointForOwner(ctx context.Context, ownerUserID, id string) (model.LLMEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.llmEndpoints[id]
	if !ok || ep.OwnerUserID != ownerUserID {
		return model.LLMEndpoint{}, errFakeNotFound
	}
	return ep, nil
}

func (s *fakeStore) ListLLMEndpointsByOwner(ctx context.Context, ownerUserID string) ([]model.LLMEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.LLMEndpoint
	for _, ep := range s.llmEndpoints {
		if ep.OwnerUserID == ownerUserID {
			out = append(out, ep)
		}
	}
	return out, nil
}

func (s *fakeStore) EditLLMEndpoint(context.Context, string, string, func(model.LLMEndpoint) (model.LLMEndpointChange, error)) (before, after model.LLMEndpoint, err error) {
	return before, after, errFakeNotFound
}

func (s *fakeStore) UpdateLLMEndpointTestResult(ctx context.Context, id, status, errMsg string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.llmEndpoints[id]
	if !ok {
		return errFakeNotFound
	}
	ep.LastTestStatus = status
	ep.LastTestError = errMsg
	ep.LastTestAt = at
	s.llmEndpoints[id] = ep
	return nil
}

func (s *fakeStore) DeleteLLMEndpoint(ctx context.Context, ownerUserID, id string, resetBots bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.llmEndpoints[id]
	if !ok || ep.OwnerUserID != ownerUserID {
		return errFakeNotFound
	}
	delete(s.llmEndpoints, id)
	for mid, m := range s.llmModels {
		if m.EndpointID == id {
			delete(s.llmModels, mid)
			if resetBots {
				for bid, b := range s.bots {
					if b.IsTask() {
						continue
					}
					if b.LLMModelID == mid {
						b.LLMModelID = ""
					}
					if b.VisionLLMModelID == mid {
						b.VisionLLMModelID = ""
					}
					if b.TaskLLMModelID == mid {
						b.TaskLLMModelID = ""
					}
					s.bots[bid] = b
				}
			}
		}
	}
	return nil
}

func (s *fakeStore) CreateLLMModel(ctx context.Context, m model.LLMModel) (model.LLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = fmt.Sprintf("mod-%d", len(s.llmModels)+1)
	}
	if m.DisplayName == "" {
		m.DisplayName = m.ModelID
	}
	s.llmModels[m.ID] = m
	return m, nil
}

func (s *fakeStore) GetLLMModel(ctx context.Context, id string) (model.LLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.llmModels[id]
	if !ok {
		return model.LLMModel{}, errFakeNotFound
	}
	return m, nil
}

func (s *fakeStore) GetLLMModelForOwner(ctx context.Context, ownerUserID, id string) (model.LLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.llmModels[id]
	if !ok || m.OwnerUserID != ownerUserID {
		return model.LLMModel{}, errFakeNotFound
	}
	return m, nil
}

func (s *fakeStore) ListLLMModelsByOwner(ctx context.Context, ownerUserID string) ([]model.LLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.LLMModel
	for _, m := range s.llmModels {
		if m.OwnerUserID == ownerUserID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *fakeStore) ListLLMModelsByEndpoint(ctx context.Context, endpointID string) ([]model.LLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.LLMModel
	for _, m := range s.llmModels {
		if m.EndpointID == endpointID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *fakeStore) EditLLMModel(context.Context, string, string, func(model.LLMModel) (model.LLMModelChange, error)) (before, after model.LLMModel, err error) {
	return before, after, errFakeNotFound
}

func (s *fakeStore) UpdateLLMModelTestResult(ctx context.Context, id, status, testJSON string, supportsTools, supportsVision *bool, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.llmModels[id]
	if !ok {
		return errFakeNotFound
	}
	m.LastTestStatus = status
	m.LastTestJSON = testJSON
	m.LastTestAt = at
	if supportsTools != nil {
		m.SupportsTools = *supportsTools
	}
	if supportsVision != nil {
		m.SupportsVision = *supportsVision
	}
	s.llmModels[id] = m
	return nil
}

func (s *fakeStore) DeleteLLMModel(ctx context.Context, ownerUserID, id string, resetBots bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.llmModels[id]
	if !ok || m.OwnerUserID != ownerUserID {
		return errFakeNotFound
	}
	delete(s.llmModels, id)
	if resetBots {
		for bid, b := range s.bots {
			if b.IsTask() {
				continue
			}
			if b.LLMModelID == id {
				b.LLMModelID = ""
			}
			if b.VisionLLMModelID == id {
				b.VisionLLMModelID = ""
			}
			if b.TaskLLMModelID == id {
				b.TaskLLMModelID = ""
			}
			s.bots[bid] = b
		}
	}
	return nil
}

func (s *fakeStore) ListAccessibleLLMModels(ctx context.Context, userID string) ([]model.AccessibleLLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.AccessibleLLMModel
	for _, m := range s.llmModels {
		if m.OwnerUserID != userID {
			continue
		}
		if ep, ok := s.llmEndpoints[m.EndpointID]; ok {
			out = append(out, model.AccessibleLLMModel{Model: m, Endpoint: ep})
		}
	}
	return out, nil
}

func (s *fakeStore) GetAccessibleLLMModel(ctx context.Context, userID, modelRowID string) (*model.AccessibleLLMModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.llmModels[modelRowID]
	if !ok || m.OwnerUserID != userID {
		return nil, errFakeNotFound
	}
	ep, ok := s.llmEndpoints[m.EndpointID]
	if !ok {
		return nil, errFakeNotFound
	}
	return &model.AccessibleLLMModel{Model: m, Endpoint: ep}, nil
}

func (s *fakeStore) ListBotsUsingLLMModel(ctx context.Context, ownerUserID, modelRowID string) ([]model.LLMBotReference, error) {
	return nil, nil
}

func (s *fakeStore) ListBotsUsingLLMEndpoint(ctx context.Context, ownerUserID, endpointID string) ([]model.LLMBotReference, error) {
	return nil, nil
}

func (s *fakeStore) CreateLLMEndpointWithLimit(ctx context.Context, ep model.LLMEndpoint, maxPerUser int) (model.LLMEndpoint, error) {
	return s.CreateLLMEndpoint(ctx, ep)
}

func (s *fakeStore) CreateLLMModelWithLimit(ctx context.Context, m model.LLMModel, maxPerEndpoint int) (model.LLMModel, error) {
	return s.CreateLLMModel(ctx, m)
}

func (s *fakeStore) GrantLLMModel(ctx context.Context, granteeUserID, grantorUserID, llmModelID string) (model.UserLLMGrant, error) {
	return model.UserLLMGrant{GranteeUserID: granteeUserID, GrantorUserID: grantorUserID, LLMModelID: llmModelID}, nil
}

func (s *fakeStore) GrantLLMModelToAllActiveUsers(ctx context.Context, grantorUserID, llmModelID string) ([]string, error) {
	return nil, nil
}

func (s *fakeStore) ApplyInviteLLMGrantIfLive(ctx context.Context, granteeUserID, grantorUserID, llmModelID, purpose string) (bool, error) {
	return false, nil
}

func (s *fakeStore) RevokeLLMModelGrant(ctx context.Context, grantorUserID, llmModelID, granteeUserID string) error {
	return nil
}

func (s *fakeStore) RevokeLLMGrantByID(ctx context.Context, grantorUserID, grantID string) (string, error) {
	return "", nil
}

func (s *fakeStore) ListLLMGrantsForGrantee(ctx context.Context, granteeUserID string) ([]model.UserLLMGrant, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGrantsByGrantor(ctx context.Context, grantorUserID string) ([]model.AdminGrantorGrantInfo, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGrantsForModel(ctx context.Context, grantorUserID, llmModelID string) ([]model.LLMModelGrantInfo, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGrantsForEndpoint(ctx context.Context, grantorUserID, endpointID string) ([]model.LLMModelGrantInfo, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGranteeUserIDsForModel(ctx context.Context, modelRowID string) ([]string, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGranteeUserIDsForEndpoint(ctx context.Context, endpointID string) ([]string, error) {
	return nil, nil
}

func (s *fakeStore) ListLLMGranteeUserIDsForGrantor(ctx context.Context, grantorUserID string) ([]string, error) {
	return nil, nil
}

func (s *fakeStore) HasSealedSecrets(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range s.llmEndpoints {
		if ep.APIKeyEnc != "" || ep.HeadersEnc != "" {
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeStore) CountLLMEndpointsAndModels(ctx context.Context) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.llmEndpoints), len(s.llmModels), nil
}

func (s *fakeStore) InsertLLMUsageBatch(ctx context.Context, events []model.LLMUsageEvent) error {
	return nil
}

func (s *fakeStore) QueryUserLLMUsage(ctx context.Context, q model.LLMUsageQuery) (model.LLMUsageStoreReport, error) {
	return model.LLMUsageStoreReport{
		ByModel:   []model.LLMUsageModelRow{},
		ByBot:     []model.LLMUsageBotRow{},
		ByPurpose: []model.LLMUsagePurposeRow{},
		ByDay:     []model.LLMUsageDayRow{},
	}, nil
}

func (s *fakeStore) QueryGrantPeriodSpend(ctx context.Context, spenderUserID, llmModelID, fromDay, toDay string) (int64, error) {
	return 0, nil
}

func (s *fakeStore) QueryOwnerSharedLLMUsage(ctx context.Context, q model.OwnerSharedLLMUsageQuery) (model.OwnerSharedLLMUsageStoreReport, error) {
	return model.OwnerSharedLLMUsageStoreReport{
		Rows:      []model.OwnerSharedLLMUsageRow{},
		ByPurpose: []model.LLMUsagePurposeRow{},
		ByDay:     []model.LLMUsageDayRow{},
	}, nil
}

func (s *fakeStore) RollupLLMUsage(ctx context.Context, now time.Time) (model.LLMUsageRollupResult, error) {
	return model.LLMUsageRollupResult{}, nil
}

func (s *fakeStore) UpdateLLMGrantBudget(ctx context.Context, grantorUserID, llmModelID, granteeUserID string, tokenLimit int64, budgetPeriod string) (model.UserLLMGrant, error) {
	return model.UserLLMGrant{}, model.ErrNotFound
}

func (s *fakeStore) RecordBudgetNoticeOnce(ctx context.Context, ownerUserID, granteeUserID, llmModelID, periodKey, threshold string, used, limit int64, sentAt time.Time) (bool, error) {
	return false, nil
}

func (s *fakeStore) ClearBudgetNoticesForGrantPeriod(ctx context.Context, granteeUserID, llmModelID, periodKey string) error {
	return nil
}

func (s *fakeStore) ListActiveBudgetNoticesForOwner(ctx context.Context, ownerUserID string, periodKeys []string) ([]model.LLMBudgetNotice, error) {
	return []model.LLMBudgetNotice{}, nil
}

func (s *fakeStore) UpsertBotBudgetPause(ctx context.Context, pause model.BotBudgetPause) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budgetPauses == nil {
		s.budgetPauses = map[string]model.BotBudgetPause{}
	}
	s.budgetPauses[pause.BotID] = pause
	return nil
}

func (s *fakeStore) GetBotBudgetPause(ctx context.Context, botID string) (*model.BotBudgetPause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budgetPauses == nil {
		return nil, nil
	}
	p, ok := s.budgetPauses[botID]
	if !ok {
		return nil, nil
	}
	cp := p
	return &cp, nil
}

func (s *fakeStore) DeleteBotBudgetPause(ctx context.Context, botID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.budgetPauses, botID)
	return nil
}

// pauseUnchangedLocked reports whether the pause is still as p was read.
func (s *fakeStore) pauseUnchangedLocked(p model.BotBudgetPause) bool {
	now, ok := s.budgetPauses[p.BotID]
	if !ok || !now.ResetAt.Equal(p.ResetAt) || !now.PausedAt.Equal(p.PausedAt) {
		return false
	}
	now.ResetAt, now.PausedAt = p.ResetAt, p.PausedAt
	return now == p
}

func (s *fakeStore) ReplaceBotBudgetPause(ctx context.Context, prev, next model.BotBudgetPause) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pauseUnchangedLocked(prev) {
		return false, nil
	}
	s.budgetPauses[next.BotID] = next
	return true, nil
}

func (s *fakeStore) EndBudgetPause(ctx context.Context, pause model.BotBudgetPause) (int, bool, error) {
	s.mu.Lock()
	is := s.pauseUnchangedLocked(pause)
	if is {
		delete(s.budgetPauses, pause.BotID)
	}
	s.mu.Unlock()
	if !is {
		return 0, false, nil
	}
	n, err := s.ResumeBudgetPausedMailbox(ctx, pause.BotID)
	return n, err == nil, err
}

func (s *fakeStore) ListBotBudgetPauses(ctx context.Context) ([]model.BotBudgetPause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.BotBudgetPause, 0, len(s.budgetPauses))
	for _, p := range s.budgetPauses {
		out = append(out, p)
	}
	return out, nil
}

func (s *fakeStore) ListBotBudgetPausesByGrant(ctx context.Context, spenderUserID, llmModelID string) ([]model.BotBudgetPause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []model.BotBudgetPause{}
	for _, p := range s.budgetPauses {
		if p.SpenderID == spenderUserID && (llmModelID == "" || p.LLMModelID == llmModelID) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *fakeStore) ListBotBudgetPausesByPod(ctx context.Context, podID string) ([]model.BotBudgetPause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []model.BotBudgetPause{}
	for _, p := range s.budgetPauses {
		if p.PodID == podID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *fakeStore) ListBudgetPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.MailboxEvent
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPausedBudget {
			out = append(out, *ev)
		}
	}
	return out, nil
}

func (s *fakeStore) ResumeBudgetPausedMailbox(ctx context.Context, botID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ev := range s.mailbox[botID] {
		if ev.Status == model.MailboxPausedBudget {
			ev.Status = model.MailboxPending
			n++
		}
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// fakeSandbox: in-memory implementation of model.SandboxManager.
// ---------------------------------------------------------------------------

type fakeSandbox struct {
	mu sync.Mutex

	podStatus func() model.PodVMStatus // of PodStatus, if not nil

	cutWrite    func() // called before (or, with cutAfter, after) the content of a write is in place, which then answers with ctx's error, if any
	cutAfter    bool
	writeErr    error             // of a write, if not nil
	links       map[string]string // path -> where it leads, for exact writes
	exactWrites []string

	bashResult  model.BashResult
	bashErr     error
	onBash      func(model.BashRequest) (model.BashResult, error)
	bashCalls   []model.BashRequest
	bashStarted chan struct{}
	releaseBash chan struct{}

	manageResult string
	readFile     string
	readErr      error
	active       bool
	memoryFiles  map[string]string
	writtenFiles map[string]string
	edited       []string

	// Zero-exposure secret support (model.SecretWorkspaceAccessor).
	secretDirs       map[string]bool
	secretUnwritable map[string]bool
	secretWrites     []string

	// ReassignBotJobs (optional jobReassigner capability).
	reassignedCalls []reassignCall
	reassignedProcs []string

	beginCalls map[string]int
	endCalls   map[string]int
	exitCB     func(model.ProcessExitNotice)

	// Background shell monitors (actorMonitorSandbox + podMonitorAborter).
	monitors     map[string]model.MonitorInfo
	monitorSeq   int
	monitorCB    func(model.MonitorNotice)
	abortedCalls []abortedMonitorsCall
	onStart      func() // when set, runs at the start of StartMonitor
	onAbort      func() // when set, runs at the end of AbortPodMonitors
	onBeginTurn  func() // when set, runs at the end of BeginTurn
}

// abortedMonitorsCall records an AbortPodMonitors invocation.
type abortedMonitorsCall struct {
	podID string
	botID string
}

func newFakeSandbox() *fakeSandbox {
	return &fakeSandbox{
		memoryFiles:      map[string]string{},
		writtenFiles:     map[string]string{},
		beginCalls:       map[string]int{},
		endCalls:         map[string]int{},
		secretDirs:       map[string]bool{},
		secretUnwritable: map[string]bool{},
	}
}

func (f *fakeSandbox) EnsurePodResources(ctx context.Context, pod model.Pod) error { return nil }
func (f *fakeSandbox) RunBash(ctx context.Context, req model.BashRequest) (model.BashResult, error) {
	f.mu.Lock()
	f.bashCalls = append(f.bashCalls, req)
	if f.bashErr == nil {
		f.active = true
	}
	started := f.bashStarted
	release := f.releaseBash
	res := f.bashResult
	err := f.bashErr
	onBash := f.onBash
	f.mu.Unlock()

	if onBash != nil {
		res, err = onBash(req)
	}

	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		<-release
	}
	return res, err
}
func (f *fakeSandbox) ManageProcess(ctx context.Context, pod model.Pod, action, procID string, tailLines int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manageResult, nil
}
func (f *fakeSandbox) ReadFile(ctx context.Context, pod model.Pod, path string, startLine, endLine int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return "", f.readErr
	}
	if v, ok := f.memoryFiles[path]; ok {
		return v, nil
	}
	return f.readFile, nil
}
func (f *fakeSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.writtenFiles[path]; ok {
		return []byte(v), nil
	}
	return nil, fmt.Errorf("sandbox: read %s: %w", path, model.ErrWorkspaceNotFound)
}

// InspectSecretTarget implements model.SecretWorkspaceAccessor over writtenFiles.
func (f *fakeSandbox) InspectSecretTarget(ctx context.Context, pod model.Pod, path string) (model.SecretTargetInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.secretDirs[path] {
		return model.SecretTargetInfo{ResolvedPath: path, Exists: true, IsDir: true}, nil
	}
	if v, ok := f.writtenFiles[path]; ok {
		return model.SecretTargetInfo{
			ResolvedPath: path,
			Exists:       true,
			IsRegular:    true,
			Writable:     !f.secretUnwritable[path],
			Size:         int64(len(v)),
		}, nil
	}
	return model.SecretTargetInfo{ResolvedPath: path, Writable: true}, nil
}

// WriteSecretBytes implements model.SecretWorkspaceAccessor over writtenFiles.
func (f *fakeSandbox) WriteSecretBytes(ctx context.Context, pod model.Pod, path string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writtenFiles[path] = string(data)
	f.secretWrites = append(f.secretWrites, path)
	return nil
}
func (f *fakeSandbox) ListWorkspaceDir(ctx context.Context, pod model.Pod, dirPath string) ([]model.WorkspaceEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clean := filepath.Clean(dirPath)
	if clean != "/workspace" && !strings.HasPrefix(clean, "/workspace/") {
		return nil, fmt.Errorf("path escapes /workspace")
	}
	seen := map[string]bool{}
	var entries []model.WorkspaceEntry
	for p, v := range f.writtenFiles {
		if filepath.Dir(p) == clean && !seen[p] {
			seen[p] = true
			entries = append(entries, model.WorkspaceEntry{Name: filepath.Base(p), Path: p, Size: int64(len(v))})
		}
	}
	for p, v := range f.memoryFiles {
		if filepath.Dir(p) == clean && !seen[p] {
			seen[p] = true
			entries = append(entries, model.WorkspaceEntry{Name: filepath.Base(p), Path: p, Size: int64(len(v))})
		}
	}
	return entries, nil
}
func (f *fakeSandbox) StatWorkspaceFile(ctx context.Context, pod model.Pod, path string) (model.WorkspaceFileStat, error) {
	p, err := f.ReadWorkspaceFile(ctx, pod, path, 0)
	if err != nil {
		return model.WorkspaceFileStat{}, err
	}
	return model.WorkspaceFileStat{Path: path, IsDir: p.IsDir, Size: p.TotalSize}, nil
}
func (f *fakeSandbox) OpenWorkspaceFileRange(ctx context.Context, pod model.Pod, path string, offset, length int64) (io.ReadCloser, error) {
	p, err := f.ReadWorkspaceFile(ctx, pod, path, 0)
	if err != nil {
		return nil, err
	}
	data := p.Data
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	data = data[offset:]
	if length < int64(len(data)) {
		data = data[:length]
	}
	return io.NopCloser(strings.NewReader(string(data))), nil
}
func (f *fakeSandbox) ReadWorkspaceFile(ctx context.Context, pod model.Pod, path string, maxBytes int) (model.WorkspaceFilePreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if path == "/workspace" {
		return model.WorkspaceFilePreview{Path: path, IsDir: true}, nil
	}
	v, ok := f.writtenFiles[path]
	if !ok {
		if m, mok := f.memoryFiles[path]; mok {
			v = m
		} else {
			dirPrefix := strings.TrimRight(path, "/") + "/"
			for k := range f.writtenFiles {
				if strings.HasPrefix(k, dirPrefix) {
					return model.WorkspaceFilePreview{Path: path, IsDir: true}, nil
				}
			}
			return model.WorkspaceFilePreview{}, fmt.Errorf("sandbox: file %s not found", path)
		}
	}
	data := []byte(v)
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
	}
	return model.WorkspaceFilePreview{
		Path:      path,
		IsDir:     false,
		Data:      data,
		TotalSize: int64(len(v)),
		Truncated: int64(len(v)) > int64(len(data)),
	}, nil
}
func (f *fakeSandbox) WriteFileBytesIfActive(ctx context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active {
		return false, nil
	}
	f.writtenFiles[path] = string(data)
	return true, nil
}

// cut does write, and ends as a write that is cut does.
func (f *fakeSandbox) cut(ctx context.Context, write func() error) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	if f.cutWrite == nil {
		return write()
	}
	if !f.cutAfter {
		f.cutWrite()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return write()
	}
	if err := write(); err != nil {
		return err
	}
	f.cutWrite()
	return ctx.Err()
}
func (f *fakeSandbox) WriteFile(ctx context.Context, pod model.Pod, path, content string) error {
	return f.cut(ctx, func() error { return f.writeFile(path, content) })
}
func (f *fakeSandbox) writeFile(path, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writtenFiles[path] = content
	return nil
}
func (f *fakeSandbox) EditFile(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return f.cut(ctx, func() error { return f.editFile(path, target, replacement) })
}
func (f *fakeSandbox) editFile(path, target, replacement string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.writtenFiles[path]; ok {
		if target == "" || !strings.Contains(old, target) {
			return fmt.Errorf("sandbox: target not found in %s", path)
		}
		f.writtenFiles[path] = strings.ReplaceAll(old, target, replacement)
	}
	f.edited = append(f.edited, path)
	return nil
}
func (f *fakeSandbox) WriteFileExact(ctx context.Context, pod model.Pod, path, content string) error {
	if err := f.exact(path); err != nil {
		return err
	}
	return f.WriteFile(ctx, pod, path, content)
}
func (f *fakeSandbox) EditFileExact(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	if err := f.exact(path); err != nil {
		return err
	}
	return f.EditFile(ctx, pod, path, target, replacement)
}

// exact notes a write for exactly path, which fails if the test made path a link.
func (f *fakeSandbox) exact(path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exactWrites = append(f.exactWrites, path)
	if to := f.links[path]; to != "" {
		return fmt.Errorf("sandbox: write %s failed (exit 1): it leads to %s", path, to)
	}
	return nil
}
func (f *fakeSandbox) ReadRawFileIfActive(ctx context.Context, pod model.Pod, path string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active {
		return "", false, nil
	}
	return f.memoryFiles[path], true, nil
}
func (f *fakeSandbox) ListPodSkillFilesIfActive(ctx context.Context, pod model.Pod, botName string) ([]model.SkillFileEntry, bool, error) {
	return nil, false, nil
}
func (f *fakeSandbox) PodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	if f.podStatus != nil {
		return f.podStatus(), nil
	}
	return model.PodVMStatus{}, nil
}
func (f *fakeSandbox) PodTop(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{}, nil
}
func (f *fakeSandbox) ListPodBinaries(ctx context.Context, pod model.Pod, wake bool) (model.PodBinariesResponse, error) {
	return model.PodBinariesResponse{
		PodID:     pod.ID,
		PathDirs:  []model.PodPathDir{},
		MiseTools: []model.PodMiseTool{},
		Binaries:  []model.PodBinary{},
	}, nil
}
func (f *fakeSandbox) ApplyPodLimits(ctx context.Context, pod model.Pod) error { return nil }
func (f *fakeSandbox) ChangePodLimits(ctx context.Context, pod model.Pod, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	return save(ctx)
}
func (f *fakeSandbox) ApplyPodFirewall(ctx context.Context, pod model.Pod) (bool, bool, error) {
	return false, false, nil
}
func (f *fakeSandbox) PodFirewallTakenBack(context.Context, model.Pod, *model.PodEgressPolicy) (bool, error) {
	return false, nil
}
func (f *fakeSandbox) KillPodPID(ctx context.Context, pod model.Pod, pid int, signal string) error {
	return nil
}
func (f *fakeSandbox) ResetPodVM(ctx context.Context, pod model.Pod) error { return nil }
func (f *fakeSandbox) RemovePodResources(ctx context.Context, pod model.Pod, removeVolume bool) error {
	return nil
}
func (f *fakeSandbox) RenameBotWorkspace(ctx context.Context, pod model.Pod, oldName, newName string) error {
	return nil
}
func (f *fakeSandbox) ExportWorkspace7z(ctx context.Context, pod model.Pod, _ []byte, dst io.Writer) error {
	return nil
}
func (f *fakeSandbox) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, _ func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	return nil
}
func (f *fakeSandbox) WriteWorkspaceFile(ctx context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if src == nil {
		f.writtenFiles[path] = ""
		return 0, nil
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	f.writtenFiles[path] = string(b)
	return int64(len(b)), nil
}
func (f *fakeSandbox) DeleteWorkspacePaths(ctx context.Context, pod model.Pod, paths []string) ([]string, error) {
	return paths, nil
}
func (f *fakeSandbox) RenameWorkspacePath(ctx context.Context, pod model.Pod, srcPath, newName string) (string, error) {
	return filepath.Join(filepath.Dir(srcPath), newName), nil
}
func (f *fakeSandbox) MoveWorkspacePaths(ctx context.Context, pod model.Pod, paths []string, destDir string) ([]model.WorkspaceMovedItem, error) {
	out := make([]model.WorkspaceMovedItem, 0, len(paths))
	for _, p := range paths {
		out = append(out, model.WorkspaceMovedItem{From: p, To: filepath.Join(destDir, filepath.Base(p))})
	}
	return out, nil
}

type reassignCall struct {
	podKeyOrID string
	fromBotID  string
	toBotID    string
	only       []string
}

// ReassignBotJobs implements the optional jobReassigner capability used by the
// Engine to hand a task's background jobs to its parent on close.
func (f *fakeSandbox) ReassignBotJobs(podKeyOrID, fromBotID, toBotID string, only ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reassignedCalls = append(f.reassignedCalls, reassignCall{podKeyOrID, fromBotID, toBotID, only})
	return append([]string(nil), f.reassignedProcs...)
}

func (f *fakeSandbox) BeginTurn(podID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beginCalls[podID]++
	if onBegin := f.onBeginTurn; onBegin != nil {
		f.mu.Unlock()
		onBegin()
		f.mu.Lock()
	}
}
func (f *fakeSandbox) EndTurn(podID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endCalls[podID]++
}
func (f *fakeSandbox) SetExitCallback(fn func(model.ProcessExitNotice)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exitCB = fn
}
func (f *fakeSandbox) SetVMStatusCallback(fn func(model.PodVMStatus)) {}
func (f *fakeSandbox) StartReaper(ctx context.Context)                {}

// monitor support (actorMonitorSandbox + podMonitorAborter).
func (f *fakeSandbox) StartMonitor(_ context.Context, req model.MonitorRequest) (model.MonitorInfo, error) {
	f.mu.Lock()
	if onStart := f.onStart; onStart != nil {
		f.mu.Unlock()
		onStart()
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	if f.monitors == nil {
		f.monitors = map[string]model.MonitorInfo{}
	}
	f.monitorSeq++
	id := fmt.Sprintf("m%d", f.monitorSeq)
	info := model.MonitorInfo{
		MonitorID:      id,
		PodID:          req.Pod.ID,
		PodSlug:        req.Pod.Slug,
		BotID:          req.BotID,
		Description:    req.Description,
		Command:        req.Command,
		Cwd:            req.Cwd,
		Persistent:     req.Persistent,
		TimeoutSeconds: req.TimeoutSeconds,
		StartedAt:      time.Now(),
	}
	f.monitors[id] = info
	return info, nil
}
func (f *fakeSandbox) StopMonitor(_ context.Context, _ model.Pod, monitorID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.monitors[monitorID]
	if ok {
		delete(f.monitors, monitorID)
	}
	return ok, nil
}
func (f *fakeSandbox) ListMonitors(_ context.Context, _ model.Pod, botID string) ([]model.MonitorInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.MonitorInfo
	for _, m := range f.monitors {
		if botID == "" || m.BotID == botID {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MonitorID < out[j].MonitorID })
	return out, nil
}
func (f *fakeSandbox) SetMonitorCallback(cb func(model.MonitorNotice)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.monitorCB = cb
}
func (f *fakeSandbox) AbortPodMonitors(pod model.Pod, botID string) {
	f.mu.Lock()
	onAbort := f.onAbort
	defer func() {
		f.mu.Unlock()
		if onAbort != nil {
			onAbort()
		}
	}()
	for id, m := range f.monitors {
		if botID == "" || m.BotID == botID {
			delete(f.monitors, id)
		}
	}
	f.abortedCalls = append(f.abortedCalls, abortedMonitorsCall{pod.ID, botID})
}

func (f *fakeSandbox) beginTurnCount(podID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.beginCalls[podID]
}

func (f *fakeSandbox) endTurnCount(podID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.endCalls[podID]
}

// ---------------------------------------------------------------------------
// fakeLLM: scripted model.LLMClient.
// ---------------------------------------------------------------------------

type fakeLLM struct {
	mu sync.Mutex

	byModel   map[string][]model.ChatResponse
	requests  []model.ChatRequest
	deltas    []model.StreamDelta
	blocking  bool
	started   chan struct{}
	onCall    func(call int, req model.ChatRequest)
	respond   func(req model.ChatRequest) (model.ChatResponse, bool)
	callCount int
	err       error
	errs      []error // scripted per-call errors, consumed in order

	// Task metadata inference (P3, async) requests are routed to their own
	// queue so they never consume scripted turn responses, callCount, errs or
	// onCall numbering. metaRequests records them; metaResponses scripts
	// replies (an empty queue answers "" so nothing is stored); metaHook, when
	// set, runs before replying (e.g. to block until a test releases it).
	metaRequests  []model.ChatRequest
	metaResponses []model.ChatResponse
	metaHook      func(ctx context.Context, req model.ChatRequest) error
}

func isTaskMetadataRequest(req model.ChatRequest) bool {
	return len(req.Messages) > 0 && req.Messages[0].Role == "system" && req.Messages[0].Content == taskMetadataSystemPrompt
}

func (f *fakeLLM) metaRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.metaRequests)
}

func (f *fakeLLM) completeMeta(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	f.mu.Lock()
	f.metaRequests = append(f.metaRequests, req)
	hook := f.metaHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return model.ChatResponse{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.metaResponses) == 0 {
		return model.ChatResponse{}, nil
	}
	resp := f.metaResponses[0]
	f.metaResponses = f.metaResponses[1:]
	return resp, nil
}

func newFakeLLM() *fakeLLM {
	return &fakeLLM{byModel: map[string][]model.ChatResponse{}}
}

func (f *fakeLLM) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	if isTaskMetadataRequest(req) {
		return f.completeMeta(ctx, req)
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.callCount++
	callNum := f.callCount
	onCall := f.onCall
	deltas := append([]model.StreamDelta(nil), f.deltas...)
	blocking := f.blocking
	started := f.started
	injectedErr := f.err
	if len(f.errs) > 0 {
		injectedErr = f.errs[0]
		f.errs = f.errs[1:]
	}
	f.mu.Unlock()

	if onCall != nil {
		onCall(callNum, req)
	}

	if injectedErr != nil {
		return model.ChatResponse{}, injectedErr
	}

	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if blocking {
		<-ctx.Done()
		return model.ChatResponse{}, ctx.Err()
	}
	for _, d := range deltas {
		onDelta(d)
	}

	f.mu.Lock()
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		if resp, ok := respond(req); ok {
			return resp, nil
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.byModel[req.Model]
	if len(q) == 0 {
		return model.ChatResponse{Content: "done"}, nil
	}
	resp := q[0]
	f.byModel[req.Model] = q[1:]
	return resp, nil
}

func (f *fakeLLM) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callCount
}

func (f *fakeLLM) requestsFor(modelName string) []model.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.ChatRequest
	for _, r := range f.requests {
		if r.Model == modelName {
			out = append(out, r)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// fakeSearcher / fakeFetcher / fakeSkills / fakeBlobs / fakeCompactor.
// ---------------------------------------------------------------------------

type fakeSearcher struct {
	enabled bool
	results []model.SearchResult
	err     error
}

func (f *fakeSearcher) Enabled() bool { return f.enabled }
func (f *fakeSearcher) Search(ctx context.Context, query, categories, timeRange string, limit int) ([]model.SearchResult, error) {
	return f.results, f.err
}

type fakeFetcher struct {
	result model.FetchResult
	err    error
}

func (f *fakeFetcher) Fetch(ctx context.Context, rawURL, format string, maxChars, offset int) (model.FetchResult, error) {
	return f.result, f.err
}

type fakeSkills struct {
	skills []model.SkillMeta
	index  string
}

func (f *fakeSkills) ResolveForBot(ctx context.Context, pod model.Pod, bot model.Bot) ([]model.SkillMeta, error) {
	return f.skills, nil
}
func (f *fakeSkills) ListAll(ctx context.Context, pod *model.Pod, bot *model.Bot) ([]model.SkillMeta, error) {
	return f.skills, nil
}
func (f *fakeSkills) FormatSkillsIndex(skills []model.SkillMeta) string { return f.index }
func (f *fakeSkills) InstallFromGit(ctx context.Context, req model.InstallSkillRequest, pod *model.Pod) (model.SkillSource, error) {
	return model.SkillSource{}, nil
}
func (f *fakeSkills) UpdateSource(ctx context.Context, sourceID string) (model.SkillSource, error) {
	return model.SkillSource{}, nil
}
func (f *fakeSkills) RemoveSource(ctx context.Context, sourceID string) error { return nil }

type fakeBlobs struct {
	mu        sync.Mutex
	threshold int
	blobs     map[string]string
	nextID    int
	spills    int
}

func newFakeBlobs() *fakeBlobs {
	return &fakeBlobs{blobs: map[string]string{}}
}

func (f *fakeBlobs) MaybeSpill(podID, output string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.threshold > 0 && len(output) > f.threshold {
		f.nextID++
		id := fmt.Sprintf("blob-%d", f.nextID)
		f.blobs[podID+"/"+id] = output
		f.spills++
		head := output
		if len(head) > 40 {
			head = head[:40]
		}
		tail := output
		if len(tail) > 40 {
			tail = tail[len(tail)-40:]
		}
		return head + "\n...\n" + tail + fmt.Sprintf("\n[blob /data/blobs/%s/%s]", podID, id), id, nil
	}
	return output, "", nil
}

func (f *fakeBlobs) ReadBlob(podID, blobID string, startLine, endLine int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.blobs[podID+"/"+blobID]; ok {
		return v, nil
	}
	return "", fmt.Errorf("blob %q not found for pod %q", blobID, podID)
}

func (f *fakeBlobs) spillCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spills
}

type fakeCompactor struct {
	mu              sync.Mutex
	shouldCompact   bool
	compactCalls    int
	onCompact       func(ctx context.Context) // when set, runs at the start of Compact
	compactNowCalls int
	compactNowNil   bool
	compactNowErr   error
	usage           []recordedUsage
	lastOverhead    model.PromptOverhead
	// usageOverheads is the overhead of every ContextUsage/CompactionCheck
	// measurement, in order; checkCalls counts CompactionCheck calls.
	usageOverheads  []model.PromptOverhead
	checkCalls      int
	lastCheckRecent []model.Message
}

func (f *fakeCompactor) EstimateTokens(text string) int { return len(text) / 4 }

type recordedUsage struct {
	botID        string
	checkpointID string
	promptTokens int
	throughSeq   int64
}

func (f *fakeCompactor) RecordPromptUsage(botID, checkpointID string, promptTokens int, throughSeq int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage = append(f.usage, recordedUsage{botID, checkpointID, promptTokens, throughSeq})
}

func (f *fakeCompactor) recordedUsage() []recordedUsage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedUsage(nil), f.usage...)
}
func (f *fakeCompactor) ShouldCompact(bot model.Bot, cp *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastOverhead = overhead
	return f.shouldCompact
}
func (f *fakeCompactor) ContextUsage(bot model.Bot, cp *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) model.ContextUsage {
	f.mu.Lock()
	f.usageOverheads = append(f.usageOverheads, overhead)
	f.mu.Unlock()
	tokens := f.EstimateTokens(systemPrefix)
	if cp != nil {
		tokens += f.EstimateTokens(cp.SummaryMarkdown)
	}
	for _, m := range recent {
		tokens += f.EstimateTokens(m.Content)
	}
	window := bot.ContextWindow
	if window <= 0 {
		window = 32768
	}
	return model.ContextUsage{Tokens: tokens, Window: window, CompactAt: window * 3 / 4}
}
func (f *fakeCompactor) CompactionCheck(bot model.Bot, cp *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) (model.ContextUsage, bool) {
	f.mu.Lock()
	f.checkCalls++
	f.lastCheckRecent = append([]model.Message(nil), recent...)
	f.mu.Unlock()
	u := f.ContextUsage(bot, cp, recent, systemPrefix, overhead)
	return u, f.ShouldCompact(bot, cp, recent, systemPrefix, overhead)
}
func (f *fakeCompactor) Compact(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string, overhead model.PromptOverhead) (*model.Checkpoint, error) {
	f.mu.Lock()
	f.compactCalls++
	onCompact := f.onCompact
	f.mu.Unlock()
	if onCompact != nil {
		onCompact(ctx)
	}
	return &model.Checkpoint{ID: "cp-1", BotID: bot.ID, CoveredThroughSeq: 0, SummaryMarkdown: "compact summary", TokenEstimate: 10, CreatedAt: time.Now()}, nil
}
func (f *fakeCompactor) CompactNow(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string) (*model.Checkpoint, error) {
	f.mu.Lock()
	f.compactNowCalls++
	isNil := f.compactNowNil
	err := f.compactNowErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if isNil {
		return nil, nil
	}
	return &model.Checkpoint{ID: "cp-manual", BotID: bot.ID, CoveredThroughSeq: 2, SummaryMarkdown: "manual compact summary", TokenEstimate: 12, CreatedAt: time.Now()}, nil
}
func (f *fakeCompactor) BuildPromptMessages(systemPrefix string, cp *model.Checkpoint, recent []model.Message) []model.ChatMessage {
	out := []model.ChatMessage{{Role: "system", Content: systemPrefix}}
	if cp != nil {
		out = append(out, model.ChatMessage{Role: "system", Content: "Checkpoint: " + cp.SummaryMarkdown})
	}
	for _, m := range recent {
		content := m.Content
		if m.EventType == model.EventBotMessage {
			crossPod := m.SenderPodID != "" && m.PodID != "" && m.SenderPodID != m.PodID
			content = model.FormatBotMessagePrompt(m.Sender, m.SenderPodSlug, crossPod, content)
		} else if m.EventType == model.EventTaskEvent {
			content = model.FormatTaskEventContent(m.Content)
		}
		out = append(out, model.ChatMessage{Role: m.Role, Content: content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID})
	}
	return out
}
