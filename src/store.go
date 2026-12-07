package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql agent.json credit-packages.json
var assets embed.FS

func openStore(path string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	dsn.RawQuery = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	schema, err := assets.ReadFile("schema.sql")
	if err == nil {
		_, err = db.Exec(string(schema))
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize SQLite: %w", err)
	}
	return db, nil
}

func (a *app) transact(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func now() int64 { return time.Now().UnixMilli() }

func balance(tx *sql.Tx, user int64) (int64, error) {
	var credits int64
	err := tx.QueryRow("SELECT coalesce(sum(delta),0) FROM credit_entries WHERE user_id=?", user).Scan(&credits)
	return credits, err
}

func enqueue(tx *sql.Tx, chat int64, message outgoingMessage) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO messenger_outbox(chat_id,message_key,body,created_at) VALUES(?,?,?,?)",
		chat, rand.Text(), body, now())
	return err
}

func say(tx *sql.Tx, chat int64, text string) error {
	return enqueue(tx, chat, outgoingMessage{Text: text})
}

func (a *app) cleanup(ctx context.Context) error {
	return a.transact(ctx, func(tx *sql.Tx) error {
		weekAgo := time.Now().Add(-7 * 24 * time.Hour).UnixMilli()
		monthAgo := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
		for _, query := range []string{
			"DELETE FROM messenger_inbox WHERE received_at < ?",
			"DELETE FROM messenger_outbox WHERE created_at < ?",
		} {
			if _, err := tx.Exec(query, weekAgo); err != nil {
				return err
			}
		}
		_, err := tx.Exec("DELETE FROM dialogs WHERE closed_at < ?", monthAgo)
		return err
	})
}
