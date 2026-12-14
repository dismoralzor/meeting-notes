// Package speech - абстрактный клиент сервиса распознавания речи.
// Бизнес-логика зависит только от интерфейса Client, а не от конкретного
// поставщика API; выбор реализации делается в конфигурации (speech_provider).
package speech

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnsupportedProvider - запрошен провайдер, для которого нет реализации.
var ErrUnsupportedProvider = errors.New("unsupported speech provider")

// Client - клиент распознавания речи. Реализации: MockClient (тестовый
// режим без внешних API) и, при наличии доступа, клиент реального API.
type Client interface {
	// Transcribe принимает файл встречи и возвращает текстовую расшифровку.
	// ctx ограничивает время операции (таймаут из конфигурации).
	Transcribe(ctx context.Context, filePath string) (string, error)
}

// New выбирает реализацию клиента по имени провайдера из конфигурации.
// Делать выбор здесь, а не размазывать по бизнес-логике - меняем
// провайдера конфигом, не трогая код.
func New(provider string) (Client, error) {
	switch provider {
	case "mock":
		return NewMockClient(), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
}
