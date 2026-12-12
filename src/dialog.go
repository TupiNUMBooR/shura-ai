package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"slices"
	"strings"
	"time"

	logger "github.com/tupinumboor/go-logger"
)

const (
	noCredits             = "Кредиты закончились. Пополни баланс, чтобы продолжить."
	aiUnavailable         = "Не получилось ответить. Попробуй ещё раз. Если ошибка повторяется, сделай /reset"
	unsupportedAttachment = "Не смогла обработать вложение. Попробуй отправить его в другом формате."
	unsupportedVideo      = "Видео я пока не смотрю. Кинь скрин или опиши, что там, — разберёмся 💜"
)

type chatState struct {
	id, user, dialog, retryAt int64
	external                  string
	armed, noCreditNotice     bool
	failures                  int
}

type preparation struct {
	Text               string       `json:"text"`
	Attachments        []attachment `json:"attachments"`
	Images             []imageFile  `json:"images,omitempty"`
	Transcripts        int          `json:"transcripts,omitempty"`
	Next               int          `json:"next"`
	Failures           int          `json:"failures"`
	Seen               bool         `json:"seen"`
	AttachmentNotified bool         `json:"attachment_notified,omitempty"`
}

type imageFile struct {
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expires_at"`
	Part      string `json:"part,omitempty"`
}

func (a *app) runChat(ctx context.Context, key string) error {
	for ctx.Err() == nil {
		var c chatState
		err := a.db.QueryRowContext(ctx, `SELECT id,user_id,dialog_no,external_id,armed,
			no_credit_notice,ai_failures,retry_at FROM chats WHERE id=?`, key).
			Scan(&c.id, &c.user, &c.dialog, &c.external, &c.armed, &c.noCreditNotice, &c.failures, &c.retryAt)
		if err != nil {
			return err
		}
		didWork, err := a.consumeMessage(ctx, c)
		if err != nil {
			return err
		}
		if didWork {
			continue
		}
		if !c.armed || c.retryAt > now() {
			return nil
		}
		didWork, err = a.advanceDialog(ctx, c)
		if err != nil || !didWork {
			return err
		}
	}
	return ctx.Err()
}

func (a *app) consumeMessage(ctx context.Context, c chatState) (bool, error) {
	var id int64
	var raw []byte
	var wakesAI bool
	err := a.db.QueryRowContext(ctx, `SELECT id,raw_json,wakes_ai FROM messenger_inbox WHERE chat_id=?
		AND processed_at IS NULL AND event_type='message_received' ORDER BY id LIMIT 1`, c.id).Scan(&id, &raw, &wakesAI)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var e event
	if err := json.Unmarshal(raw, &e); err != nil {
		return false, err
	}
	command := strings.TrimSpace(e.Text)
	attachmentNotice := ""
	if slices.Contains(e.AttachmentErrors, "too_large") {
		attachmentNotice = "Вложение слишком большое. Попробуй отправить файл поменьше."
	} else if len(e.AttachmentErrors) != 0 {
		attachmentNotice = "Не смогла загрузить вложение. Попробуй отправить его ещё раз."
	}
	err = a.transact(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE messenger_inbox SET processed_at=? WHERE id=?", now(), id); err != nil {
			return err
		}
		attachments := e.Attachments[:0]
		for _, file := range e.Attachments {
			mediaType, _, _ := mime.ParseMediaType(file.ContentType)
			if !strings.HasPrefix(mediaType, "video/") {
				attachments = append(attachments, file)
				continue
			}
			if _, err := tx.Exec(`UPDATE messenger_inbox SET files_json=json_remove(files_json,'$.'||json_quote(?))
				WHERE id=?`, file.Part, id); err != nil {
				return err
			}
			attachmentNotice = unsupportedVideo
		}
		e.Attachments = attachments
		if attachmentNotice != "" {
			if err := say(tx, c.id, attachmentNotice); err != nil {
				return err
			}
		}
		if strings.HasPrefix(command, "/") {
			return a.command(tx, c, e, command)
		}
		if command == "" && len(e.Attachments) == 0 {
			return nil
		}
		prep, err := json.Marshal(preparation{
			Text: e.Text, Attachments: e.Attachments, AttachmentNotified: attachmentNotice != "",
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO ai_input(chat_id,dialog_no,source_inbox_id,role,state,prep_json,created_at)
			VALUES(?,?,?,'user','preparing',?,?) ON CONFLICT(source_inbox_id) DO NOTHING`,
			c.id, c.dialog, id, string(prep), now()); err != nil {
			return err
		}
		if !wakesAI {
			current, err := balance(tx, c.user)
			if err != nil || current > 0 || c.noCreditNotice {
				return err
			}
			if _, err := tx.Exec("UPDATE chats SET no_credit_notice=1 WHERE id=?", c.id); err != nil {
				return err
			}
			return say(tx, c.id, noCredits)
		}
		_, err = tx.Exec("UPDATE chats SET armed=1,no_credit_notice=0 WHERE id=?", c.id)
		return err
	})
	if err == nil {
		a.notify()
	}
	return true, err
}

func (a *app) command(tx *sql.Tx, c chatState, e event, command string) error {
	switch {
	case command == "/reset":
		stamp := now()
		if _, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,cost_nano,created_at)
			SELECT ?, 'ai_abandoned', printf('%d/%d',?,?), 0, sum(cost_nano), ? FROM ai_input
			WHERE chat_id=? AND dialog_no=? AND state IN ('preparing','ready') HAVING sum(cost_nano)>0`,
			c.user, c.id, c.dialog, stamp, c.id, c.dialog); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE dialogs SET closed_at=? WHERE chat_id=? AND dialog_no=?", stamp, c.id, c.dialog); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO dialogs(chat_id,dialog_no,created_at) VALUES(?,?,?)", c.id, c.dialog+1, stamp); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE chats SET dialog_no=dialog_no+1,armed=0,no_credit_notice=0,
			ai_failures=0,retry_at=0,generating_at=NULL WHERE id=?`, c.id); err != nil {
			return err
		}
		logger.Info("Dialog reset for user %s", e.UserID)
		return say(tx, c.id, "Начали новый диалог 💜")
	case command == "/start" || command == "/help":
		credits, err := balance(tx, c.user)
		if err != nil {
			return err
		}
		return say(tx, c.id, fmt.Sprintf("Привет! Я Шура 💜\n\nТвоя ИИ-помощница. Могу отвечать на вопросы, разбирать задачи и помогать с идеями. Могу искать в интернете по запросу. Ответ с веб-поиском расходует больше кредитов.\n\nБаланс: %d кредитов\n\n/start или /help — справка\n/buy — купить кредиты\n/balance — мой баланс\n/reset — начать новый диалог\n/support — обращение в поддержку", credits))
	case command == "/balance":
		credits, err := balance(tx, c.user)
		if err != nil {
			return err
		}
		return say(tx, c.id, fmt.Sprintf("💜 Твой баланс: %d кредитов", credits))
	case command == "/buy":
		if !a.cfg.shop {
			return say(tx, c.id, shopClosed)
		}
		credits, err := balance(tx, c.user)
		if err != nil {
			return err
		}
		message := outgoingMessage{
			Text: fmt.Sprintf("Пополнить баланс 💜\n\nТвой баланс: %d кредитов\n\nВыбери пакет кредитов:", credits),
		}
		for _, p := range a.packages {
			message.Buttons = append(message.Buttons, []button{{
				Type: "action", Text: fmt.Sprintf("%d кредитов · %d ₽", p.Credits, p.Rubles),
				Payload: fmt.Sprintf("buy:%d", p.Credits),
			}})
		}
		return enqueue(tx, c.id, message)
	case strings.Fields(command)[0] == "/support":
		request := strings.TrimSpace(strings.TrimPrefix(command, "/support"))
		if request == "" {
			return say(tx, c.id, "Чтобы написать в поддержку, отправь /support и текст обращения.\nНапример: /support Не получается оплатить кредиты")
		}
		fmt.Fprintf(os.Stderr, "[%s] [ALERT] Support request user=%s event=%s %q\n",
			time.Now().UTC().Format(time.RFC3339), e.UserID, e.EventID, request)
		return say(tx, c.id, "Спасибо! Мы прочтём твоё обращение 💜")
	default:
		return say(tx, c.id, "Нет такой команды. Используй /help.")
	}
}

func (a *app) advanceDialog(ctx context.Context, c chatState) (bool, error) {
	hasCredits, err := a.hasCredits(ctx, c.user)
	if err != nil {
		return false, err
	}
	if !hasCredits {
		err := a.transact(ctx, func(tx *sql.Tx) error {
			if _, err := tx.Exec("UPDATE chats SET armed=0,no_credit_notice=1 WHERE id=?", c.id); err != nil {
				return err
			}
			if c.noCreditNotice {
				return nil
			}
			return say(tx, c.id, noCredits)
		})
		a.notify()
		return false, err
	}
	var id, source int64
	var raw []byte
	err = a.db.QueryRowContext(ctx, `SELECT id,source_inbox_id,prep_json FROM ai_input
		WHERE chat_id=? AND dialog_no=? AND state='preparing' ORDER BY id LIMIT 1`,
		c.id, c.dialog).Scan(&id, &source, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return a.generate(ctx, c)
	}
	if err != nil {
		return false, err
	}
	var prep preparation
	if err := json.Unmarshal(raw, &prep); err != nil {
		return false, err
	}
	pending, err := a.hasIncoming(ctx, c.id)
	if err != nil || pending {
		return pending, err
	}
	if !prep.Seen {
		a.chatAction(ctx, c.external, "seen")
		prep.Seen = true
		return true, a.savePreparation(ctx, id, prep, "", nil)
	}
	if prep.Next < len(prep.Attachments) {
		return a.prepareFile(ctx, c, id, source, prep)
	}
	var content any = prep.Text
	if len(prep.Images) != 0 {
		items := make([]map[string]string, 0, len(prep.Images)+1)
		if strings.TrimSpace(prep.Text) != "" {
			items = append(items, map[string]string{"type": "input_text", "text": prep.Text})
		}
		for _, image := range prep.Images {
			items = append(items, map[string]string{"type": "input_image", "file_id": image.ID, "detail": "auto"})
		}
		content = items
	}
	if len(prep.Images) == 0 && strings.TrimSpace(prep.Text) == "" {
		return true, a.transact(ctx, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,cost_nano,created_at)
				SELECT ?, 'ai_abandoned', printf('empty/%d',id), 0, cost_nano, ? FROM ai_input WHERE id=? AND cost_nano>0`,
				c.user, now(), id); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE ai_input SET state='skipped' WHERE id=?", id)
			return err
		})
	}
	input, err := json.Marshal([]any{map[string]any{"role": "user", "content": content}})
	if err != nil {
		return false, err
	}
	_, err = a.db.ExecContext(ctx, "UPDATE ai_input SET input_json=?,state='ready' WHERE id=?", input, id)
	return true, err
}

func (a *app) hasIncoming(ctx context.Context, chat int64) (bool, error) {
	var pending bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messenger_inbox
		WHERE chat_id=? AND processed_at IS NULL AND event_type='message_received')`, chat).Scan(&pending)
	return pending, err
}

type transcription struct {
	text string
	cost int64
}

func (a *app) savePreparation(ctx context.Context, id int64, prep preparation, skippedPart string, transcript *transcription) error {
	notify := skippedPart != "" && !prep.AttachmentNotified
	if skippedPart != "" {
		prep.AttachmentNotified = true
	}
	raw, err := json.Marshal(prep)
	if err != nil {
		return err
	}
	return a.transact(ctx, func(tx *sql.Tx) error {
		var chat int64
		if err := tx.QueryRow("UPDATE ai_input SET prep_json=? WHERE id=? RETURNING chat_id",
			string(raw), id).Scan(&chat); err != nil {
			return err
		}
		if skippedPart != "" {
			if err := removeInboxAttachment(tx, id, skippedPart); err != nil {
				return err
			}
		}
		if notify {
			return say(tx, chat, unsupportedAttachment)
		}
		if transcript == nil {
			return nil
		}
		credits := a.creditsForCost(transcript.cost)
		entry, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,cost_nano,created_at)
			SELECT user_id,'transcription',?,?,?,? FROM chats WHERE id=?
			ON CONFLICT(kind,source_key) DO NOTHING`,
			fmt.Sprintf("%d/%d", id, prep.Next-1), -credits, transcript.cost, now(), chat)
		if err != nil {
			return err
		}
		inserted, err := entry.RowsAffected()
		if err != nil || inserted == 0 {
			return err
		}
		message := "🎙️ Не расслышала голосовое."
		if transcript.text != "" {
			message = "🎙️ Я услышала:\n\n«" + transcript.text + "»"
		}
		if a.cfg.showCredits {
			message += "\n\n💜 Списано за расшифровку: " + creditAmount(credits)
		}
		return say(tx, chat, message)
	})
}

func removeInboxAttachment(tx *sql.Tx, input int64, part string) error {
	_, err := tx.Exec(`UPDATE messenger_inbox SET files_json=json_remove(files_json,'$.'||json_quote(?))
		WHERE id=(SELECT source_inbox_id FROM ai_input WHERE id=?)`, part, input)
	return err
}
