package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	logger "github.com/tupinumboor/go-logger"
)

var version = "dev"

type config struct {
	messenger, openAI, yookassa, npd            string
	gatewayID, dbPath                           string
	shop, showCredits                           bool
	welcomeCredits, creditsPerUSD, contextBytes int64
}

type app struct {
	agent    map[string]any
	packages []creditPackage
	cfg      config
	db       *sql.DB
	client   *http.Client
	aiSlots  chan struct{}
	aiUsers  sync.Map
	wake     chan struct{}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func boundedEnv(name string, fallback, min, max int64) (int64, error) {
	value, err := strconv.ParseInt(env(name, strconv.FormatInt(fallback, 10)), 10, 64)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return value, nil
}

func main() {
	if err := run(); err != nil {
		logger.Error("Shura stopped: %v", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config{
		messenger:   env("MAX_GATEWAY_URL", "http://max-gateway:8080"),
		openAI:      env("OPENAI_GATEWAY_URL", "http://openai-gateway:8080"),
		yookassa:    env("YOOKASSA_GATEWAY_URL", "http://yookassa-gateway:8080"),
		npd:         env("NPD_GATEWAY_URL", "http://npd-gateway:8080"),
		gatewayID:   env("SHURA_GATEWAY_ID", "max-main"),
		dbPath:      env("SHURA_DB_PATH", "/data/shura-ai.sqlite"),
		shop:        env("SHOP_ENABLED", "1") == "1",
		showCredits: os.Getenv("SHOW_CREDITS") == "true",
	}
	var err error
	cfg.welcomeCredits, err = boundedEnv("WELCOME_CREDITS", 1000, 0, 1000000000)
	if err != nil {
		return err
	}
	cfg.creditsPerUSD, err = boundedEnv("CREDITS_PER_USD", 100000, 1, 1000000000)
	if err != nil {
		return err
	}
	cfg.contextBytes, err = boundedEnv("CONTEXT_TOKENS", 128000, 1, 2000000)
	if err != nil {
		return err
	}
	cfg.contextBytes *= 2
	parallel, err := boundedEnv("SHURA_AI_CONCURRENCY", 4, 1, 100)
	if err != nil {
		return err
	}
	packages, err := loadCreditPackages()
	if err != nil {
		return fmt.Errorf("load credit-packages.json: %w", err)
	}
	agent, err := loadAgent()
	if err != nil {
		return fmt.Errorf("load agent.yml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.dbPath), 0755); err != nil {
		return err
	}
	db, err := openStore(cfg.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE chats SET generating_at=NULL WHERE generating_at IS NOT NULL"); err != nil {
		return err
	}
	a := &app{
		agent:    agent,
		packages: packages,
		cfg:      cfg, db: db, aiSlots: make(chan struct{}, parallel), wake: make(chan struct{}, 1),
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	workersDone := make(chan struct{})
	go func() {
		defer close(workersDone)
		a.work(ctx)
	}()
	server := &http.Server{
		Addr: ":8080", Handler: a.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 90 * time.Second, WriteTimeout: 90 * time.Second,
	}
	serverResult := make(chan error, 1)
	go func() {
		logger.Info("Starting shura-ai (version=%s) on %s", version, server.Addr)
		serverResult <- server.ListenAndServe()
	}()
	select {
	case err = <-serverResult:
		cancel()
	case <-ctx.Done():
	}
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil && err == nil {
		err = shutdownErr
	}
	<-workersDone
	logger.Info("Stopping shura-ai (version=%s)", version)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (a *app) notify() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *app) work(ctx context.Context) {
	var mu sync.Mutex
	var tasks sync.WaitGroup
	active := make(map[string]bool)
	start := func(key string, work func() error) {
		mu.Lock()
		defer mu.Unlock()
		if active[key] || ctx.Err() != nil {
			return
		}
		active[key] = true
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			err := work()
			mu.Lock()
			delete(active, key)
			mu.Unlock()
			if err != nil && ctx.Err() == nil {
				logger.Error("Worker %s: %v", key, err)
			}
		}()
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	prune := func() {
		if err := a.cleanup(ctx); err != nil && ctx.Err() == nil {
			logger.Error("Clean SQLite: %v", err)
		}
	}
	defer tasks.Wait()
	prune()
	for ctx.Err() == nil {
		a.dispatch(ctx, start)
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-a.wake:
		case <-cleanup.C:
			prune()
		}
	}
}

func (a *app) dispatch(ctx context.Context, start func(string, func() error)) {
	orderQuery := `SELECT id FROM orders WHERE retry_at<=?1 AND receipt_status='pending'`
	if a.cfg.shop {
		orderQuery = `SELECT id FROM orders WHERE retry_at<=?1 AND (status='new' OR receipt_status='pending')`
	}
	for _, job := range []struct {
		prefix string
		query  string
		run    func(context.Context, string) error
	}{
		{"chat:", `SELECT id FROM chats c WHERE
			(armed=1 AND retry_at<=?1)
			OR EXISTS(SELECT 1 FROM messenger_inbox i WHERE i.chat_id=c.id
			AND i.processed_at IS NULL AND i.event_type='message_received')`, a.runChat},
		{"button:", `SELECT id FROM messenger_inbox WHERE processed_at IS NULL
			AND event_type='button_pressed' AND received_at<=?1`, a.runButton},
		{"outbox:", `SELECT chat_id FROM messenger_outbox WHERE id IN
			(SELECT min(id) FROM messenger_outbox WHERE status='pending' GROUP BY chat_id)
			AND retry_at<=?1`, a.runOutbox},
		{"order:", orderQuery, a.runOrder},
	} {
		keys, err := a.jobKeys(ctx, job.query)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("Read %s jobs: %v", job.prefix, err)
			}
			continue
		}
		for _, key := range keys {
			start(job.prefix+key, func() error { return job.run(ctx, key) })
		}
	}
}

func (a *app) jobKeys(ctx context.Context, query string) ([]string, error) {
	rows, err := a.db.QueryContext(ctx, query, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
