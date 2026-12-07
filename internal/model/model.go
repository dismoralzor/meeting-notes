// Package model - доменные сущности и статусы задач обработки, общие для
// всех слоёв приложения.
package model

import "time"

// Статусы задачи обработки встречи - жизненный цикл от создания до
// результата (или ошибки). Значения хранятся в БД как есть.
const (
	StatusCreated     = "created"     // задача создана, ждёт воркера
	StatusProcessing  = "processing"  // воркер взял задачу в работу
	StatusTranscribed = "transcribed" // транскрипция получена и сохранена
	StatusSummarized  = "summarized"  // краткая выжимка получена и сохранена
	StatusCompleted   = "completed"   // обработка полностью завершена
	StatusFailed      = "failed"      // обработка завершилась ошибкой
)

// User - пользователь системы. ID приходит из интерфейса: для CLI это
// --user, для мессенджеров - идентификатор отправителя.
type User struct {
	ID        string
	CreatedAt time.Time
}

// Meeting - загруженная встреча (аудиофайл или тестовый файл).
type Meeting struct {
	ID        int64
	UserID    string
	Title     string
	FilePath  string
	CreatedAt time.Time
}

// Task - задача обработки встречи: статус и текст ошибки при failed.
type Task struct {
	ID        int64
	MeetingID int64
	Status    string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Transcription - текстовая расшифровка встречи.
type Transcription struct {
	MeetingID int64
	Text      string
	CreatedAt time.Time
}

// Summary - краткая выжимка по транскрипции.
type Summary struct {
	MeetingID int64
	Text      string
	CreatedAt time.Time
}

// MeetingListItem - встреча в выдачах list/find: к ней подтягиваются текущий
// статус обработки и выжимка (если готова), а для find - ещё и фрагмент,
// где нашлось совпадение.
type MeetingListItem struct {
	Meeting Meeting
	Status  string
	Summary string
	Snippet string
}

// ChatMessage - пара "вопрос-ответ" по материалам встречи.
type ChatMessage struct {
	ID        int64
	MeetingID int64
	Question  string
	Answer    string
	CreatedAt time.Time
}
