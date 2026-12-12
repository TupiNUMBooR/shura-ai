package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	logger "github.com/tupinumboor/go-logger"
)

const (
	maxEventBytes = 72 << 20
	// MAX Gateway can spend two minutes sending parts and another five seconds storing the result.
	messengerSendTimeout = 2*time.Minute + 10*time.Second
)

type attachment struct {
	Part        string `json:"part"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
}

type event struct {
	Type             string       `json:"type"`
	GatewayID        string       `json:"gateway_id"`
	EventID          string       `json:"event_id"`
	ChatID           string       `json:"chat_id"`
	ChatType         string       `json:"chat_type"`
	UserID           string       `json:"user_id"`
	MessageID        string       `json:"message_id"`
	Text             string       `json:"text"`
	InteractionID    string       `json:"interaction_id"`
	Payload          string       `json:"payload"`
	Attachments      []attachment `json:"attachments"`
	AttachmentErrors []string     `json:"attachment_errors"`
}

type button struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Payload string `json:"payload,omitempty"`
	URL     string `json:"url,omitempty"`
}

type outgoingMessage struct {
	ChatID      string         `json:"chat_id,omitempty"`
	Text        string         `json:"text"`
	TextFormat  string         `json:"text_format,omitempty"`
	LinkPreview string         `json:"link_preview,omitempty"`
	Buttons     [][]button     `json:"buttons,omitempty"`
	Files       []outgoingFile `json:"files,omitempty"`
}

type outgoingFile struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Data        []byte `json:"data"`
}

func encodeOutgoingMessage(message outgoingMessage) ([]byte, string, error) {
	files := message.Files
	if len(files) == 0 {
		body, err := json.Marshal(message)
		return body, "application/json", err
	}
	message.Files = nil
	envelope := struct {
		outgoingMessage
		Attachments []attachment `json:"attachments"`
	}{outgoingMessage: message}
	for i, file := range files {
		envelope.Attachments = append(envelope.Attachments, attachment{
			Part: fmt.Sprintf("file_%d", i+1), Filename: file.Filename, ContentType: file.ContentType,
		})
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	meta, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="message"`},
		"Content-Type":        {"application/json"},
	})
	if err != nil {
		return nil, "", err
	}
	if err := json.NewEncoder(meta).Encode(envelope); err != nil {
		return nil, "", err
	}
	for i, file := range files {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
			"name": envelope.Attachments[i].Part, "filename": file.Filename,
		}))
		header.Set("Content-Type", file.ContentType)
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(file.Data); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), writer.FormDataContentType(), nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/events/messenger", a.receiveMessenger)
	mux.HandleFunc("POST /v1/events/payment", a.receivePayment)
	return mux
}

func parseEvent(w http.ResponseWriter, r *http.Request) (event, []byte, []byte, error) {
	var e event
	r.Body = http.MaxBytesReader(w, r.Body, maxEventBytes)
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return e, nil, nil, err
	}
	files := map[string][]byte{}
	var raw []byte
	switch media {
	case "application/json":
		raw, err = io.ReadAll(r.Body)
	case "multipart/form-data":
		reader, readErr := r.MultipartReader()
		if readErr != nil {
			return e, nil, nil, readErr
		}
		for {
			part, nextErr := reader.NextPart()
			if nextErr == io.EOF {
				break
			}
			if nextErr != nil {
				return e, nil, nil, nextErr
			}
			name := part.FormName()
			data, readErr := io.ReadAll(part)
			part.Close()
			if readErr != nil {
				return e, nil, nil, readErr
			}
			if name == "event" && raw == nil {
				raw = data
			} else if _, exists := files[name]; exists || name == "" || name == "event" {
				return e, nil, nil, errors.New("duplicate or unnamed multipart part")
			} else {
				files[name] = data
			}
		}
	default:
		return e, nil, nil, errors.New("unsupported content type")
	}
	if err != nil {
		return e, nil, nil, err
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return e, nil, nil, err
	}
	if e.GatewayID == "" || e.EventID == "" || e.ChatID == "" || e.Type == "" {
		return e, nil, nil, errors.New("missing event identifiers")
	}
	switch e.Type {
	case "message_received", "message_edited", "message_deleted":
		if e.MessageID == "" {
			return e, nil, nil, errors.New("missing message ID")
		}
	case "button_pressed":
		if e.InteractionID == "" || e.UserID == "" {
			return e, nil, nil, errors.New("missing button identifiers")
		}
	}
	for _, file := range e.Attachments {
		if _, ok := files[file.Part]; !ok {
			return e, nil, nil, errors.New("missing attachment part")
		}
	}
	filesJSON, err := json.Marshal(files)
	return e, raw, filesJSON, err
}

func (a *app) receiveMessenger(w http.ResponseWriter, r *http.Request) {
	e, raw, files, err := parseEvent(w, r)
	if err != nil || e.GatewayID != a.cfg.gatewayID {
		http.Error(w, "Invalid messenger event", http.StatusBadRequest)
		return
	}
	err = a.transact(r.Context(), func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM messenger_inbox WHERE gateway_id=? AND event_id=?)",
			e.GatewayID, e.EventID).Scan(&exists); err != nil || exists {
			return err
		}
		var chatID any
		var finished any = now()
		var wakesAI bool
		switch {
		case e.Type == "message_received" && e.UserID != "" &&
			(e.ChatType == "dialog" || e.ChatType == ""):
			chat, err := a.ensureChat(tx, e)
			if err != nil {
				return err
			}
			if chat != 0 {
				chatID, finished = chat, nil
				if err := tx.QueryRow(`SELECT coalesce(sum(delta),0)>0 FROM credit_entries
					WHERE user_id=(SELECT user_id FROM chats WHERE id=?)`, chat).Scan(&wakesAI); err != nil {
					return err
				}
			}
		case e.Type == "button_pressed" && e.InteractionID != "" && e.UserID != "":
			var chat int64
			err := tx.QueryRow(`SELECT c.id FROM chats c JOIN users u ON u.id=c.user_id
				WHERE c.gateway_id=? AND c.external_id=? AND u.external_id=?`,
				e.GatewayID, e.ChatID, e.UserID).Scan(&chat)
			if err == nil {
				chatID, finished = chat, nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO messenger_inbox
			(gateway_id,event_id,chat_id,event_type,raw_json,files_json,wakes_ai,received_at,processed_at)
			VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(gateway_id,event_id) DO NOTHING`,
			e.GatewayID, e.EventID, chatID, e.Type, raw, string(files), wakesAI, now(), finished)
		return err
	})
	if err != nil {
		logger.Error("Store event %s: %v", e.EventID, err)
		http.Error(w, "Could not store messenger event", http.StatusInternalServerError)
		return
	}
	a.notify()
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) ensureChat(tx *sql.Tx, e event) (int64, error) {
	var chat, owner int64
	var ownerExternal string
	err := tx.QueryRow(`SELECT c.id,u.external_id FROM chats c JOIN users u ON u.id=c.user_id
		WHERE c.gateway_id=? AND c.external_id=?`, e.GatewayID, e.ChatID).Scan(&chat, &ownerExternal)
	if err == nil {
		if ownerExternal != e.UserID {
			return 0, nil
		}
		return chat, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err := tx.QueryRow(`INSERT INTO users(gateway_id,external_id,created_at) VALUES(?,?,?)
		ON CONFLICT(gateway_id,external_id) DO UPDATE SET external_id=excluded.external_id
		RETURNING id`, e.GatewayID, e.UserID, now()).Scan(&owner); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,created_at)
		VALUES(?,'welcome',?,?,?) ON CONFLICT(kind,source_key) DO NOTHING`,
		owner, strconv.FormatInt(owner, 10), a.cfg.welcomeCredits, now()); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(`INSERT INTO chats(gateway_id,external_id,user_id,created_at)
		VALUES(?,?,?,?) RETURNING id`, e.GatewayID, e.ChatID, owner, now()).Scan(&chat); err != nil {
		return 0, err
	}
	_, err = tx.Exec("INSERT INTO dialogs(chat_id,dialog_no,created_at) VALUES(?,1,?)", chat, now())
	return chat, err
}

func (a *app) chatAction(ctx context.Context, chat, action string) {
	_, _, err := a.request(ctx, 4*time.Second, a.cfg.messenger,
		"/v1/chats/"+url.PathEscape(chat)+"/"+action, "", "", nil)
	if err != nil && ctx.Err() == nil {
		logger.Debug("%s chat=%s: %v", action, chat, err)
	}
}

func (a *app) runOutbox(ctx context.Context, chat string) error {
	var id int64
	var external, messageKey string
	var body []byte
	var attempts int
	var retryAt int64
	err := a.db.QueryRowContext(ctx, `SELECT o.id,c.external_id,o.message_key,o.body,o.attempts,o.retry_at
		FROM messenger_outbox o JOIN chats c ON c.id=o.chat_id
		WHERE o.chat_id=? AND o.status='pending' ORDER BY o.id LIMIT 1`, chat).
		Scan(&id, &external, &messageKey, &body, &attempts, &retryAt)
	if errors.Is(err, sql.ErrNoRows) || retryAt > now() {
		return nil
	}
	if err != nil {
		return err
	}
	var message outgoingMessage
	if err = json.Unmarshal(body, &message); err != nil {
		return err
	}
	message.ChatID = external
	payload, contentType, err := encodeOutgoingMessage(message)
	if err != nil {
		return err
	}
	body, status, sendErr := a.request(ctx, messengerSendTimeout, a.cfg.messenger, "/v1/messages",
		messageKey, contentType, bytes.NewReader(payload))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	unconfirmed := false
	if sendErr == nil {
		var confirmation struct {
			IDs []string `json:"message_ids"`
		}
		if status != http.StatusCreated || json.Unmarshal(body, &confirmation) != nil ||
			len(confirmation.IDs) == 0 || slices.ContainsFunc(confirmation.IDs, func(id string) bool {
			return strings.TrimSpace(id) == ""
		}) {
			sendErr = errors.New("MAX gateway returned no message confirmation")
			unconfirmed = true
		}
	}
	if sendErr == nil {
		_, err = a.db.ExecContext(ctx, `UPDATE messenger_outbox SET
			status='sent',result_json=?,finished_at=? WHERE id=?`, body, now(), id)
		if err == nil {
			a.notify()
		}
		return err
	}
	var failure struct {
		Error struct {
			Code       string `json:"code"`
			Delivery   string `json:"delivery"`
			RetryAfter int    `json:"retry_after_seconds"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &failure)
	stillRunning := failure.Error.Code == "request_in_progress"
	knownNotSent := !unconfirmed && failure.Error.Delivery == "not_sent"
	temporary := unconfirmed || status == 0 || stillRunning || ((status == 429 || status >= 500) &&
		(knownNotSent || failure.Error.Delivery == ""))
	if stillRunning && attempts < 2 {
		logger.Debug("Outbox=%d chat=%s still sending at MAX gateway", id, external)
	} else {
		logger.Error("Send outbox=%d chat=%s attempt=%d: %v", id, external, attempts+1, sendErr)
	}
	if attempts < 2 && temporary {
		delay := max(retryDelay(attempts+1), int64(failure.Error.RetryAfter)*1000)
		if stillRunning {
			delay = max(delay, messengerSendTimeout.Milliseconds())
		}
		if knownNotSent {
			// This key has a cached definitive failure. A new key is safe only
			// when the gateway guarantees it sent nothing.
			messageKey = rand.Text()
		}
		_, err = a.db.ExecContext(ctx, `UPDATE messenger_outbox SET
			attempts=?,retry_at=?,message_key=?,result_json=? WHERE id=?`,
			attempts+1, now()+delay, messageKey, body, id)
	} else {
		_, err = a.db.ExecContext(ctx, `UPDATE messenger_outbox SET
			status='failed',attempts=?,result_json=?,finished_at=? WHERE id=?`, attempts+1, body, now(), id)
	}
	return err
}

func retryDelay(attempt int) int64 { return int64(attempt) * 2000 }

func (a *app) request(ctx context.Context, timeout time.Duration, base, path, key, contentType string, body io.Reader) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	const responseMax = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, responseMax+1))
	if err != nil || len(raw) > responseMax {
		return nil, 0, fmt.Errorf("%s: unreadable response", path)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if id := resp.Header.Get("X-Request-ID"); id != "" {
			return raw, resp.StatusCode, fmt.Errorf("%s: HTTP %d request_id=%q", path, resp.StatusCode, id)
		}
		return raw, resp.StatusCode, fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	return raw, resp.StatusCode, nil
}
