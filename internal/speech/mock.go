package speech

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// FailMarker - маркер в имени файла, на котором MockClient имитирует сбой
// распознавания (для демонстрации обработки ошибок и статуса failed).
const FailMarker = "fail"

// mockLatency - имитация долгой обработки: без неё асинхронность конвейера
// было бы не видно (status мгновенно показал бы completed).
const mockLatency = 2 * time.Second

// cannedTranscription - заготовленный текст для реальных аудиофайлов, когда
// тестовая расшифровка не подготовлена.
const cannedTranscription = "Встреча по проекту. Обсудили план работ и договорились о сроках. Ответственные назначены."

// MockClient - тестовая реализация speech-клиента: внешние API не вызываются.
// Для тестового файла (*.txt) "расшифровкой" служит его содержимое - так
// заранее подготовленная транскрипция проходит весь бизнес-сценарий.
// Для прочих файлов возвращается заготовленный текст.
type MockClient struct{}

// NewMockClient создаёт тестовый speech-клиент.
func NewMockClient() *MockClient {
	return &MockClient{}
}

// Transcribe имитирует распознавание с задержкой mockLatency. Отмена ctx
// (таймаут или shutdown) прерывает ожидание сразу.
func (c *MockClient) Transcribe(ctx context.Context, filePath string) (string, error) {
	select {
	case <-time.After(mockLatency):
	case <-ctx.Done():
		return "", fmt.Errorf("transcribe %s: %w", filePath, ctx.Err())
	}

	// Маркер сбоя - для демонстрации неуспешной задачи.
	if strings.Contains(strings.ToLower(filePath), FailMarker) {
		return "", errors.New("speech provider rejected the file")
	}

	// Тестовый файл: заранее подготовленная транскрипция - это его содержимое.
	if strings.HasSuffix(strings.ToLower(filePath), ".txt") {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return "", fmt.Errorf("read test file %s: %w", filePath, err)
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "", fmt.Errorf("test file %s is empty", filePath)
		}
		return text, nil
	}

	return cannedTranscription, nil
}
