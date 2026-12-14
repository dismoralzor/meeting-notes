package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeConfig складывает JSON-конфиг во временный каталог теста.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

// envFrom делает lookupEnv из мапы - тесты изолированы от реального окружения.
func envFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoad_Defaults(t *testing.T) {
	cfg, _, err := Load(nil, envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DSN == "" || cfg.LogLevel != "info" || cfg.Workers != 4 ||
		cfg.SpeechProvider != "mock" || cfg.LLMProvider != "mock" ||
		cfg.SpeechTimeout != 30*time.Second || cfg.LLMTimeout != 30*time.Second {
		t.Errorf("дефолты изменились: %+v", cfg)
	}
}

func TestLoad_Priority(t *testing.T) {
	fileJSON := `{"workers": 8, "log_level": "debug", "speech_timeout": "10s"}`

	tests := []struct {
		name        string
		args        func(path string) []string
		env         map[string]string
		wantWorkers int
	}{
		{"файл", func(p string) []string { return []string{"-c", p} }, nil, 8},
		{"флаг перекрывает файл",
			func(p string) []string { return []string{"-c", p, "-w", "2"} }, nil, 2},
		{"env перекрывает флаг и файл",
			func(p string) []string { return []string{"-c", p, "-w", "2"} },
			map[string]string{"WORKERS": "3"}, 3},
		// Флаг со значением дефолта важнее файла - ловит ошибку "переданность
		// флага через сравнение с дефолтом".
		{"флаг == дефолту важнее файла",
			func(p string) []string { return []string{"-c", p, "-w", "4"} }, nil, 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, fileJSON)
			cfg, _, err := Load(tt.args(path), envFrom(tt.env))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Workers != tt.wantWorkers {
				t.Errorf("Workers = %d, want %d", cfg.Workers, tt.wantWorkers)
			}
			// Неперекрытое поле остаётся из файла.
			if cfg.LogLevel != "debug" {
				t.Errorf("LogLevel = %q, want debug (из файла)", cfg.LogLevel)
			}
			if cfg.SpeechTimeout != 10*time.Second {
				t.Errorf("SpeechTimeout = %v, want 10s (из файла)", cfg.SpeechTimeout)
			}
		})
	}
}

// Путь к конфигу принимается через -c, -config и env CONFIG.
func TestLoad_ConfigPathSources(t *testing.T) {
	fileJSON := `{"workers": 8}`

	t.Run("через -c", func(t *testing.T) {
		path := writeConfig(t, fileJSON)
		cfg, _, err := Load([]string{"-c", path}, envFrom(nil))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Workers != 8 {
			t.Errorf("Workers = %d, want 8", cfg.Workers)
		}
	})

	t.Run("через -config", func(t *testing.T) {
		path := writeConfig(t, fileJSON)
		cfg, _, err := Load([]string{"-config", path}, envFrom(nil))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Workers != 8 {
			t.Errorf("Workers = %d, want 8", cfg.Workers)
		}
	})

	t.Run("через env CONFIG", func(t *testing.T) {
		path := writeConfig(t, fileJSON)
		cfg, _, err := Load(nil, envFrom(map[string]string{"CONFIG": path}))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Workers != 8 {
			t.Errorf("Workers = %d, want 8", cfg.Workers)
		}
	})
}

func TestLoad_Errors(t *testing.T) {
	t.Run("несуществующий файл", func(t *testing.T) {
		if _, _, err := Load([]string{"-c", filepath.Join(t.TempDir(), "nope.json")}, envFrom(nil)); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})

	t.Run("битый json", func(t *testing.T) {
		path := writeConfig(t, `{invalid}`)
		if _, _, err := Load([]string{"-c", path}, envFrom(nil)); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})

	t.Run("неверная длительность", func(t *testing.T) {
		path := writeConfig(t, `{"speech_timeout": "abc"}`)
		if _, _, err := Load([]string{"-c", path}, envFrom(nil)); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})

	t.Run("отрицательная длительность", func(t *testing.T) {
		path := writeConfig(t, `{"speech_timeout": "-1s"}`)
		if _, _, err := Load([]string{"-c", path}, envFrom(nil)); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})

	t.Run("неизвестный ключ - не ошибка", func(t *testing.T) {
		path := writeConfig(t, `{"unknown": true, "workers": 8}`)
		cfg, _, err := Load([]string{"-c", path}, envFrom(nil))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Workers != 8 {
			t.Errorf("Workers = %d, want 8", cfg.Workers)
		}
	})
}

// Нулевое число воркеров из любого слоя приводится к минимуму 1: иначе задачи
// никто не обрабатывал бы.
func TestLoad_WorkersClamped(t *testing.T) {
	path := writeConfig(t, `{"workers": 0}`)

	cfg, _, err := Load([]string{"-c", path}, envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Workers != 1 {
		t.Errorf("Workers = %d, want 1 (clamp)", cfg.Workers)
	}
}
