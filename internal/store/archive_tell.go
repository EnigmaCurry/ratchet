package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// cutWork is what an archive cuts off that someone waits for.
type cutWork struct {
	requests []model.BashApprovalRequester // of other bots: who asked, and on which chain
	tasks    []model.Bot                   // that would end by themselves, and now have nothing left to go on with
}

// findCutWork reads the events that dropQueuedEvents is about to drop. An event whose
// payload cannot be read does not keep the bot from being archived: its sender is not told.
func (s *SQLiteStore) findCutWork(ctx context.Context, tx *sql.Tx, bot model.Bot, encrypted bool) (work cutWork, err error) {
	family := map[string]model.Bot{bot.ID: bot}
	if err := scanRows(ctx, tx, func(rows *sql.Rows) error {
		var task model.Bot
		err := s.scanBot(rows, &task)
		family[task.ID] = task
		return err
	}, `SELECT `+botSelect()+` FROM bots WHERE bots.parent_bot_id = ?`, bot.ID); err != nil {
		return work, err
	}
	var events []model.MailboxEvent
	if err := scanRows(ctx, tx, func(rows *sql.Rows) error {
		var ev model.MailboxEvent
		err := scanMailbox(rows, &ev)
		events = append(events, ev)
		return err
	}, `SELECT `+mailboxColumns+` FROM mailbox_events WHERE status IN (?, ?, ?, ?, ?) AND bot_id IN (SELECT id FROM bots WHERE id = ? OR parent_bot_id = ?) ORDER BY created_at, rowid`,
		model.MailboxPending, model.MailboxProcessing, model.MailboxPausedHopLimit, model.MailboxPausedBudget, model.MailboxAdmitting, bot.ID, bot.ID); err != nil || len(events) == 0 {
		return work, err
	}
	_, dek, err := s.resolveDEK(bot.PodID, encrypted)
	if err != nil {
		return work, err
	}
	defer vault.ZeroBytes(dek)

	told, cut := map[string]bool{}, map[string]bool{}
	add := func(r model.BashApprovalRequester) {
		if _, own := family[r.BotID]; r.BotID != "" && !own && !told[r.BotID+" "+r.TaskID] {
			told[r.BotID+" "+r.TaskID] = true
			work.requests = append(work.requests, r)
		}
	}
	for _, ev := range events {
		if ev.Status == model.MailboxPausedHopLimit {
			// It has a hop more than the turn that asked, and one too many. The answer is no
			// further hop: like the notice of a restart, it has that of the turn.
			ev.HopCount--
		}
		if t := family[ev.BotID]; t.IsOneOffTask() && t.IsBotStartedTask() && t.TaskStatus == model.TaskStatusOpen && !cut[t.ID] {
			cut[t.ID] = true
			work.tasks = append(work.tasks, t)
			add(model.BashApprovalRequester{BotID: t.TaskRequesterBotID, TaskID: t.TaskRequesterTaskID, ChainID: t.TaskRequesterChainID, Hop: t.TaskRequesterHop})
		}
		if err := decryptMailboxPayload(&ev, dek, bot.PodID); err != nil {
			continue
		}
		var p struct { // of actor.inboxPayload
			Content           string                       `json:"content"`
			SenderBotID       string                       `json:"sender_bot_id"`
			SenderTaskID      string                       `json:"sender_task_id"`
			ApprovalRequester *model.BashApprovalRequester `json:"approval_requester"`
			OriginRequester   *model.BashApprovalRequester `json:"origin_requester"`
		}
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		switch ev.EventType {
		case model.EventBotMessage:
			add(model.BashApprovalRequester{BotID: p.SenderBotID, TaskID: p.SenderTaskID, ChainID: ev.ChainID, Hop: ev.HopCount})
		case model.EventTaskEvent: // the bot was to pass a result on
			var te model.TaskEventPayload
			if json.Unmarshal([]byte(p.Content), &te) == nil {
				add(model.BashApprovalRequester{BotID: te.RequesterBotID, TaskID: te.RequesterTaskID, ChainID: ev.ChainID, Hop: ev.HopCount})
			}
		}
		for _, r := range []*model.BashApprovalRequester{p.ApprovalRequester, p.OriginRequester} {
			if r != nil {
				add(*r)
			}
		}
	}
	return work, nil
}

// tellRequesters puts a note in the log of each bot that waits for something of bot, which
// is archived (and was called name), and queues it, so that the bot goes on. It returns the
// notes. The log is that of the task that asked, if it is still open. A bot that is gone or
// archived itself is not told, nor one of a locked Pod, where nothing can be stored.
func (s *SQLiteStore) tellRequesters(ctx context.Context, tx *sql.Tx, bot model.Bot, name, podSlug string, requests []model.BashApprovalRequester) ([]model.Message, error) {
	var notes []model.Message
	told := map[string]bool{}
	for _, r := range requests {
		var botID, podID, slug string
		var encrypted, paused bool
		err := tx.QueryRowContext(ctx, `SELECT b.id, p.id, p.slug, p.encrypted, EXISTS (SELECT 1 FROM bot_budget_pauses x WHERE x.bot_id = b.id)
			FROM bots b JOIN pods p ON p.id = b.pod_id
			WHERE b.archived = 0 AND (b.id = ?1 OR b.id = ?2 AND b.parent_bot_id = ?1 AND b.task_status = ?3)
			ORDER BY b.id = ?1 LIMIT 1`, r.BotID, r.TaskID, model.TaskStatusOpen).Scan(&botID, &podID, &slug, &encrypted, &paused)
		if errors.Is(err, sql.ErrNoRows) || told[botID] {
			continue
		} else if err != nil {
			return nil, err
		}
		told[botID] = true
		encFlag, dek, err := s.resolveDEK(podID, encrypted)
		if errors.Is(err, model.ErrPodLocked) {
			log.Printf("ratchet [WARN] store: a bot of the locked Pod %s waits for a bot that was archived, and is not told", slug)
			continue
		} else if err != nil {
			return nil, err
		}
		address := name
		if podID != bot.PodID {
			address = podSlug + "/" + name
		}
		note := model.BotArchivedNote(botID, podID, slug, address, nowUTC())
		note.ChainID, note.HopCount = r.ChainID, r.Hop
		saved, err := s.insertWithEvent(ctx, tx, note, paused, encFlag, dek)
		vault.ZeroBytes(dek)
		if err != nil {
			return nil, err
		}
		notes = append(notes, saved)
	}
	return notes, nil
}

// insertWithEvent stores a message and the event that has its bot act on it.
func (s *SQLiteStore) insertWithEvent(ctx context.Context, tx *sql.Tx, msg model.Message, paused, encFlag bool, dek []byte) (model.Message, error) {
	saved, err := insertMessage(ctx, tx, msg, encFlag, dek)
	if err != nil {
		return saved, err
	}
	raw, err := json.Marshal(map[string]any{"content": msg.Content, "sender": msg.Sender, "already_appended": true, "message_seq": saved.Seq})
	if err != nil {
		return saved, err
	}
	payload := string(raw)
	if encFlag {
		if payload, err = vault.SealPodText(dek, msg.PodID, "mailbox.payload", payload); err != nil {
			return saved, err
		}
	}
	status := model.MailboxPending
	if paused {
		status = model.MailboxPausedBudget
	}
	return saved, insertEvent(ctx, tx, model.MailboxEvent{ID: newUUID(), BotID: msg.BotID, PodID: msg.PodID, EventType: msg.EventType,
		ChainID: msg.ChainID, HopCount: msg.HopCount, Status: status, CreatedAt: msg.CreatedAt}, payload)
}

// closeCutTasks closes tasks that an archive has cut off, and shows that in their logs and
// in that of their bot. It returns what it stored there.
func (s *SQLiteStore) closeCutTasks(ctx context.Context, tx *sql.Tx, tasks []model.Bot, encrypted bool) ([]model.Message, error) {
	var notes []model.Message
	for _, t := range tasks {
		result, err := s.sealTaskTextField(t.PodID, encrypted, taskResultScope, model.ArchivedTaskResult, "")
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET task_status = ?, task_closed_at = ?, task_result = ? WHERE id = ?`,
			model.TaskStatusClosed, toNanos(nowUTC()), result, t.ID); err != nil {
			return nil, err
		}
		payload := model.TaskEventPayload{Action: model.TaskActionClosed, TaskID: t.ID, TaskTitle: strings.TrimSpace(t.TaskTitle), TaskMode: t.EffectiveTaskMode(), Summary: model.ArchivedTaskResult}
		if err := scanRows(ctx, tx, func(rows *sql.Rows) error {
			var id string
			err := rows.Scan(&id)
			payload.CancelledTimers = append(payload.CancelledTimers, id)
			return err
		}, `DELETE FROM schedules WHERE bot_id = ? AND enabled = 1 RETURNING id`, t.ID); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		for _, id := range []string{t.ID, t.ParentBotID} {
			note, err := s.insertNote(ctx, tx, model.Message{BotID: id, PodID: t.PodID, Role: "user", EventType: model.EventTaskEvent,
				Sender: "task:" + t.ID, Content: string(raw), CreatedAt: nowUTC()}, encrypted)
			if err != nil {
				return nil, err
			}
			notes = append(notes, note)
		}
	}
	return notes, nil
}

// scanRows calls scan for each row of a query, and has closed it when it returns.
func scanRows(ctx context.Context, tx *sql.Tx, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
