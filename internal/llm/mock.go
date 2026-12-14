package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FailMarker - маркер в тексте, на котором MockClient имитирует сбой API
// (для демонстрации обработки ошибок внешнего клиента).
const FailMarker = "[fail]"

// mockLatency - имитация времени ответа LLM, чтобы пайплайн обработки
// выглядел реалистично.
const mockLatency = time.Second

// summarySentences - сколько предложений транскрипции попадает в тестовую
// выжимку.
const summarySentences = 2

// MockClient - тестовая реализация LLM-клиента: внешние API не вызываются,
// выжимка и ответы формируются из переданного текста.
type MockClient struct{}

// NewMockClient создаёт тестовый LLM-клиент.
func NewMockClient() *MockClient {
	return &MockClient{}
}

// Summarize возвращает первые предложения транскрипции как выжимку.
func (c *MockClient) Summarize(ctx context.Context, transcription string) (string, error) {
	if strings.Contains(transcription, FailMarker) {
		return "", errors.New("llm provider error")
	}
	select {
	case <-time.After(mockLatency):
	case <-ctx.Done():
		return "", fmt.Errorf("summarize: %w", ctx.Err())
	}

	text := strings.TrimSpace(transcription)
	if text == "" {
		return "", errors.New("empty transcription")
	}

	parts := strings.Split(text, ".")
	var out []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
		if len(out) == summarySentences {
			break
		}
	}
	if len(out) == 0 {
		return "", errors.New("empty transcription")
	}
	return strings.Join(out, ". ") + ".", nil
}

// Chat отвечает заранее заготовленным ответом, цитируя вопрос и показывая,
// что контекст встречи передан (для демонстрации полного сценария).
func (c *MockClient) Chat(ctx context.Context, contextText, question string) (string, error) {
	if strings.Contains(question, FailMarker) {
		return "", errors.New("llm provider error")
	}
	select {
	case <-time.After(mockLatency):
	case <-ctx.Done():
		return "", fmt.Errorf("chat: %w", ctx.Err())
	}

	if strings.TrimSpace(question) == "" {
		return "", errors.New("empty question")
	}
	if strings.TrimSpace(contextText) == "" {
		return "", errors.New("meeting has no processed materials yet")
	}

	return fmt.Sprintf("По материалам встречи: %s (вопрос: %q)", shorten(contextText, 160), question), nil
}

// shorten обрезает текст до limit байт с многоточием - контекст в ответе
// приводится фрагментом.
func shorten(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
