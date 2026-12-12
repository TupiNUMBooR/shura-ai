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
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	logger "github.com/tupinumboor/go-logger"
)

const shopClosed = "Магазин скоро откроется 💜"

const (
	receiptAttemptsLimit     = 3
	receiptAuthAttemptsLimit = 6
)

type creditPackage struct {
	Credits int64 `json:"credits"`
	Rubles  int64 `json:"rub"`
}

func loadCreditPackages() ([]creditPackage, error) {
	raw, err := assets.ReadFile("credit-packages.json")
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Packages []creditPackage `json:"packages"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return nil, err
	}
	if len(catalog.Packages) == 0 {
		return nil, errors.New("no credit packages")
	}
	seen := make(map[int64]bool, len(catalog.Packages))
	for _, p := range catalog.Packages {
		if p.Credits <= 0 || p.Rubles <= 0 || p.Rubles > math.MaxInt64/100 || seen[p.Credits] {
			return nil, fmt.Errorf("invalid credit package: credits=%d rub=%d", p.Credits, p.Rubles)
		}
		seen[p.Credits] = true
	}
	return catalog.Packages, nil
}

func (a *app) runButton(ctx context.Context, key string) error {
	var e event
	var raw []byte
	var chat, user int64
	err := a.db.QueryRowContext(ctx, `SELECT i.raw_json,c.id,c.user_id
		FROM messenger_inbox i JOIN chats c ON c.id=i.chat_id
		WHERE i.id=? AND i.processed_at IS NULL`, key).Scan(&raw, &chat, &user)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &e); err != nil {
		return err
	}
	var pack creditPackage
	for _, p := range a.packages {
		if e.Payload == fmt.Sprintf("buy:%d", p.Credits) {
			pack = p
			break
		}
	}
	notice := ""
	err = a.transact(ctx, func(tx *sql.Tx) error {
		if pack.Credits != 0 && a.cfg.shop {
			notice = "Создаю ссылку на оплату..."
			if _, err := tx.Exec(`INSERT INTO orders
				(id,source_event_id,chat_id,user_id,credits,amount_kopecks,created_at)
				SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS
				(SELECT 1 FROM orders WHERE chat_id=? AND credits=? AND status='new')
				ON CONFLICT(chat_id,source_event_id) DO NOTHING`,
				rand.Text(), e.EventID, chat, user, pack.Credits, pack.Rubles*100, now(), chat, pack.Credits); err != nil {
				return err
			}
		} else if pack.Credits != 0 {
			notice = shopClosed
		}
		_, err := tx.Exec("UPDATE messenger_inbox SET processed_at=? WHERE id=?", now(), key)
		return err
	})
	if err != nil {
		return err
	}
	a.notify()
	body, _ := json.Marshal(map[string]string{"text": notice})
	_, status, err := a.request(ctx, 4*time.Second, a.cfg.messenger,
		"/v1/interactions/"+url.PathEscape(e.InteractionID)+"/answer", "", "application/json", bytes.NewReader(body))
	if err != nil && status != http.StatusGone && ctx.Err() == nil {
		logger.Debug("Answer button event=%s: %v", e.EventID, err)
	}
	return nil
}

type paymentDetails struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Paid        bool   `json:"paid"`
	Test        *bool  `json:"test"`
	CapturedAt  string `json:"captured_at"`
	Description string `json:"description"`
	Amount      struct {
		Value    string `json:"value"`
		Currency string `json:"currency"`
	} `json:"amount"`
}

type paymentEvent struct {
	Key     string          `json:"idempotency_key"`
	Payment json.RawMessage `json:"payment"`
}

var invalidPayment = errors.New("payment does not match order")

func rubles(kopecks int64) string { return fmt.Sprintf("%d.%02d", kopecks/100, kopecks%100) }

func (a *app) receivePayment(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var callback paymentEvent
	var payment paymentDetails
	if err != nil || json.Unmarshal(raw, &callback) != nil || callback.Key == "" ||
		json.Unmarshal(callback.Payment, &payment) != nil || payment.ID == "" ||
		(payment.Status != "succeeded" && payment.Status != "canceled") {
		http.Error(w, "Invalid payment event", http.StatusBadRequest)
		return
	}
	var credited, amount int64
	var external string
	err = a.transact(r.Context(), func(tx *sql.Tx) error {
		var status string
		var paymentID sql.NullString
		var chat, user, credits int64
		err := tx.QueryRow(`SELECT o.status,o.payment_id,o.chat_id,o.user_id,o.credits,o.amount_kopecks,u.external_id
			FROM orders o JOIN users u ON u.id=o.user_id WHERE o.id=?`, callback.Key).
			Scan(&status, &paymentID, &chat, &user, &credits, &amount, &external)
		if err != nil {
			return err
		}
		if (paymentID.Valid && paymentID.String != payment.ID) ||
			payment.Amount.Value != rubles(amount) || payment.Amount.Currency != "RUB" {
			return invalidPayment
		}
		if status == "paid" || status == "canceled" {
			if (status == "paid") != (payment.Status == "succeeded") {
				return invalidPayment
			}
			return nil
		}
		receipt := "skipped"
		status = "canceled"
		if payment.Status == "succeeded" {
			if !payment.Paid || payment.Test == nil {
				return invalidPayment
			}
			status = "paid"
			if !*payment.Test {
				receipt = "pending"
			}
		}
		if _, err := tx.Exec(`UPDATE orders SET status=?,payment_id=?,payment_json=?,receipt_status=?,
			retry_at=0,finished_at=? WHERE id=?`, status, payment.ID, raw, receipt, now(), callback.Key); err != nil {
			return err
		}
		if status != "paid" {
			return nil
		}
		if _, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,created_at)
			VALUES(?,'payment',?,?,?)`, user, callback.Key, credits, now()); err != nil {
			return err
		}
		current, err := balance(tx, user)
		if err != nil {
			return err
		}
		credited = credits
		return say(tx, chat, fmt.Sprintf("Платёж успешно завершён! 💜\n\nНачислено: %d кредитов\nТвой баланс: %d кредитов", credits, current))
	})
	if err != nil {
		logger.Error("Payment callback order=%s payment=%s: %v", callback.Key, payment.ID, err)
		if errors.Is(err, invalidPayment) || errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Payment does not match an order", http.StatusConflict)
		} else {
			http.Error(w, "Could not commit payment", http.StatusInternalServerError)
		}
		return
	}
	if credited != 0 {
		logger.Success("Payment %s completed: +%d credits, %s RUB, user=%s", payment.ID, credited, rubles(amount), external)
	}
	a.notify()
	w.WriteHeader(http.StatusNoContent)
}

type orderWork struct {
	id, status, receipt       string
	chat, credits, amount     int64
	attempts, receiptAttempts int
	payment, receiptResponse  []byte
}

func (a *app) runOrder(ctx context.Context, id string) error {
	order := orderWork{id: id}
	err := a.db.QueryRowContext(ctx, `SELECT chat_id,credits,amount_kopecks,status,attempts,
		receipt_status,receipt_attempts,payment_json,receipt_json FROM orders WHERE id=? AND retry_at<=?`, id, now()).
		Scan(&order.chat, &order.credits, &order.amount, &order.status, &order.attempts,
			&order.receipt, &order.receiptAttempts, &order.payment, &order.receiptResponse)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if order.receipt == "pending" {
		return a.issueReceipt(ctx, order)
	}
	if order.status == "new" && a.cfg.shop {
		return a.createPayment(ctx, order)
	}
	return nil
}

func (a *app) createPayment(ctx context.Context, order orderWork) error {
	body, _ := json.Marshal(map[string]any{
		"amount": rubles(order.amount), "currency": "RUB",
		"description": fmt.Sprintf("%d кредитов для Шуры", order.credits),
		"metadata":    map[string]string{"order_id": order.id},
	})
	raw, status, requestErr := a.request(ctx, 50*time.Second, a.cfg.yookassa, "/payments", order.id,
		"application/json", bytes.NewReader(body))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var created struct {
		ID  string `json:"payment_id"`
		URL string `json:"payment_url"`
	}
	if requestErr == nil {
		requestErr = json.Unmarshal(raw, &created)
		if requestErr == nil && created.ID == "" {
			requestErr = errors.New("payment ID missing")
		}
		if requestErr == nil && created.URL != "" && !isWebURL(created.URL) {
			requestErr = errors.New("invalid payment URL")
		}
	}
	defer a.notify()
	if requestErr != nil {
		attempt := order.attempts + 1
		logger.Error("Create payment order=%s attempt=%d: %v", order.id, attempt, requestErr)
		return a.transact(ctx, func(tx *sql.Tx) error {
			if attempt < 3 && (status < 400 || status >= 500 || status == 429 || status == 409) {
				_, err := tx.Exec(`UPDATE orders SET attempts=?,retry_at=?,create_json=?
					WHERE id=? AND status='new'`, attempt, now()+retryDelay(attempt), raw, order.id)
				return err
			}
			result, err := tx.Exec(`UPDATE orders SET status='create_failed',attempts=?,create_json=?,finished_at=?
				WHERE id=? AND status='new'`, attempt, raw, now(), order.id)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil || changed == 0 {
				return err
			}
			return say(tx, order.chat, "Не получилось создать ссылку на оплату. Попробуй ещё раз через /buy.")
		})
	}
	return a.transact(ctx, func(tx *sql.Tx) error {
		// A terminal callback can arrive while the create request is returning.
		result, err := tx.Exec(`UPDATE orders SET status='pending',payment_id=?,create_json=?,retry_at=0
			WHERE id=? AND status='new'`, created.ID, raw, order.id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		if created.URL == "" {
			return nil
		}
		return enqueue(tx, order.chat, outgoingMessage{
			Text:    fmt.Sprintf("Оплата %d кредитов за %d ₽", order.credits, order.amount/100),
			Buttons: [][]button{{{Type: "link", Text: "Оплатить", URL: created.URL}}},
		})
	})
}

func isWebURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http")
}

type receiptResult struct {
	ID                  string `json:"id,omitempty"`
	URL                 string `json:"url,omitempty"`
	Error               string `json:"error,omitempty"`
	PriorIssueUncertain bool   `json:"prior_issue_uncertain,omitempty"`
}

func (r receiptResult) attemptLimit() int {
	if r.Error == "npd_auth_failed" && !r.PriorIssueUncertain {
		return receiptAuthAttemptsLimit
	}
	return receiptAttemptsLimit
}

func receiptRetryDelay(attempt int) time.Duration {
	return min(30*time.Second+time.Duration(attempt-1)*15*time.Second, time.Minute)
}

func (a *app) issueReceipt(ctx context.Context, order orderWork) error {
	var previous receiptResult
	_ = json.Unmarshal(order.receiptResponse, &previous)
	if order.receiptAttempts >= previous.attemptLimit() {
		logger.Error("Receipt order=%s: all attempts spent", order.id)
		_, err := a.db.ExecContext(ctx, "UPDATE orders SET receipt_status='failed' WHERE id=?", order.id)
		return err
	}
	attempt := order.receiptAttempts + 1
	delay := receiptRetryDelay(attempt)
	// Reserve this attempt without carrying over a known authentication failure.
	// If Shura stops during the call, the new outcome remains unknown.
	if _, err := a.db.ExecContext(ctx, `UPDATE orders SET receipt_attempts=?,receipt_json=NULL,retry_at=? WHERE id=?`,
		attempt, now()+delay.Milliseconds(), order.id); err != nil {
		return err
	}
	var event paymentEvent
	var payment paymentDetails
	err := json.Unmarshal(order.payment, &event)
	if err == nil {
		err = json.Unmarshal(event.Payment, &payment)
	}
	if err == nil {
		_, err = time.Parse(time.RFC3339, payment.CapturedAt)
	}
	var raw []byte
	if err == nil {
		name := strings.TrimSpace(payment.Description)
		if name == "" {
			name = strconv.FormatInt(order.credits, 10) + " кредитов для Шуры"
		}
		body, _ := json.Marshal(map[string]string{
			"name": name, "amount": rubles(order.amount), "operation_time": payment.CapturedAt,
		})
		raw, _, err = a.request(ctx, 55*time.Second, a.cfg.npd, "/v1/receipts", "",
			"application/json", bytes.NewReader(body))
	}
	var receipt receiptResult
	_ = json.Unmarshal(raw, &receipt)
	if receipt.ID == "" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if receipt.Error == "npd_auth_failed" && order.receiptAttempts > 0 && previous.attemptLimit() == receiptAttemptsLimit {
			// A later login failure does not settle an earlier attempt to issue a receipt.
			receipt.PriorIssueUncertain = true
			encoded, encodeErr := json.Marshal(receipt)
			if encodeErr != nil {
				return encodeErr
			}
			raw = encoded
		}
		limit := receipt.attemptLimit()
		status := "pending"
		var retryAt int64
		if attempt >= limit {
			status = "failed"
			logger.Error("Receipt order=%s payment=%s attempt=%d: no ID, stopped (code=%q error=%v)",
				order.id, payment.ID, attempt, receipt.Error, err)
		} else {
			retryAt = now() + delay.Milliseconds()
			logger.Error("Receipt order=%s payment=%s attempt=%d/%d: no ID, retry in %s (code=%q error=%v)",
				order.id, payment.ID, attempt, limit, delay, receipt.Error, err)
		}
		_, err := a.db.ExecContext(ctx, `UPDATE orders SET receipt_status=?, receipt_json=?, retry_at=? WHERE id=?`,
			status, raw, retryAt, order.id)
		return err
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = a.transact(save, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE orders SET receipt_status='issued',receipt_json=? WHERE id=?", raw, order.id); err != nil {
			return err
		}
		if !isWebURL(receipt.URL) {
			logger.Error("Receipt order=%s id=%s returned without a valid URL", order.id, receipt.ID)
			return nil
		}
		return enqueue(tx, order.chat, outgoingMessage{
			Text:        "Чек об оплате: " + receipt.URL,
			LinkPreview: "disabled",
		})
	})
	if err == nil {
		logger.Info("Receipt issued: order=%s payment=%s receipt=%s", order.id, payment.ID, receipt.ID)
		a.notify()
	}
	return err
}
