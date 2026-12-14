package config

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// fileConfig - проекция JSON-файла конфигурации. Все поля указатели: так
// отличаем "поле отсутствует" от явно заданного нуля/пустой строки.
type fileConfig struct {
	DSN            *string   `json:"database_dsn"`
	LogLevel       *string   `json:"log_level"`
	UserID         *string   `json:"user_id"`
	Workers        *int      `json:"workers"`
	SpeechProvider *string   `json:"speech_provider"`
	LLMProvider    *string   `json:"llm_provider"`
	SpeechTimeout  *Duration `json:"speech_timeout"`
	LLMTimeout     *Duration `json:"llm_timeout"`
}

// Duration - длительность в JSON-файле: строка формата time.ParseDuration
// ("30s", "1m") или число (трактуется как секунды).
type Duration struct {
	time.Duration
}

// UnmarshalJSON принимает строку-длительность или число секунд.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("duration: %w", err)
	}

	switch x := v.(type) {
	case string:
		parsed, err := time.ParseDuration(x)
		if err != nil {
			return fmt.Errorf("duration %q: %w", x, err)
		}
		if parsed < 0 {
			return fmt.Errorf("duration %q must not be negative", x)
		}
		d.Duration = parsed
		return nil
	case float64:
		if x < 0 {
			return fmt.Errorf("duration %v must not be negative", x)
		}
		d.Duration = time.Duration(x * float64(time.Second))
		return nil
	default:
		return fmt.Errorf("duration: unsupported value %v", v)
	}
}

// loadJSON читает и разбирает JSON-файл конфигурации. Неизвестные ключи
// игнорируются - один файл не должен ломаться о лишние поля.
func loadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	return nil
}
