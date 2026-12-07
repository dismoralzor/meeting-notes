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
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/dismoralzor/meeting-notes/internal/config"
	"github.com/dismoralzor/meeting-notes/internal/logger"
	"github.com/dismoralzor/meeting-notes/internal/repository"
)

func main() {
	// Единственная точка выхода программы - здесь; всё остальное возвращает
	// ошибки наверх.
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.Load(os.Args[1:], os.LookupEnv)
	if err != nil {
		return err
	}

	zlog, err := logger.New(cfg.LogLevel)
	if err != nil {
		return fmt.Errorf("logger: %w", err)
	}
	defer zlog.Sync()

	// Пустой DSN - фатально: без базы проект не работает.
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
	zlog.Info("database ready")

	return nil
}
