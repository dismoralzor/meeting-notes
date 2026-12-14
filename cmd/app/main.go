// Command app - умный помощник для конспектирования встреч: принимает
// аудиофайлы встреч, получает транскрипцию и выжимку, хранит результаты в
// PostgreSQL и позволяет искать по ним и задавать вопросы.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/dismoralzor/meeting-notes/internal/cli"
	"github.com/dismoralzor/meeting-notes/internal/config"
	"github.com/dismoralzor/meeting-notes/internal/llm"
	"github.com/dismoralzor/meeting-notes/internal/logger"
	"github.com/dismoralzor/meeting-notes/internal/repository"
	"github.com/dismoralzor/meeting-notes/internal/service"
	"github.com/dismoralzor/meeting-notes/internal/speech"
	"github.com/dismoralzor/meeting-notes/internal/worker"
)

func main() {
	// Единственная точка выхода программы - здесь; всё остальное возвращает
	// ошибки наверх.
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, args, err := config.Load(os.Args[1:], os.LookupEnv)
	if err != nil {
		return err
	}

	zlog, err := logger.New(cfg.LogLevel)
	if err != nil {
		return fmt.Errorf("logger: %w", err)
	}
	defer zlog.Sync()

	// Провайдеры внешних клиентов выбираются по конфигурации; неизвестный
	// провайдер - ошибка старта, а не падение посреди обработки.
	speechClient, err := speech.New(cfg.SpeechProvider)
	if err != nil {
		return fmt.Errorf("speech provider: %w", err)
	}
	llmClient, err := llm.New(cfg.LLMProvider)
	if err != nil {
		return fmt.Errorf("llm provider: %w", err)
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()

	// sql.Open соединение не устанавливает - без Ping неработающая БД
	// обнаружилась бы только на первом реальном запросе.
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("ping db: %w", err)
	}

	if err := repository.RunMigrations(db); err != nil {
		return fmt.Errorf("migrations: %w", err)
	}

	repo := repository.New(db)
	svc := service.New(repo, llmClient, service.WithLogger(zlog))
	pool := worker.New(repo, speechClient, llmClient, zlog, cfg.Workers, cfg.SpeechTimeout, cfg.LLMTimeout)

	// Корневой контекст приложения: SIGINT/SIGTERM отменяют его - это сигнал
	// воркер-пулу завершить текущие задачи и вернуть недобранные в created.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	poolDone := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(poolDone)
	}()
	zlog.Info("worker pool started", zap.Int("workers", cfg.Workers))

	cliApp := cli.New(svc, cfg.UserID, os.Stdout)
	if err := cliApp.Run(ctx, args); err != nil {
		// Воркер-пул тоже останавливаем, даже когда команда завершилась ошибкой.
		stop()
		<-poolDone
		return err
	}

	// Graceful shutdown: сначала перестаём принимать команды (CLI вернулся),
	// затем отменяем контекст пула. Воркеры дорабатывают текущие задачи или
	// возвращают их в created; ждём с таймаутом, чтобы не висеть вечно.
	stop()
	zlog.Info("shutting down")
	select {
	case <-poolDone:
	case <-time.After(15 * time.Second):
		zlog.Warn("worker pool did not stop in time")
	}
	return nil
}
