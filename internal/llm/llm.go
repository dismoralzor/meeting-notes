// Package llm - абстрактный LLM-клиент: краткая выжимка по транскрипции и
// ответы на вопросы по материалам встреч. Бизнес-логика зависит только от
// интерфейса Client, выбор реализации - в конфигурации (llm_provider).
package llm

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnsupportedProvider - запрошен провайдер, для которого нет реализации.
var ErrUnsupportedProvider = errors.New("unsupported llm provider")

// Client - клиент LLM. Реализации: MockClient (тестовый режим) и, при
// наличии доступа, клиент реального API (GigaChat и т.п.).
type Client interface {
	// Summarize формирует краткую выжимку по тексту транскрипции.
	Summarize(ctx context.Context, transcription string) (string, error)

	// Chat отвечает на вопрос пользователя по переданному контексту
	// (транскрипция и выжимка встречи).
	Chat(ctx context.Context, contextText, question string) (string, error)
}

// New выбирает реализацию клиента по имени провайдера из конфигурации.
func New(provider string) (Client, error) {
	switch provider {
	case "mock":
		return NewMockClient(), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
}
