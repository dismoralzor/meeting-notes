// Package config - конфигурация приложения: слои дефолт -> JSON-файл ->
// флаги -> переменные окружения, каждый следующий слой перекрывает предыдущий.
package config

import (
	"flag"
	"log"
	"strconv"
	"time"
)

// Config - полная конфигурация приложения.
type Config struct {
	DSN      string
	LogLevel string
	// UserID - пользователь CLI-сессии: регистрация происходит автоматически
	// при первом обращении. Нужен для разграничения данных между пользователями.
	UserID string
	// Workers - лимит одновременно обрабатываемых файлов (размер воркер-пула).
	Workers int
	// Провайдеры внешних клиентов: "mock" - тестовая реализация без вызова
	// реальных API. Выбор реализации - только здесь, бизнес-логика про
	// конкретного поставщика не знает.
	SpeechProvider string
	LLMProvider    string
	// Таймауты обращений к внешним клиентам на одну операцию.
	SpeechTimeout time.Duration
	LLMTimeout    time.Duration
}

// Load собирает конфигурацию слоями по нарастанию приоритета:
// дефолты -> JSON-файл (путь из -c/-config или CONFIG) -> флаги (только
// реально переданные) -> переменные окружения (только реально заданные).
// lookupEnv вынесен в параметр ради тестов, в проде это os.LookupEnv.
func Load(args []string, lookupEnv func(string) (string, bool)) (Config, []string, error) {
	fs := flag.NewFlagSet("app", flag.ContinueOnError)
	dsn := fs.String("d", "postgres://postgres:postgres@localhost:5432/meeting_notes?sslmode=disable", "строка подключения к PostgreSQL (DSN)")
	level := fs.String("l", "info", "уровень логирования")
	workers := fs.Int("w", 4, "лимит одновременно обрабатываемых файлов")
	userID := fs.String("u", "default-user", "идентификатор пользователя CLI-сессии")
	speechProvider := fs.String("speech-provider", "mock", "провайдер speech-клиента")
	llmProvider := fs.String("llm-provider", "mock", "провайдер LLM-клиента")
	speechTimeout := fs.Int("speech-timeout", 30, "таймаут операции speech-клиента, сек")
	llmTimeout := fs.Int("llm-timeout", 30, "таймаут операции LLM-клиента, сек")
	// -c и -config - один параметр под двумя именами.
	cfgPath := fs.String("c", "", "путь к JSON-файлу конфигурации")
	fs.StringVar(cfgPath, "config", "", "путь к JSON-файлу конфигурации")
	if err := fs.Parse(args); err != nil {
		return Config{}, nil, err
	}

	// Слой дефолтов.
	cfg := Config{
		DSN:            *dsn,
		LogLevel:       *level,
		Workers:        *workers,
		UserID:         *userID,
		SpeechProvider: *speechProvider,
		LLMProvider:    *llmProvider,
		SpeechTimeout:  time.Duration(*speechTimeout) * time.Second,
		LLMTimeout:     time.Duration(*llmTimeout) * time.Second,
	}

	// Путь к конфигу: env CONFIG перекрывает флаг, как у остальных опций.
	path := *cfgPath
	if envPath, ok := lookupEnv("CONFIG"); ok && envPath != "" {
		path = envPath
	}

	// Слой файла: применяем только поля, реально присутствующие в JSON.
	if path != "" {
		var fc fileConfig
		if err := loadJSON(path, &fc); err != nil {
			return Config{}, nil, err
		}
		if fc.DSN != nil {
			cfg.DSN = *fc.DSN
		}
		if fc.LogLevel != nil {
			cfg.LogLevel = *fc.LogLevel
		}
		if fc.Workers != nil {
			cfg.Workers = *fc.Workers
		}
		if fc.UserID != nil {
			cfg.UserID = *fc.UserID
		}
		if fc.SpeechProvider != nil {
			cfg.SpeechProvider = *fc.SpeechProvider
		}
		if fc.LLMProvider != nil {
			cfg.LLMProvider = *fc.LLMProvider
		}
		if fc.SpeechTimeout != nil {
			cfg.SpeechTimeout = fc.SpeechTimeout.Duration
		}
		if fc.LLMTimeout != nil {
			cfg.LLMTimeout = fc.LLMTimeout.Duration
		}
	}

	// Слой флагов: применяем только реально переданные - сравнение с дефолтом
	// не отличило бы "-l info" от "флаг не задан".
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["d"] {
		cfg.DSN = *dsn
	}
	if visited["l"] {
		cfg.LogLevel = *level
	}
	if visited["w"] {
		cfg.Workers = *workers
	}
	if visited["u"] {
		cfg.UserID = *userID
	}
	if visited["speech-provider"] {
		cfg.SpeechProvider = *speechProvider
	}
	if visited["llm-provider"] {
		cfg.LLMProvider = *llmProvider
	}
	if visited["speech-timeout"] {
		cfg.SpeechTimeout = time.Duration(*speechTimeout) * time.Second
	}
	if visited["llm-timeout"] {
		cfg.LLMTimeout = time.Duration(*llmTimeout) * time.Second
	}

	// Слой env: реально заданная переменная перекрывает всё остальное.
	if v, ok := lookupEnv("DATABASE_DSN"); ok && v != "" {
		cfg.DSN = v
	}
	if v, ok := lookupEnv("LOG_LEVEL"); ok && v != "" {
		cfg.LogLevel = v
	}
	if v, ok := lookupEnv("USER_ID"); ok && v != "" {
		cfg.UserID = v
	}
	if raw, ok := lookupEnv("WORKERS"); ok && raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			log.Printf("invalid WORKERS=%q, keeping previous value: %v", raw, err)
		} else {
			cfg.Workers = n
		}
	}
	if v, ok := lookupEnv("SPEECH_PROVIDER"); ok && v != "" {
		cfg.SpeechProvider = v
	}
	if v, ok := lookupEnv("LLM_PROVIDER"); ok && v != "" {
		cfg.LLMProvider = v
	}
	cfg.SpeechTimeout = envSeconds(lookupEnv, "SPEECH_TIMEOUT", cfg.SpeechTimeout)
	cfg.LLMTimeout = envSeconds(lookupEnv, "LLM_TIMEOUT", cfg.LLMTimeout)

	// Нулевой лимит воркеров означал бы, что задачи никто не обрабатывает.
	if cfg.Workers < 1 {
		cfg.Workers = 1
	}

	return cfg, fs.Args(), nil
}

// envSeconds возвращает интервал из переменной окружения (число секунд
// строкой). Мусор - ворнинг в лог и сохранение прежнего значения.
func envSeconds(lookupEnv func(string) (string, bool), name string, fallback time.Duration) time.Duration {
	raw, ok := lookupEnv(name)
	if !ok || raw == "" {
		return fallback
	}

	seconds, err := strconv.Atoi(raw)
	if err != nil {
		log.Printf("invalid %s=%q, keeping previous value: %v", name, raw, err)
		return fallback
	}

	return time.Duration(seconds) * time.Second
}
