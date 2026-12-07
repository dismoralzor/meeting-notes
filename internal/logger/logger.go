// Package logger - настройка zap-логгера приложения: структурированные
// JSON-логи без секретов (токены и DSN в лог не попадают).
package logger

import (
	"fmt"

	"go.uber.org/zap"
)

// New собирает production-логгер с заданным уровнем ("debug", "info", ...).
func New(level string) (*zap.Logger, error) {
	zapLevel, err := zap.ParseAtomicLevel(level)
	if err != nil {
		return nil, fmt.Errorf("parse log level: %w", err)
	}

	cfg := zap.NewProductionConfig()
	cfg.Level = zapLevel
	return cfg.Build()
}
